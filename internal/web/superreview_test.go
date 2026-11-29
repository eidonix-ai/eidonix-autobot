package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestSuperReviewEscalationEndToEnd(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	if err := e.st.SetSetting(publicAddressKey, "https://autobot.example.com"); err != nil {
		t.Fatal(err)
	}
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetGitHub(ws.ID, "autobot", "tok", derek); err != nil {
		t.Fatal(err)
	}

	// Track which models are called by which step, and capture GitHub comments posted.
	var mu sync.Mutex
	var calls []string
	var comments []string

	srvLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		calls = append(calls, req.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reply := `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"Reviewed by ` + req.Model + `.\"}"}}]}`
		w.Write([]byte(`{"choices":[{"message":` + reply + `}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`))
	}))
	defer srvLLM.Close()

	srvGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/42":
			w.Write([]byte(`{"number":42,"html_url":"https://github.com/o/r/pull/42","title":"Fix bug","body":"Body","state":"open","draft":false,"author_association":"CONTRIBUTOR","user":{"login":"alice"},"head":{"sha":"abc1234567890"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/42/files":
			w.Write([]byte(`[{"filename":"main.go","status":"modified","additions":5,"deletions":1,"patch":"@@ -1 +1 @@\n-a\n+b"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/42/comments":
			w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/42/comments":
			w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/42/comments":
			var body struct {
				Body string `json:"body"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			mu.Lock()
			comments = append(comments, body.Body)
			id := len(comments)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id":` + strconvItoa(id) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvGH.Close()
	e.ui.gh = &github.Client{BaseURL: srvGH.URL}

	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: srvLLM.URL + "/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "frontier-super", "alt-model"})
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	// Build PR workflow: pr_ready -> explore (local-fast) -> final_review (Default Agent) -> post ({run:super_review_callout}).
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "exp", Type: workflow.Agent, Name: "explore", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Explore", Goal: "Done", OutputTo: "explore", NoTools: true, MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "fin", Type: workflow.Agent, Name: "Final review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Review {explore.report}", Goal: "Done", OutputTo: "final_review", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "post", Type: workflow.Post, Name: "Post 2", Settings: mustJSON(workflow.PostSettings{
				GitHub:  true,
				Message: "## Review\n{final_review.report}\n\n{run:super_review_callout}",
			})},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "exp", In: "in"},
			{From: "exp", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "post", In: "in"},
		},
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}

	// 1. Run the initial workflow (local-fast).
	runID, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, runID)

	mu.Lock()
	if len(comments) != 1 {
		t.Fatalf("expected 1 GitHub comment after local run, got %d", len(comments))
	}
	firstComment := comments[0]
	initialCalls := append([]string(nil), calls...)
	mu.Unlock()

	if len(initialCalls) != 2 || initialCalls[0] != "local-fast" || initialCalls[1] != "local-fast" {
		t.Fatalf("expected 2 local-fast calls (explore + final), got %v", initialCalls)
	}
	m := regexp.MustCompile(`https://autobot\.example\.com/r/([A-Za-z0-9_-]+)`).FindStringSubmatch(firstComment)
	if len(m) != 2 {
		t.Fatalf("expected one-time SuperAgent link in local review comment, got:\n%s", firstComment)
	}
	token := m[1]

	// 2. Unauthenticated GET /r/{token} (crawler/human click) must NOT trigger a run and must render model picker.
	resp, err := http.Get(e.srv.URL + "/r/" + token)
	if err != nil {
		t.Fatal(err)
	}
	getBodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	getBody := string(getBodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /r/%s: status=%d body=%s", token, resp.StatusCode, getBody)
	}
	if !strings.Contains(resp.Header.Get("X-Robots-Tag"), "noindex") {
		t.Fatalf("missing noindex header: %q", resp.Header.Get("X-Robots-Tag"))
	}
	if !strings.Contains(getBody, "frontier-super") || !strings.Contains(getBody, "alt-model") {
		t.Fatalf("GET page missing model dropdown options:\n%s", getBody)
	}
	if tokRow, _ := e.st.SuperReviewToken(token); !tokRow.UsedAt.IsZero() {
		t.Fatal("GET must never consume the one-time token")
	}

	// 3. POST with bad nonce must be rejected without consuming the token.
	badResp, err := http.PostForm(e.srv.URL+"/r/"+token, url.Values{"nonce": {"bad"}})
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad nonce: want 400, got %d", badResp.StatusCode)
	}
	if tokRow, _ := e.st.SuperReviewToken(token); !tokRow.UsedAt.IsZero() {
		t.Fatal("bad nonce POST must not consume token")
	}

	// 4. POST with valid nonce and chosen model ("alt-model") triggers ONLY Final review + Post (NOT explore!).
	nm := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(getBody)
	if len(nm) != 2 {
		t.Fatalf("nonce input not found in GET page:\n%s", getBody)
	}
	chosenVal := modelValue(workflow.ModelRef{Provider: prov.ID, Model: "alt-model"})
	okResp, err := http.PostForm(e.srv.URL+"/r/"+token, url.Values{
		"nonce": {nm[1]},
		"model": {chosenVal},
	})
	if err != nil {
		t.Fatal(err)
	}
	okBodyBytes, _ := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || !strings.Contains(string(okBodyBytes), "Re-review queued") {
		t.Fatalf("POST /r/%s: status=%d body=%s", token, okResp.StatusCode, string(okBodyBytes))
	}

	tokRow, err := e.st.SuperReviewToken(token)
	if err != nil || tokRow.UsedAt.IsZero() || tokRow.NewRun == 0 {
		t.Fatalf("token not claimed/linked: %+v err=%v", tokRow, err)
	}
	waitRunDone(t, e.st, tokRow.NewRun)

	mu.Lock()
	afterCalls := append([]string(nil), calls...)
	afterComments := append([]string(nil), comments...)
	mu.Unlock()

	// Exactly ONE new LLM call (alt-model on Final review — explore was NOT re-run!).
	if len(afterCalls) != 3 || afterCalls[2] != "alt-model" {
		t.Fatalf("expected exactly 1 escalated call on alt-model (skipping explore), got %v", afterCalls)
	}
	// Escalated comment must NOT include another /r/ escalation link.
	if len(afterComments) != 2 {
		t.Fatalf("expected 2 GitHub comments total, got %d", len(afterComments))
	}
	if strings.Contains(afterComments[1], "/r/") {
		t.Fatalf("escalated review comment must not contain another escalation link:\n%s", afterComments[1])
	}

	// 5. Re-submitting the same token must report already used and NOT start a 3rd run.
	dupResp, err := http.PostForm(e.srv.URL+"/r/"+token, url.Values{"nonce": {nm[1]}})
	if err != nil {
		t.Fatal(err)
	}
	dupBodyBytes, _ := io.ReadAll(dupResp.Body)
	dupResp.Body.Close()
	if !strings.Contains(string(dupBodyBytes), "already requested") {
		t.Fatalf("duplicate POST should report already requested: %s", string(dupBodyBytes))
	}
}

