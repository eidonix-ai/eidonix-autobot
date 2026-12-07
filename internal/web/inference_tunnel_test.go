package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/connector"
	"github.com/eidonix-ai/autobot/internal/providers"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestPublicInferenceAndHardwareSelfServiceEndToEnd(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws1, err := e.st.CreateWorkspace("org/repo1", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("org/repo2", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	cAdmin := e.signIn("admin")
	anon := e.browser()

	// 0. Uninvited POST to /contribute/inference and /contribute/hardware must be rejected with 403!
	if code, _, _ := anon.post("/contribute/inference", url.Values{"mode": {"tunnel"}, "donor_discord": {"x"}, "models": {"m"}}); code != http.StatusForbidden {
		t.Fatalf("uninvited POST /contribute/inference: want 403, got %d", code)
	}
	if code, _, _ := anon.post("/contribute/hardware", url.Values{"donor_discord": {"x"}, "name": {"box1"}}); code != http.StatusForbidden {
		t.Fatalf("uninvited POST /contribute/hardware: want 403, got %d", code)
	}
	inv, err := e.st.CreateContributeInvite(admin, "All Repos", []int64{ws1.ID, ws2.ID})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Direct HTTPS inference submission: reject SSRF/private/non-HTTPS endpoints (check store validation + 1 HTTP check so we don't burn the 5/hr IP limit).
	for _, bad := range []string{
		"http://llm.donor.example/v1",
		"https://127.0.0.1:8000/v1",
		"https://192.168.1.50/v1",
		"https://localhost/v1",
		"http://tunnel.autobot.internal/p/1/v1",
	} {
		if _, err := store.CheckPublicInferenceEndpoint(bad); err == nil {
			t.Fatalf("expected CheckPublicInferenceEndpoint to reject %q", bad)
		}
	}
	if badCode, _, _ := anon.post("/contribute/inference?invite="+inv.Slug, url.Values{
		"invite":         {inv.Slug},
		"mode":           {"direct"},
		"donor_discord":  {"donor_direct"},
		"name":           {"Bad Endpoint"},
		"endpoint":       {"https://127.0.0.1:8000/v1"},
		"models":         {"deepseek-4.1-flash-1017"},
		"max_concurrent": {"2"},
		"workspace_ids":  {fmt.Sprint(ws1.ID)},
	}); badCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for loopback direct endpoint, got %d", badCode)
	}

	// 2. Valid direct HTTPS inference submission -> sealed API key -> maintainer approval creates real provider.
	const donorSecret = "sk-donor-secret-key-xyz"
	code, _, html := anon.post("/contribute/inference?invite="+inv.Slug, url.Values{
		"invite":         {inv.Slug},
		"mode":           {"direct"},
		"donor_discord":  {"donor_direct"},
		"name":           {"Lab GPU Proxy"},
		"endpoint":       {"https://llm.donor.example/v1"},
		"api_key":        {donorSecret},
		"models":         {"deepseek-4.1-flash-1017, GLM-5.3-Flash"},
		"max_concurrent": {"4"},
		"workspace_ids":  {fmt.Sprint(ws1.ID), fmt.Sprint(ws2.ID)},
		"credit_public":  {"on"},
		"note":           {"Behind go-llm-proxy"},
	})
	if code != http.StatusOK || !strings.Contains(html, "Inference endpoint submitted for approval") {
		t.Fatalf("direct inference submit failed: code=%d", code)
	}
	if strings.Contains(html, donorSecret) {
		t.Fatalf("direct inference confirmation page must NEVER echo back the API key")
	}
	pendingInf, err := e.st.PendingInferenceRequests([]int64{ws1.ID, ws2.ID}, true)
	if err != nil || len(pendingInf) != 1 || !pendingInf[0].HasKey || pendingInf[0].Mode != "direct" {
		t.Fatalf("expected 1 pending direct inference request with sealed key, got %+v err=%v", pendingInf, err)
	}
	// Approve via maintainer UI.
	appCode, appLoc, _ := cAdmin.post(fmt.Sprintf("/account/inference-requests/%d/approve", pendingInf[0].ID), url.Values{
		"csrf":           {cAdmin.csrf()},
		"workspace_ids":  {fmt.Sprint(ws1.ID), fmt.Sprint(ws2.ID)},
		"max_concurrent": {"4"},
	})
	if appCode != http.StatusSeeOther || !strings.Contains(appLoc, "inf_approved=1") {
		t.Fatalf("approve direct inference failed: code=%d loc=%q", appCode, appLoc)
	}
	provs, err := e.st.Providers(admin.ID)
	if err != nil || len(provs) != 1 {
		t.Fatalf("expected 1 created provider, got %+v err=%v", provs, err)
	}
	gotKey, err := e.st.ProviderKey(provs[0].ID)
	if err != nil || gotKey != donorSecret {
		t.Fatalf("approved provider key mismatch: got=%q err=%v", gotKey, err)
	}
	avail1, err := e.st.AvailableModels(ws1.ID)
	if err != nil || len(avail1) != 2 {
		t.Fatalf("expected 2 lent models on ws1, got %+v err=%v", avail1, err)
	}

	// 3. Outbound inference tunnel submission + live autobot-connector proxy E2E!
	tCode, _, tHTML := anon.post("/contribute/inference?invite="+inv.Slug, url.Values{
		"invite":         {inv.Slug},
		"mode":           {"tunnel"},
		"donor_discord":  {"donor_tunnel"},
		"name":           {"Home 4x6000 Rig"},
		"models":         {"deepseek-4.1-flash-1017"},
		"max_concurrent": {"2"},
		"workspace_ids":  {fmt.Sprint(ws1.ID)},
		"credit_public":  {"on"},
	})
	if tCode != http.StatusOK || !strings.Contains(tHTML, `id="inf-tok" class="code">ab_inf_`) {
		t.Fatalf("tunnel inference submit failed: code=%d", tCode)
	}
	idx := strings.Index(tHTML, `id="inf-tok" class="code">ab_inf_`)
	rest := tHTML[idx+len(`id="inf-tok" class="code">`):]
	tunnelTok := rest[:strings.Index(rest, "</pre>")]

	// Before approval, /connector/v1/inference/poll must return 403 pending.
	pollReq, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/connector/v1/inference/poll", nil)
	pollReq.Header.Set("Authorization", "Bearer "+tunnelTok)
	pollResp, err := http.DefaultClient.Do(pollReq)
	if err != nil {
		t.Fatal(err)
	}
	pollResp.Body.Close()
	if pollResp.StatusCode != http.StatusForbidden {
		t.Fatalf("pending tunnel token poll: want 403, got %d", pollResp.StatusCode)
	}

	// Approve tunnel request -> creates tunnel provider.
	pendingInf, _ = e.st.PendingInferenceRequests([]int64{ws1.ID}, true)
	if len(pendingInf) != 1 || pendingInf[0].Mode != "tunnel" {
		t.Fatalf("expected 1 pending tunnel request, got %+v", pendingInf)
	}
	tAppCode, tAppLoc, _ := cAdmin.post(fmt.Sprintf("/account/inference-requests/%d/approve", pendingInf[0].ID), url.Values{
		"csrf":           {cAdmin.csrf()},
		"workspace_ids":  {fmt.Sprint(ws1.ID)},
		"max_concurrent": {"2"},
	})
	if tAppCode != http.StatusSeeOther || !strings.Contains(tAppLoc, "inf_approved=1") {
		t.Fatalf("approve tunnel inference failed: code=%d loc=%q", tAppCode, tAppLoc)
	}
	provs, _ = e.st.Providers(admin.ID)
	var tunProv *store.Provider
	for _, p := range provs {
		if p.IsTunnel {
			tunProv = p
		}
	}
	if tunProv == nil || !store.IsTunnelEndpoint(tunProv.Endpoint) {
		t.Fatalf("expected approved tunnel provider, got %+v", provs)
	}

	// While connector is offline, Discover fails fast (no 30s hang!).
	if _, derr := providers.Discover(t.Context(), store.KindOpenAI, tunProv.Endpoint, ""); derr == nil {
		t.Fatalf("expected error while tunnel connector is offline")
	}

	// Start a local mock OpenAI backend behind a local-only key, then start connector.RunProxy!
	const localSecret = "local-only-go-llm-proxy-secret"
	var sawLocalAuth bool
	localLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+localSecret {
			http.Error(w, "missing local key", http.StatusUnauthorized)
			return
		}
		sawLocalAuth = true
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-4.1-flash-1017","max_model_len":131072}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"tunnel hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer localLLM.Close()

	proxyCtx, proxyCancel := context.WithCancel(t.Context())
	proxyDone := make(chan struct{})
	go func() {
		defer close(proxyDone)
		_ = connector.RunProxy(proxyCtx, connector.ProxyConfig{
			AutobotURL:    e.srv.URL,
			Token:         tunnelTok,
			LocalEndpoint: localLLM.URL + "/v1",
			LocalAPIKey:   localSecret,
			AllowedModels: map[string]bool{"deepseek-4.1-flash-1017": true},
			MaxConcurrent: 2,
		})
	}()

	waitFor(t, "tunnel connector online", func() bool {
		return e.ui.infTunnel.OnlineWorkers(tunProv.ID) >= 1
	})

	// Discover models end-to-end through the outbound tunnel!
	disc, err := providers.Discover(t.Context(), store.KindOpenAI, tunProv.Endpoint, "")
	if err != nil || len(disc) != 1 || disc[0].ID != "deepseek-4.1-flash-1017" || !sawLocalAuth {
		t.Fatalf("Discover through tunnel failed: disc=%+v sawLocalAuth=%v err=%v", disc, sawLocalAuth, err)
	}

	// Run a real agent.OpenAI completion end-to-end through the outbound tunnel!
	msg, usage, err := (&agent.OpenAI{
		Endpoint: tunProv.Endpoint,
		Model:    "deepseek-4.1-flash-1017",
	}).Complete(t.Context(), []agent.Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil || msg.Content != "tunnel hello" || usage.In != 10 {
		t.Fatalf("agent.OpenAI.Complete through tunnel failed: msg=%+v usage=%+v err=%v", msg, usage, err)
	}

	// Local ALLOWED_MODELS guard must reject unapproved models before touching localLLM.
	if _, _, err := (&agent.OpenAI{
		Endpoint: tunProv.Endpoint,
		Model:    "unapproved-model",
	}).Complete(t.Context(), []agent.Message{{Role: "user", Content: "hi"}}, nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected local ALLOWED_MODELS 403 rejection, got err=%v", err)
	}

	proxyCancel()
	select {
	case <-proxyDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("proxy did not exit on cancel")
	}

	// 4. Self-service Test Hardware submission -> pending 403 -> maintainer approval activates exact abm_ token!
	hwCode, _, hwHTML := anon.post("/contribute/hardware?invite="+inv.Slug, url.Values{
		"invite":        {inv.Slug},
		"donor_discord": {"donor_gpu"},
		"name":          {"lab-rtx6000-1"},
		"workspace_ids": {fmt.Sprint(ws1.ID)},
		"credit_public": {"on"},
		"notes":         {"2x RTX PRO 6000 Blackwell"},
	})
	if hwCode != http.StatusOK || !strings.Contains(hwHTML, `id="hw-tok" class="code">abm_`) {
		t.Fatalf("hardware self-service submit failed: code=%d", hwCode)
	}
	hIdx := strings.Index(hwHTML, `id="hw-tok" class="code">abm_`)
	hRest := hwHTML[hIdx+len(`id="hw-tok" class="code">`):]
	hwTok := hRest[:strings.Index(hRest, "</pre>")]

	// Before approval, connector heartbeat returns 403 pending.
	hbBody, _ := json.Marshal(map[string]any{"busy": false})
	hbReq, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/connector/v1/heartbeat", bytes.NewReader(hbBody))
	hbReq.Header.Set("Authorization", "Bearer "+hwTok)
	hbResp, err := http.DefaultClient.Do(hbReq)
	if err != nil {
		t.Fatal(err)
	}
	hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusForbidden {
		t.Fatalf("pending hardware token heartbeat: want 403, got %d", hbResp.StatusCode)
	}

	// Maintainer approves hardware request -> exact same abm_ token now succeeds on heartbeat!
	pendingHW, err := e.st.PendingHardwareRequests([]int64{ws1.ID}, true)
	if err != nil || len(pendingHW) != 1 {
		t.Fatalf("expected 1 pending hardware request, got %+v err=%v", pendingHW, err)
	}
	hwAppCode, hwAppLoc, _ := cAdmin.post(fmt.Sprintf("/account/hardware-requests/%d/approve", pendingHW[0].ID), url.Values{
		"csrf":          {cAdmin.csrf()},
		"workspace_ids": {fmt.Sprint(ws1.ID)},
	})
	if hwAppCode != http.StatusSeeOther || !strings.Contains(hwAppLoc, "hw_approved=1") {
		t.Fatalf("approve hardware failed: code=%d loc=%q", hwAppCode, hwAppLoc)
	}
	hbReq2, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/connector/v1/heartbeat", bytes.NewReader(hbBody))
	hbReq2.Header.Set("Authorization", "Bearer "+hwTok)
	hbResp2, err := http.DefaultClient.Do(hbReq2)
	if err != nil {
		t.Fatal(err)
	}
	hbResp2.Body.Close()
	if hbResp2.StatusCode != http.StatusOK {
		t.Fatalf("approved hardware token heartbeat: want 200, got %d", hbResp2.StatusCode)
	}
}

func TestAstraSecurityAndCreditHardening(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	alice := e.user("alice", false)
	bob := e.user("bob", false)
	wsA, err := e.st.CreateWorkspace("org/repoA", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := e.st.CreateWorkspace("org/repoB", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetMembers(wsA.ID, []int64{alice.ID}, admin)
	_ = e.st.SetMembers(wsB.ID, []int64{bob.ID}, admin)

	// 1. Cross-workspace non-admin takeover & rejection must be blocked for inference, hardware, and reviewer requests!
	infReq, _, err := e.st.CreateInferenceRequestWithCredit("direct", []int64{wsA.ID}, "donor1", "Donor Rig", "https://llm.donor.example/v1", "sk-secret", "deepseek-4.1-flash-1017", 2, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApproveInferenceRequest(infReq.ID, bob, []int64{wsB.ID}, 2); err == nil {
		t.Fatalf("non-admin bob (wsB only) MUST NOT hijack wsA inference request")
	}
	if err := e.st.RejectInferenceRequest(infReq.ID, bob); err == nil {
		t.Fatalf("non-admin bob MUST NOT reject wsA inference request")
	}
	// Approving with higher concurrency than donor offered must clamp to donor ceiling (2), and anonymous credit omits @donor1.
	prov, err := e.st.ApproveInferenceRequest(infReq.ID, alice, []int64{wsA.ID}, 16)
	if err != nil {
		t.Fatalf("alice approving wsA inference request: %v", err)
	}
	if prov.MaxConcurrent != 2 {
		t.Fatalf("expected donor concurrency ceiling 2, got %d", prov.MaxConcurrent)
	}
	if strings.Contains(prov.Name, "donor1") {
		t.Fatalf("anonymous inference donation should not include @donor1 in provider name, got %q", prov.Name)
	}

	// 2. Donated direct API key origin binding: maintainer cannot redirect endpoint to steal donor's saved key!
	if err := e.st.UpdateProvider(prov.ID, store.ProviderEdit{
		Name:     prov.Name,
		Kind:     store.KindOpenAI,
		Endpoint: "https://attacker.example/v1",
	}); err == nil {
		t.Fatalf("expected UpdateProvider to refuse redirecting a donated API key to a different origin")
	}

	// 3. Hardware cross-workspace takeover & rejection blocked + anonymous machine note omits @discord.
	hwReq, _, err := e.st.CreateHardwareRequestWithCredit(wsA.ID, "gpu_donor", "gpu-box-1", "1x RTX 6000", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApproveHardwareRequest(hwReq.ID, bob, wsB.ID); err == nil {
		t.Fatalf("non-admin bob MUST NOT approve wsA hardware request")
	}
	if err := e.st.RejectHardwareRequest(hwReq.ID, bob); err == nil {
		t.Fatalf("non-admin bob MUST NOT reject wsA hardware request")
	}
	if _, err := e.st.ApproveHardwareRequest(hwReq.ID, alice, wsB.ID); err == nil {
		t.Fatalf("expected approving wsA hardware request for unrequested wsB to fail")
	}
	mach, err := e.st.ApproveHardwareRequest(hwReq.ID, alice, wsA.ID)
	if err != nil {
		t.Fatalf("alice approving wsA hardware request: %v", err)
	}
	if mach.WorkspaceID != wsA.ID {
		t.Fatalf("hardware approval must stay in stored workspace %d, got %d", wsA.ID, mach.WorkspaceID)
	}
	if strings.Contains(mach.Notes, "gpu_donor") {
		t.Fatalf("anonymous hardware donation must not put @gpu_donor in notes, got %q", mach.Notes)
	}

	// 3b. Multi-repo hardware donation: approved across wsA + wsB -> visible via Machines() and MachineForWorkspace() in BOTH!
	hwMulti, _, err := e.st.CreateHardwareRequestMulti([]int64{wsA.ID, wsB.ID}, "multi_gpu", "shared-rig-1", "4x RTX 6000", true)
	if err != nil {
		t.Fatal(err)
	}
	machMulti, err := e.st.ApproveHardwareRequestMulti(hwMulti.ID, admin, []int64{wsA.ID, wsB.ID})
	if err != nil {
		t.Fatalf("admin approving multi-repo hardware: %v", err)
	}
	if mB, err := e.st.MachineForWorkspace(machMulti.ID, wsB.ID); err != nil || mB.WorkspaceID != wsB.ID {
		t.Fatalf("expected shared machine to be usable in wsB: mB=%+v err=%v", mB, err)
	}

	// 3c. Shareable repo-scoped invite link: hides unrelated wsB on /contribute/hardware & /contribute/inference, and rejects out-of-scope submission!
	inv, err := e.st.CreateContributeInvite(admin, "RepoA Only", []int64{wsA.ID})
	if err != nil {
		t.Fatal(err)
	}
	anon := e.browser()
	iCode, iHTML := anon.get("/contribute/hardware?invite=" + inv.Slug)
	if iCode != http.StatusOK || !strings.Contains(iHTML, "org/repoA") || strings.Contains(iHTML, "org/repoB") {
		t.Fatalf("scoped invite page must show only org/repoA and hide org/repoB: code=%d", iCode)
	}
	if badInvCode, _, _ := anon.post("/contribute/hardware?invite="+inv.Slug, url.Values{
		"invite":        {inv.Slug},
		"donor_discord": {"sneaky"},
		"name":          {"sneaky-box"},
		"workspace_ids": {fmt.Sprint(wsB.ID)},
	}); badInvCode != http.StatusBadRequest {
		t.Fatalf("scoped invite must reject out-of-scope wsB submission: want 400, got %d", badInvCode)
	}
	if revErr := e.st.RevokeContributeInvite(inv.ID, admin); revErr != nil {
		t.Fatal(revErr)
	}
	if revCode, _ := anon.get("/contribute/hardware?invite=" + inv.Slug); revCode != http.StatusNotFound {
		t.Fatalf("revoked invite must return 404, got %d", revCode)
	}

	// 4. Reviewer request: empty target workspaces rejected (no wildcard priv-esc) + anonymous credit_public=false.
	revReq, _, err := e.st.CreateReviewerRequestWithCredit([]int64{wsA.ID}, "anon_rev", "gemini-4-neon", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApproveReviewerRequestMulti(revReq.ID, alice, nil, 90); err == nil {
		t.Fatalf("expected ApproveReviewerRequestMulti with empty workspace list to fail")
	}
	if _, err := e.st.ApproveReviewerRequestMulti(revReq.ID, bob, []int64{wsB.ID}, 90); err == nil {
		t.Fatalf("non-admin bob MUST NOT hijack wsA reviewer request")
	}
	if err := e.st.RejectReviewerRequest(revReq.ID, bob); err == nil {
		t.Fatalf("non-admin bob MUST NOT reject wsA reviewer request")
	}
	revTok, err := e.st.ApproveReviewerRequestMulti(revReq.ID, alice, []int64{wsA.ID}, 90)
	if err != nil {
		t.Fatalf("alice approving wsA reviewer request: %v", err)
	}
	if revTok.CreditPublic {
		t.Fatalf("expected CreditPublic=false to carry through to approved api_token")
	}

	// 5. Malformed non-integer conflict_after_minutes fails validation instead of silently becoming 0!
	badEv := workflow.EventFromForm(workflow.PRConflict, func(k string) string {
		if k == "conflict_after_hours" {
			return "0"
		}
		if k == "conflict_after_minutes" {
			return "abc"
		}
		return ""
	}, nil)
	if err := badEv.Check(workflow.PRConflict); err == nil {
		t.Fatalf("expected malformed conflict_after_minutes to fail validation, got nil")
	}

	// 6. Malformed comma-only ALLOWED_MODELS fails closed on ProxyConfigFromEnv!
	t.Setenv("AUTOBOT_URL", "https://autobot.example.com")
	t.Setenv("INFERENCE_TOKEN", "ab_inf_test")
	t.Setenv("LOCAL_ENDPOINT", "http://127.0.0.1:8080/v1")
	t.Setenv("ALLOWED_MODELS", " , , ")
	if _, err := connector.ProxyConfigFromEnv(); err == nil {
		t.Fatalf("expected comma-only ALLOWED_MODELS to fail closed")
	}
	// Remote cleartext http:// AUTOBOT_URL must be rejected.
	t.Setenv("ALLOWED_MODELS", "deepseek-4.1-flash-1017")
	t.Setenv("AUTOBOT_URL", "http://autobot.example.com")
	if _, err := connector.ProxyConfigFromEnv(); err == nil {
		t.Fatalf("expected remote http:// AUTOBOT_URL to be rejected")
	}
}

// TestPooledInferenceSkipsOfflineTunnelProvider verifies that when a workspace has both a direct
// provider and an approved outbound tunnel provider for the same model, pooled selection skips the
// tunnel provider whenever its connector is offline (zero 503 failover errors), and includes it
// immediately once an outbound connector worker is polling.
func TestPooledInferenceSkipsOfflineTunnelProvider(t *testing.T) {
	e := newEnv(t)
	admin := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("org/repo", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	directProv, err := e.st.CreateProvider(store.ProviderEdit{
		Name: "Eidonix", Kind: store.KindOpenAI, Endpoint: "https://llm.eidonix.com/v1", Key: "k", MaxConcurrent: 4,
	}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetProviderModels(directProv.ID, []string{"deepseek-4.1-flash-1017"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LendProvider(directProv, []int64{ws.ID}, admin); err != nil {
		t.Fatal(err)
	}

	req, rawTok, err := e.st.CreateInferenceRequestWithCredit("tunnel", []int64{ws.ID}, "donor", "cn5", "", "", "deepseek-4.1-flash-1017", 4, "", true)
	if err != nil {
		t.Fatal(err)
	}
	tunProv, err := e.st.ApproveInferenceRequest(req.ID, admin, []int64{ws.ID}, 4)
	if err != nil {
		t.Fatal(err)
	}

	pooled := workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1017"}

	// 1. Tunnel connector is offline -> eligibleModels must return ONLY the online direct provider.
	cands, err := e.ui.eligibleModels(ws, pooled, false)
	if err != nil {
		t.Fatalf("eligibleModels (offline tunnel): %v", err)
	}
	if len(cands) != 1 || cands[0].ProviderID != directProv.ID {
		t.Fatalf("expected only direct provider %d while tunnel offline, got %+v", directProv.ID, cands)
	}

	// 2. Start a connector worker polling against the server -> eligibleModels must include BOTH providers!
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-4.1-flash-1017"}]}`))
	}))
	defer localSrv.Close()

	proxyCtx, cancelProxy := context.WithCancel(t.Context())
	defer cancelProxy()
	go func() {
		_ = connector.RunProxy(proxyCtx, connector.ProxyConfig{
			AutobotURL:    e.srv.URL,
			Token:         rawTok,
			LocalEndpoint: localSrv.URL + "/v1",
			AllowedModels: map[string]bool{"deepseek-4.1-flash-1017": true},
			MaxConcurrent: 1,
		})
	}()
	waitFor(t, "tunnel worker online", func() bool {
		return e.ui.infTunnel.OnlineWorkers(tunProv.ID) >= 1
	})

	candsOnline, err := e.ui.eligibleModels(ws, pooled, false)
	if err != nil {
		t.Fatalf("eligibleModels (online tunnel): %v", err)
	}
	if len(candsOnline) != 2 {
		t.Fatalf("expected 2 pooled providers while tunnel online, got %+v", candsOnline)
	}

	// 3. Stop connector -> tunnel drops offline -> eligibleModels immediately reverts to direct provider only.
	cancelProxy()
	waitFor(t, "tunnel worker offline", func() bool {
		return e.ui.infTunnel.OnlineWorkers(tunProv.ID) == 0
	})
	candsAfter, err := e.ui.eligibleModels(ws, pooled, false)
	if err != nil {
		t.Fatalf("eligibleModels (after stop): %v", err)
	}
	if len(candsAfter) != 1 || candsAfter[0].ProviderID != directProv.ID {
		t.Fatalf("expected failover back to direct provider %d after tunnel stop, got %+v", directProv.ID, candsAfter)
	}
}

// TestInferenceTunnelAutoDiscoversAliasedModelWindow proves that when a tunnel worker connects
// with a public=local model alias (such as deepseek-4.1-flash-1017=DeepSeek-V4.1-Flash-1017),
// Autobot automatically discovers and persists max_model_len on first connect.
func TestInferenceTunnelAutoDiscoversAliasedModelWindow(t *testing.T) {
	e := newEnv(t)
	admin := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("org/repo", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	req, rawTok, err := e.st.CreateInferenceRequestWithCredit("tunnel", []int64{ws.ID}, "donor", "cn5", "", "", "deepseek-4.1-flash-1017", 64, "", true)
	if err != nil {
		t.Fatalf("CreateInferenceRequestWithCredit(max=64): %v", err)
	}
	tunProv, err := e.st.ApproveInferenceRequest(req.ID, admin, []int64{ws.ID}, 64)
	if err != nil {
		t.Fatalf("ApproveInferenceRequest(max=64): %v", err)
	}
	if tunProv.MaxConcurrent != 64 {
		t.Fatalf("expected MaxConcurrent=64, got %d", tunProv.MaxConcurrent)
	}

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"DeepSeek-V4.1-Flash-1017","max_model_len":1048576}]}`))
	}))
	defer localSrv.Close()

	proxyCtx, cancelProxy := context.WithCancel(t.Context())
	defer cancelProxy()
	go func() {
		_ = connector.RunProxy(proxyCtx, connector.ProxyConfig{
			AutobotURL:    e.srv.URL,
			Token:         rawTok,
			LocalEndpoint: localSrv.URL + "/v1",
			AllowedModels: map[string]bool{"deepseek-4.1-flash-1017": true},
			ModelAliases:  map[string]string{"deepseek-4.1-flash-1017": "DeepSeek-V4.1-Flash-1017"},
			MaxConcurrent: 2,
		})
	}()

	waitFor(t, "auto-discovered 1M context window", func() bool {
		return e.st.ModelWindow(tunProv.ID, "deepseek-4.1-flash-1017") == 1048576
	})
}
