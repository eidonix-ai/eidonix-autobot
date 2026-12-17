package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/providers"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestResolveProviderModel(t *testing.T) {
	e := newEnv(t)

	tests := []struct {
		name         string
		provID       int64
		live         []providers.Model
		canonical    string
		wantWire     string
		wantRecorded string
	}{
		{
			name:         "no probe falls back to canonical",
			provID:       100,
			live:         nil,
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "proxy with exact id and empty root (Eidonix cn4)",
			provID: 101,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1214", Root: "", Window: 1048576, OwnedBy: "organization"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "aliased legacy id with real 1214 root (@jon)",
			provID: 102,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1017",
			wantRecorded: "DeepSeek-V4.1-Flash-1214",
		},
		{
			name:   "multi-alias single-root proxy (@Dooner)",
			provID: 103,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash",
			wantRecorded: "DeepSeek-V4.1-Flash-1214",
		},
		{
			name:   "single-root proxy silently upgraded to newer checkpoint",
			provID: 104,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1225", Window: 1048576, OwnedBy: "local"},
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1225", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash",
			wantRecorded: "DeepSeek-V4.1-Flash-1225",
		},
		{
			name:   "direct flare server with 40-char hex root hash keeps canonical recorded name",
			provID: 105,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash-1214", Root: "1589ebaad349c28fa53ee02584ff0b48c1728522", Window: 1048576, OwnedBy: "flare"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "local filesystem path root is ignored",
			provID: 106,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1214", Root: "/models/deepseek-v4.1-flash-1214"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "multi-model provider does not rewrite unrelated model",
			provID: 107,
			live: []providers.Model{
				{ID: "gpt-4o", Root: "gpt-4o"},
				{ID: "gpt-4o-mini", Root: "gpt-4o-mini"},
			},
			canonical:    "gpt-5",
			wantWire:     "gpt-5",
			wantRecorded: "gpt-5",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.live != nil {
				e.ui.recordLiveModels(tc.provID, tc.live, nil)
			}
			gotWire, gotRecorded := e.ui.resolveProviderModel(tc.provID, tc.canonical)
			if gotWire != tc.wantWire || gotRecorded != tc.wantRecorded {
				t.Fatalf("resolveProviderModel(%d, %q) = (wire=%q, recorded=%q); want (wire=%q, recorded=%q)",
					tc.provID, tc.canonical, gotWire, gotRecorded, tc.wantWire, tc.wantRecorded)
			}
		})
	}
}