func TestConditionRoutesFirstRunVsActivityAndEscalates(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	if err := e.st.SetSetting(publicAddressKey, "https://autobot.example.com"); err != nil {
		t.Fatal(err)
	}
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetGitHub(ws.ID, "autobot", "tok", derek); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []string
	var comments []string

	srvLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		calls = append(calls, req.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reply := `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"Reviewed by ` + req.Model + `.\"}"}}]}`
		w.Write([]byte(`{"choices":[{"message":` + reply + `}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`))
	}))
	defer srvLLM.Close()

	srvGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/42":
			w.Write([]byte(`{"number":42,"html_url":"https://github.com/o/r/pull/42","title":"Fix bug","body":"Body","state":"open","draft":false,"author_association":"CONTRIBUTOR","user":{"login":"alice"},"head":{"sha":"abc1234567890"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/42/files":
			w.Write([]byte(`[{"filename":"main.go","status":"modified","additions":5,"deletions":1,"patch":"@@ -1 +1 @@\n-a\n+b"}]`))
		case r.Method == http.MethodGet && (r.URL.Path == "/repos/o/r/issues/42/comments" || r.URL.Path == "/repos/o/r/pulls/42/comments"):
			w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/42/comments":
			var body struct {
				Body string `json:"body"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			mu.Lock()
			comments = append(comments, body.Body)
			id := len(comments)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id":` + strconvItoa(id) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvGH.Close()
	e.ui.gh = &github.Client{BaseURL: srvGH.URL}

	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: srvLLM.URL + "/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "frontier-super"})
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "evready", Type: "pr_ready"},
			{ID: "evact", Type: "pr_activity"},
			{ID: "cond", Type: workflow.Condition, Name: "Is Re-review?", Settings: mustJSON(workflow.ConditionSettings{
				Match: "all", Tag: "run:trigger", TagHas: "activity",
			})},
			{ID: "fin1", Type: workflow.Agent, Name: "Final review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Round 1", Goal: "Done", ModelTier: "super", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "fin2", Type: workflow.Agent, Name: "Re-review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Round 2", Goal: "Done", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "post1", Type: workflow.Post, Name: "Post 2", Settings: mustJSON(workflow.PostSettings{
				GitHub: true, Message: "R1: {final_review.report}\n{run:super_review_callout}",
			})},
			{ID: "post2", Type: workflow.Post, Name: "Post Re-review", Settings: mustJSON(workflow.PostSettings{
				GitHub: true, Message: "R2: {re_review.report}\n{run:super_review_callout}",
			})},
			{ID: "jnc", Type: workflow.Junction, Name: "Gather Final Review"},
			{ID: "after", Type: workflow.CaseEntry, Name: "Audit", Settings: mustJSON(workflow.CaseEntrySettings{
				Entry: "Joined: {input.report}",
			})},
		},
		Links: []workflow.Link{
			{From: "evready", Out: "out", To: "cond", In: "in"},
			{From: "evact", Out: "out", To: "cond", In: "in"},
			{From: "cond", Out: "no", To: "fin1", In: "in"},
			{From: "cond", Out: "yes", To: "fin2", In: "in"},
			{From: "fin1", Out: "out", To: "post1", In: "in"},
			{From: "fin2", Out: "out", To: "post2", In: "in"},
			{From: "fin1", Out: "out", To: "jnc", In: "in"},
			{From: "fin2", Out: "out", To: "jnc", In: "in"},
			{From: "jnc", Out: "out", To: "after", In: "in"},
		},
	}
	if err := g.Check(workflow.PR); err != nil {
		t.Fatalf("g.Check: %v", err)
	}
	if probs := e.ui.templateProblems(g, workflow.PR); len(probs) != 0 {
		t.Fatalf("unexpected templateProblems: %v", probs)
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}

	// Run 1: pr_ready -> cond=no -> fin1 (frontier-super) -> post1 (NO /r/ button).
	r1, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "evready", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r1)

	// Run 2: pr_activity -> cond=yes -> fin2 (local-fast) -> post2 (HAS /r/ button).
	r2, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "evact", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r2)

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	gotComments := append([]string(nil), comments...)
	mu.Unlock()

	if len(gotCalls) != 2 || gotCalls[0] != "frontier-super" || gotCalls[1] != "local-fast" {
		t.Fatalf("expected [frontier-super local-fast], got %v", gotCalls)
	}
	if len(gotComments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(gotComments))
	}
	if strings.Contains(gotComments[0], "/r/") {
		t.Fatalf("Round 1 Super Agent review must not include escalation link:\n%s", gotComments[0])
	}
	if !strings.Contains(gotComments[1], "/r/") {
		t.Fatalf("Round 2 Default Agent review must include escalation link:\n%s", gotComments[1])
	}
	steps2, _ := e.st.WorkflowSteps(r2)
	if !strings.Contains(steps2["after"].Output, "Reviewed by local-fast.") {
		t.Fatalf("expected Junction downstream step to receive re-review report, got %q", steps2["after"].Output)
	}
}

func waitRunDone(t *testing.T, st *store.Store, id int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := st.WorkflowRun(id)
		if err == nil && r != nil && (r.Status == "done" || r.Status == "failed") {
			if r.Status != "done" {
				steps, _ := st.WorkflowSteps(id)
				t.Fatalf("run %d ended with status=%s steps=%+v", id, r.Status, steps)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %d did not finish in time", id)
}

func strconvItoa(n int) string {
	return string(rune('0' + n))
}