// End-to-end check: an aliased provider serving id="deepseek-4.1-flash-1017" with
// root="DeepSeek-V4.1-Flash-1214" receives "deepseek-4.1-flash-1017" on the wire and records
// "DeepSeek-V4.1-Flash-1214" in agent_runs.
func TestStartAgentSendsAdvertisedModelAndRecordsRoot(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var wireModels []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-4.1-flash-1017","root":"DeepSeek-V4.1-Flash-1214","owned_by":"local","max_model_len":1048576}]}`)
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			wireModels = append(wireModels, req.Model)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"All clear.\"}"}}]}}],"usage":{"prompt_tokens":50,"completion_tokens":10}}`)
		default:
			t.Logf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := e.st.CreateProvider(store.ProviderEdit{
		Name:     "epyc-flare0",
		Kind:     store.KindOpenAI,
		Endpoint: srv.URL + "/v1",
		Key:      "k",
	}, derek)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetProviderModels(p.ID, []string{"deepseek-4.1-flash-1214"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LendProvider(p, []int64{ws.ID}, derek); err != nil {
		t.Fatal(err)
	}

	// Probe live /v1/models just like CheckRoutes does at startup.
	e.ui.CheckRoutes(context.Background())

	n := workflow.Node{ID: "a1", Type: workflow.Agent, Name: "Quick Check"}
	a := workflow.AgentSettings{
		Model:       workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1214"},
		Instruction: "Say hi.",
		Goal:        "Respond.",
		MaxTurns:    5,
		MaxMinutes:  5,
		NoTools:     true,
	}
	runID, err := e.ui.startAgent(context.Background(), ws, workflow.PR, n, a, map[string]string{}, derek, false, 42)
	if err != nil {
		t.Fatalf("startAgent: %v", err)
	}

	// Wait for the background run to finish.
	deadline := time.Now().Add(5 * time.Second)
	var run *store.AgentRun
	for time.Now().Before(deadline) {
		run, err = e.st.AgentRun(runID)
		if err == nil && run.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run == nil || run.Status == "running" {
		t.Fatalf("agent run %d did not finish: %+v", runID, run)
	}
	if run.Status != "met" && run.Status != "done" {
		t.Fatalf("agent run %d unexpected status=%q run=%+v", runID, run.Status, run)
	}
	if run.Model != "DeepSeek-V4.1-Flash-1214" {
		t.Fatalf("recorded agent_runs.model = %q; want %q", run.Model, "DeepSeek-V4.1-Flash-1214")
	}
	mu.Lock()
	gotWire := append([]string(nil), wireModels...)
	mu.Unlock()
	if len(gotWire) == 0 || gotWire[0] != "deepseek-4.1-flash-1017" {
		t.Fatalf("wire models sent to /v1/chat/completions = %v; want [deepseek-4.1-flash-1017]", gotWire)
	}
}

// Decision-head traffic (e.g. GLM-5.3-Flash on Eidonix) — including active calls, repeated
// acquisitions, and failures/cooldowns — must NEVER skew round-robin order, in-flight load
// comparisons, or cooldown health of another model (e.g. deepseek-4.1-flash-1214) on the same provider.
func TestDecisionHeadsDoNotAffectModelRouting(t *testing.T) {
	pool := newProviderPool()
	now := time.Unix(1_700_000_000, 0)
	pool.now = func() time.Time { return now }

	dsCands := []store.AvailableModel{
		{ProviderID: 2, ProviderName: "Eidonix", Model: "deepseek-4.1-flash-1214", Text: true, MaxConcurrent: 20},
		{ProviderID: 6, ProviderName: "epyc-flare0", Model: "deepseek-4.1-flash-1214", Text: true, MaxConcurrent: 8},
	}
	glmCands := []store.AvailableModel{
		{ProviderID: 2, ProviderName: "Eidonix", Model: "GLM-5.3-Flash", MaxConcurrent: 20},
	}

	// Hammer GLM-5.3-Flash on Eidonix (including a 502 failure that cools down GLM-5.3-Flash,
	// plus an active in-flight GLM-5.3-Flash call).
	for i := 0; i < 10; i++ {
		_, rel, err := pool.acquire(context.Background(), glmCands, nil)
		if err != nil {
			t.Fatal(err)
		}
		rel(nil)
	}
	_, failRel, err := pool.acquire(context.Background(), glmCands, nil)
	if err != nil {
		t.Fatal(err)
	}
	failRel(errors.New("llm.eidonix.com answered 502 Bad Gateway"))
	_, holdGLM, err := pool.acquire(context.Background(), glmCands, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holdGLM(nil)

	// Now acquire deepseek-4.1-flash-1214 four times; Eidonix (2) MUST still go first and alternate
	// 2 -> 6 -> 2 -> 6 despite GLM-5.3-Flash's higher sequence, active call, and active cooldown.
	var got []int64
	for i := 0; i < 4; i++ {
		// Interleave another GLM decision call before every ds41 call.
		_, relGLM, err := pool.acquire(context.Background(), glmCands, nil)
		if err != nil {
			t.Fatal(err)
		}
		relGLM(nil)

		chosen, rel, err := pool.acquire(context.Background(), dsCands, nil)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, chosen.ProviderID)
		rel(nil)
	}
	want := []int64{2, 6, 2, 6}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ds41 round-robin order with interleaved GLM decision heads = %v; want %v", got, want)
		}
	}
}

// A failed live /v1/models probe must preserve last-known-good wire/root mappings AND cause
// eligibleModels to skip the unhealthy provider in favor of healthy pooled providers until recovery.
func TestProbeErrorPreservesMappingAndExcludesFromPool(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")

	pGood, _ := e.st.CreateProvider(store.ProviderEdit{Name: "Eidonix", Kind: store.KindOpenAI, Endpoint: "https://a.example/v1", Key: "k1"}, derek)
	e.st.SetProviderModels(pGood.ID, []string{"deepseek-4.1-flash-1214"})
	e.st.LendProvider(pGood, []int64{ws.ID}, derek)

	pDonor, _ := e.st.CreateProvider(store.ProviderEdit{Name: "sparkring03", Kind: store.KindOpenAI, Endpoint: "https://b.example/v1", Key: "k2"}, derek)
	e.st.SetProviderModels(pDonor.ID, []string{"deepseek-4.1-flash-1214"})
	e.st.LendProvider(pDonor, []int64{ws.ID}, derek)

	e.ui.recordLiveModels(pGood.ID, []providers.Model{{ID: "deepseek-4.1-flash-1214"}}, nil)
	e.ui.recordLiveModels(pDonor.ID, []providers.Model{{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1214"}}, nil)

	// Donor backend dies -> probe fails with 502.
	e.ui.recordLiveModels(pDonor.ID, nil, errors.New("502 Bad Gateway: local backend unreachable"))

	// 1. Alias mapping is preserved (never wiped to unmapped canonical).
	wire, rec := e.ui.resolveProviderModel(pDonor.ID, "deepseek-4.1-flash-1214")
	if wire != "DeepSeek-V4.1-Flash" || rec != "DeepSeek-V4.1-Flash-1214" {
		t.Fatalf("after probe error: resolveProviderModel = (%q, %q); want (DeepSeek-V4.1-Flash, DeepSeek-V4.1-Flash-1214)", wire, rec)
	}

	// 2. Pooled eligibleModels skips probe-unhealthy donor and only returns pGood.
	ref := workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1214"}
	cands, err := e.ui.eligibleModels(ws, ref, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].ProviderID != pGood.ID {
		t.Fatalf("eligibleModels while donor unhealthy = %+v; want only pGood (%d)", cands, pGood.ID)
	}

	// 3. Once donor's probe recovers, it automatically rejoins the pool.
	e.ui.recordLiveModels(pDonor.ID, []providers.Model{{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1214"}}, nil)
	cands, err = e.ui.eligibleModels(ws, ref, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 {
		t.Fatalf("eligibleModels after donor recovered = %d candidates; want 2", len(cands))
	}
}

// End-to-end check: if a downstream donor rejects a request with 403 ALLOWED_MODELS (or 502),
// pooled agent runs automatically fail over to the next healthy provider, update run attribution,
// and cool down the broken donor so subsequent requests bypass it.
func TestPooledAgentFailoverOnDonor403(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var badHits, goodHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-4.1-flash-1214"}]}`)
		case "/v1/chat/completions":
			badHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":"model not in local ALLOWED_MODELS allowlist"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(badSrv.Close)

	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-4.1-flash-1017","root":"DeepSeek-V4.1-Flash-1214"}]}`)
		case "/v1/chat/completions":
			goodHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"Recovered cleanly on backup.\"}"}}]}}],"usage":{"prompt_tokens":40,"completion_tokens":12}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(goodSrv.Close)

	// Provider 1 sorts before Provider 2 so the pool tries badSrv first.
	pBad, _ := e.st.CreateProvider(store.ProviderEdit{Name: "A-MisconfiguredDonor", Kind: store.KindOpenAI, Endpoint: badSrv.URL + "/v1", Key: "k1"}, derek)
	e.st.SetProviderModels(pBad.ID, []string{"deepseek-4.1-flash-1214"})
	e.st.LendProvider(pBad, []int64{ws.ID}, derek)

	pGood, _ := e.st.CreateProvider(store.ProviderEdit{Name: "B-HealthyBackup", Kind: store.KindOpenAI, Endpoint: goodSrv.URL + "/v1", Key: "k2"}, derek)
	e.st.SetProviderModels(pGood.ID, []string{"deepseek-4.1-flash-1214"})
	e.st.LendProvider(pGood, []int64{ws.ID}, derek)

	e.ui.CheckRoutes(context.Background())

	n := workflow.Node{ID: "a1", Type: workflow.Agent, Name: "Quick Check"}
	a := workflow.AgentSettings{
		Model:       workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1214"},
		Instruction: "Check this.",
		Goal:        "Finish.",
		MaxTurns:    5,
		MaxMinutes:  5,
		NoTools:     true,
	}
	runID, err := e.ui.startAgent(context.Background(), ws, workflow.PR, n, a, map[string]string{}, derek, false, 99)
	if err != nil {
		t.Fatalf("startAgent: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var run *store.AgentRun
	for time.Now().Before(deadline) {
		run, err = e.st.AgentRun(runID)
		if err == nil && run.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run == nil || run.Status != "met" {
		t.Fatalf("expected agent run to succeed via failover, got %+v", run)
	}
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("hits: bad=%d good=%d; want 1, 1", badHits.Load(), goodHits.Load())
	}
	if run.ProviderID != pGood.ID || run.Model != "DeepSeek-V4.1-Flash-1214" {
		t.Fatalf("expected run attribution updated to backup provider=%d model=DeepSeek-V4.1-Flash-1214, got provider=%d model=%q",
			pGood.ID, run.ProviderID, run.Model)
	}
	snap := e.ui.pool.snapshot(pBad.ID)
	if snap.ModelCoolUntil["deepseek-4.1-flash-1214"].IsZero() {
		t.Fatalf("expected pBad to be in cooldown for deepseek-4.1-flash-1214 after 403, got %+v", snap)
	}
}
