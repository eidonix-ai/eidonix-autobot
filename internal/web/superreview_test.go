package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestSuperReviewDisabledWithoutCanvasBlock(t *testing.T) {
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
	var comments []string
	srvLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"Reviewed.\"}"}}]}`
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
			w.Write([]byte(`{"id":` + strconv.Itoa(id) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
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

	// No PR Super Review block on the canvas: even with Defaults.Super set and {run:super_review_callout}
	// in Post, no escalation token may be minted and no callout may be rendered.
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "fin", Type: workflow.Agent, Name: "Final review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Review", Goal: "Done", OutputTo: "final_review", NoTools: true, MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "post", Type: workflow.Post, Name: "Post 2", Settings: mustJSON(workflow.PostSettings{
				GitHub:  true,
				Message: "## Review\n{final_review.report}\n\n{run:super_review_callout}",
			})},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "post", In: "in"},
		},
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}
	runID, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, runID)

	mu.Lock()
	got := comments[0]
	mu.Unlock()
	if strings.Contains(got, "SuperAgent") || strings.Contains(got, "/r/") {
		t.Fatalf("expected no hidden escalation callout without a PR Super Review block, got:\n%s", got)
	}
	if _, err := e.st.LatestSuperReviewToken(ws.ID, 42, "abc1234567890"); err != store.ErrNotFound {
		t.Fatalf("expected no token minted without canvas block, got err=%v", err)
	}
}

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
	if err := e.st.SetGitHub(ws.ID, "flare-autobot", "tok", derek); err != nil {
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
			w.Write([]byte(`{"id":` + strconv.Itoa(id) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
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
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "glm-decision", "frontier-super", "alt-model"})
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	// Build PR workflow with an explicit PR Super Review block linked directly to Final review,
	// offering ONLY frontier-super and alt-model (excluding local-fast and glm-decision).
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "sup", Type: workflow.PRSuperReview, Name: "SuperAgent Review", Settings: mustJSON(workflow.EventSettings{
				SummonPhrase:     "@flare-autobot",
				AllowAuthor:      true,
				AllowContributor: true,
				AllowMaintainer:  true,
				AllowedModels: []workflow.ModelRef{
					{Provider: prov.ID, Model: "frontier-super"},
					{Provider: prov.ID, Model: "alt-model"},
				},
			})},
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
			{From: "sup", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "post", In: "in"},
		},
	}
	if err := g.Check(workflow.PR); err != nil {
		t.Fatalf("g.Check: %v", err)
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
	// Callout tells authorized GitHub callers how to summon and does NOT expose a public /r/ link.
	if !strings.Contains(firstComment, "`@flare-autobot super`") || strings.Contains(firstComment, "/r/") {
		t.Fatalf("expected GitHub summon callout (without public /r/ link), got:\n%s", firstComment)
	}
	tokRow, err := e.st.LatestSuperReviewToken(ws.ID, 42, "abc1234567890")
	if err != nil {
		t.Fatalf("expected minted super review token: %v", err)
	}
	token := tokRow.Token

	// 2. Unauthenticated GET and POST /r/{token} must be rejected (redirected to /login).
	anon := e.browser()
	if code, _ := anon.get("/r/" + token); code != http.StatusSeeOther {
		t.Fatalf("unauthenticated GET /r/%s: want 303 redirect to /login, got %d", token, code)
	}
	if code, loc, _ := anon.post("/r/"+token, url.Values{"nonce": {"bad"}}); code != http.StatusSeeOther || !strings.HasPrefix(loc, "/login") {
		t.Fatalf("unauthenticated POST /r/%s: want 303 /login, got %d %q", token, code, loc)
	}

	// 3. Authenticated GET /r/{token} must NOT consume token and must list ONLY allowed models.
	auth := e.signIn("derek")
	code, getBody := auth.get("/r/" + token)
	if code != http.StatusOK {
		t.Fatalf("authenticated GET /r/%s: status=%d body=%s", token, code, getBody)
	}
	if !strings.Contains(getBody, "frontier-super") || !strings.Contains(getBody, "alt-model") {
		t.Fatalf("GET page missing configured allowed models:\n%s", getBody)
	}
	if strings.Contains(getBody, "local-fast") || strings.Contains(getBody, "glm-decision") {
		t.Fatalf("GET page leaked unallowed workspace models:\n%s", getBody)
	}
	if tokCheck, _ := e.st.SuperReviewToken(token); !tokCheck.UsedAt.IsZero() {
		t.Fatal("GET must never consume the one-time token")
	}

	// 4. POST with an unallowed workspace model ("local-fast") must be rejected without consuming token.
	nm := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(getBody)
	if len(nm) != 2 {
		t.Fatalf("nonce input not found in GET page:\n%s", getBody)
	}
	cm := csrfRE.FindStringSubmatch(getBody)
	if len(cm) != 2 {
		t.Fatalf("csrf input not found in GET page:\n%s", getBody)
	}
	csrf := cm[1]
	badModelVal := modelValue(workflow.ModelRef{Provider: prov.ID, Model: "local-fast"})
	badCode, _, badBody := auth.post("/r/"+token, url.Values{"csrf": {csrf}, "nonce": {nm[1]}, "model": {badModelVal}})
	if badCode != http.StatusBadRequest || !strings.Contains(badBody, "not allowed") {
		t.Fatalf("unallowed model POST: want 400 not allowed, got %d %s", badCode, badBody)
	}
	if tokCheck, _ := e.st.SuperReviewToken(token); !tokCheck.UsedAt.IsZero() {
		t.Fatal("unallowed model POST must not consume token")
	}

	// 5. POST with valid nonce and allowed model ("alt-model") triggers ONLY Final review + Post (NOT explore!).
	chosenVal := modelValue(workflow.ModelRef{Provider: prov.ID, Model: "alt-model"})
	okCode, _, okBody := auth.post("/r/"+token, url.Values{
		"csrf":  {csrf},
		"nonce": {nm[1]},
		"model": {chosenVal},
	})
	if okCode != http.StatusOK || !strings.Contains(okBody, "Re-review queued") {
		t.Fatalf("POST /r/%s: status=%d body=%s", token, okCode, okBody)
	}

	tokRow, err = e.st.SuperReviewToken(token)
	if err != nil || tokRow.UsedAt.IsZero() || tokRow.NewRun == 0 {
		t.Fatalf("token not claimed/linked: %+v err=%v", tokRow, err)
	}
	waitRunDone(t, e.st, tokRow.NewRun)

	mu.Lock()
	afterCalls := append([]string(nil), calls...)
	afterComments := append([]string(nil), comments...)
	mu.Unlock()

	if len(afterCalls) != 3 || afterCalls[2] != "alt-model" {
		t.Fatalf("expected exactly 1 escalated call on alt-model (skipping explore), got %v", afterCalls)
	}
	if len(afterComments) != 2 {
		t.Fatalf("expected 2 GitHub comments total, got %d", len(afterComments))
	}
	if strings.Contains(afterComments[1], "Want a frontier second opinion") {
		t.Fatalf("escalated review comment must not contain another escalation callout:\n%s", afterComments[1])
	}

	// 6. Re-submitting the same token must report already used and NOT start a 3rd run.
	dupCode, _, dupBody := auth.post("/r/"+token, url.Values{"csrf": {csrf}, "nonce": {nm[1]}})
	if dupCode != http.StatusOK || !strings.Contains(dupBody, "already requested") {
		t.Fatalf("duplicate POST should report already requested: %d %s", dupCode, dupBody)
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
	if err := e.st.SetGitHub(ws.ID, "flare-autobot", "tok", derek); err != nil {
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
			w.Write([]byte(`{"id":` + strconv.Itoa(id) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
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
			{ID: "sup", Type: workflow.PRSuperReview, Name: "SuperAgent Review", Settings: mustJSON(workflow.EventSettings{
				SummonPhrase:     "@flare-autobot",
				AllowAuthor:      true,
				AllowContributor: true,
				AllowMaintainer:  true,
			})},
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
			{From: "sup", Out: "out", To: "cond", In: "in"},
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

	// Run 1: pr_ready -> cond=no -> fin1 (frontier-super) -> post1 (NO escalation callout).
	r1, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "evready", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r1)

	// Run 2: pr_activity -> cond=yes -> fin2 (local-fast) -> post2 (HAS escalation callout via sup -> cond -> fin2).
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
	if strings.Contains(gotComments[0], "SuperAgent") {
		t.Fatalf("Round 1 Super Agent review must not include escalation callout:\n%s", gotComments[0])
	}
	if !strings.Contains(gotComments[1], "`@flare-autobot super`") {
		t.Fatalf("Round 2 Default Agent review must include escalation callout:\n%s", gotComments[1])
	}
	steps2, _ := e.st.WorkflowSteps(r2)
	if !strings.Contains(steps2["after"].Output, "Reviewed by local-fast.") {
		t.Fatalf("expected Junction downstream step to receive re-review report, got %q", steps2["after"].Output)
	}
}

func TestSuperReviewGitHubSummonAuthorizationAndPoller(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetGitHub(ws.ID, "flare-autobot", "tok", derek); err != nil {
		t.Fatal(err)
	}

	type ghComment struct {
		ID          int64
		Number      int
		Author      string
		Association string
		Body        string
		Updated     time.Time
	}
	var mu sync.Mutex
	var calls []string
	var posted []string
	var repoComments []ghComment
	prs := map[int]struct {
		Author string
		SHA    string
	}{
		42: {Author: "alice", SHA: "sha4200000000"},
		43: {Author: "dave", SHA: "sha4300000000"},
	}
	roles := map[string]string{
		"carol": "write",
	}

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

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	e.ui.poll.now = func() time.Time { return now }

	srvGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r":
			w.Write([]byte(`{"default_branch":"main"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls":
			var out []map[string]any
			for num, pr := range prs {
				out = append(out, map[string]any{
					"number": num, "state": "open", "draft": false, "title": "PR",
					"user":       map[string]any{"login": pr.Author},
					"head":       map[string]any{"sha": pr.SHA},
					"base":       map[string]any{"ref": "main"},
					"updated_at": now.Format(time.RFC3339),
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/comments":
			var out []map[string]any
			for _, c := range repoComments {
				out = append(out, map[string]any{
					"id":                 c.ID,
					"body":               c.Body,
					"author_association": c.Association,
					"issue_url":          "https://api.github.com/repos/o/r/issues/" + strconv.Itoa(c.Number),
					"updated_at":         c.Updated.Format(time.RFC3339),
					"user":               map[string]any{"login": c.Author},
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(`[{"filename":"main.go","status":"modified","additions":5,"deletions":1,"patch":"@@ -1 +1 @@\n-a\n+b"}]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
			w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
			num, _ := strconv.Atoi(numStr)
			pr, ok := prs[num]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": num, "html_url": "https://github.com/o/r/pull/" + numStr,
				"title": "PR " + numStr, "body": "Body", "state": "open", "draft": false,
				"author_association": "NONE",
				"user":               map[string]any{"login": pr.Author},
				"head":               map[string]any{"sha": pr.SHA},
				"base":               map[string]any{"ref": "main"},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
			mid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"), "/comments")
			num, _ := strconv.Atoi(mid)
			var out []map[string]any
			for _, c := range repoComments {
				if c.Number != num {
					continue
				}
				out = append(out, map[string]any{
					"body":               c.Body,
					"author_association": c.Association,
					"created_at":         c.Updated.Format(time.RFC3339),
					"user":               map[string]any{"login": c.Author},
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
			var body struct {
				Body string `json:"body"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			posted = append(posted, body.Body)
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id":` + strconv.Itoa(len(posted)) + `,"html_url":"https://github.com/o/r/pull/42#issuecomment-1"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/collaborators/") && strings.HasSuffix(r.URL.Path, "/permission"):
			who := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/collaborators/"), "/permission")
			perm := roles[who]
			if perm == "" {
				perm = "none"
			}
			w.Write([]byte(`{"permission":"` + perm + `"}`))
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
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "glm-decision", "frontier-super", "alt-model"})
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready", Settings: mustJSON(workflow.EventSettings{
				Mode: "always", SummonPhrase: "@flare-autobot", TrustedOnly: true, Authors: "all", OverLimit: "skip", WaitCI: "no",
			})},
			{ID: "evact", Type: "pr_activity", Settings: mustJSON(workflow.EventSettings{
				Mode: "always", SummonPhrase: "@flare-autobot", TrustedOnly: true, Activity: []string{"comments"}, QuietMinutes: 0, Authors: "all", OverLimit: "skip", WaitCI: "no",
			})},
			{ID: "sup", Type: workflow.PRSuperReview, Name: "SuperAgent Review", Settings: mustJSON(workflow.EventSettings{
				SummonPhrase:     "@flare-autobot",
				AllowAuthor:      true,
				AllowContributor: true,
				AllowMaintainer:  true,
				AllowedModels: []workflow.ModelRef{
					{Provider: prov.ID, Model: "frontier-super"},
					{Provider: prov.ID, Model: "alt-model"},
				},
			})},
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
			{From: "evact", Out: "out", To: "exp", In: "in"},
			{From: "exp", Out: "out", To: "fin", In: "in"},
			{From: "sup", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "post", In: "in"},
		},
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	// Baseline poller (marks existing PRs #42 and #43 as seen).
	e.ui.pollRound(t.Context())

	// Run initial local-fast reviews on PR #42 and PR #43 so both mint one-time tokens.
	r42, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 42, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r42)
	r43, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 43, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r43)

	mu.Lock()
	calls = nil
	mu.Unlock()

	addComment := func(num int, who, assoc, body string) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Minute)
		repoComments = append(repoComments, ghComment{
			ID: int64(len(repoComments) + 1), Number: num, Author: who, Association: assoc, Body: body, Updated: now,
		})
	}

	// A. General public stranger ("mallory", NONE) comments "@flare-autobot super" -> MUST BE REJECTED!
	addComment(42, "mallory", "NONE", "@flare-autobot super")
	e.ui.pollRound(t.Context())
	time.Sleep(150 * time.Millisecond)

	tok42, err := e.st.LatestSuperReviewToken(ws.ID, 42, "sha4200000000")
	if err != nil || !tok42.UsedAt.IsZero() {
		t.Fatalf("stranger must not consume token: %+v err=%v", tok42, err)
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Fatalf("stranger super-summon must not launch any LLM calls (neither super nor regular), got %v", calls)
	}
	mu.Unlock()

	// B. PR author ("alice", NONE association) comments "@flare-autobot:super" -> ALLOWED!
	//    Must clone ONLY Final review on frontier-super and NOT start a duplicate pr_activity run.
	addComment(42, "alice", "NONE", "@flare-autobot:super")
	e.ui.pollRound(t.Context())
	tok42, err = e.st.LatestSuperReviewToken(ws.ID, 42, "sha4200000000")
	if err != nil || tok42.UsedAt.IsZero() || tok42.NewRun == 0 {
		t.Fatalf("PR author super-summon should claim token and start run: %+v err=%v", tok42, err)
	}
	waitRunDone(t, e.st, tok42.NewRun)

	mu.Lock()
	gotAfterAlice := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotAfterAlice) != 1 || gotAfterAlice[0] != "frontier-super" {
		t.Fatalf("expected exactly 1 frontier-super call (no explore, no duplicate pr_activity), got %v", gotAfterAlice)
	}

	// C. Duplicate summon on the same SHA by maintainer ("carol") -> deduped cleanly.
	addComment(42, "carol", "COLLABORATOR", "@flare-autobot please run a super review")
	e.ui.pollRound(t.Context())
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	if len(calls) != 1 {
		t.Fatalf("duplicate super-summon on same SHA must not trigger a second run, got %v", calls)
	}
	mu.Unlock()

	// D. GitHub CONTRIBUTOR ("bob", not PR author, no write role) requests allowed "alt-model" on PR #43 -> ALLOWED!
	addComment(43, "bob", "CONTRIBUTOR", "@flare-autobot: super alt-model")
	e.ui.pollRound(t.Context())
	tok43, err := e.st.LatestSuperReviewToken(ws.ID, 43, "sha4300000000")
	if err != nil || tok43.UsedAt.IsZero() || tok43.NewRun == 0 {
		t.Fatalf("contributor super-summon should claim token and start run: %+v err=%v", tok43, err)
	}
	waitRunDone(t, e.st, tok43.NewRun)

	mu.Lock()
	gotAfterBob := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotAfterBob) != 2 || gotAfterBob[1] != "alt-model" {
		t.Fatalf("expected contributor summon to run allowed alt-model, got %v", gotAfterBob)
	}
}

func TestSuperReviewCanvasFormSave(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: "http://127.0.0.1:1/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "frontier-super", "alt-model"})
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super: workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
		},
		Nodes: []workflow.Node{
			{ID: "sup", Type: workflow.PRSuperReview, Name: "PR Super Review"},
		},
	}
	rawG, _ := json.Marshal(g)
	ver, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek)
	if err != nil {
		t.Fatal(err)
	}

	b := e.signIn("derek")
	code, form := b.get("/w/o/r/workflows/pr/nodes/sup")
	if code != http.StatusOK || !strings.Contains(form, `name="allowed_models"`) || !strings.Contains(form, `name="allow_contributor"`) {
		t.Fatalf("GET pr_super_review node form: code=%d body=%s", code, form)
	}

	frontierVal := modelValue(workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"})
	altVal := modelValue(workflow.ModelRef{Provider: prov.ID, Model: "alt-model"})
	pcode, _, pbody := b.post("/w/o/r/workflows/pr/nodes/sup", url.Values{
		"csrf":              {b.csrf()},
		"version":           {strconv.Itoa(ver)},
		"name":              {"SuperAgent Escalation"},
		"summon_phrase":     {"@flare-autobot"},
		"allow_author":      {"on"},
		"allow_contributor": {"on"},
		"allow_maintainer":  {"on"},
		"super_model":       {"super"},
		"allowed_models":    {frontierVal, altVal},
	})
	if pcode != http.StatusOK {
		t.Fatalf("POST pr_super_review node form: code=%d body=%s", pcode, pbody)
	}

	wf, err := e.st.Workflow(ws.ID, workflow.PR)
	if err != nil {
		t.Fatal(err)
	}
	var saved workflow.Graph
	if err := json.Unmarshal([]byte(wf.Graph), &saved); err != nil {
		t.Fatal(err)
	}
	ev, err := workflow.EventSettingsOf(saved.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	if ev.SummonPhrase != "@flare-autobot" || !ev.AllowAuthor || !ev.AllowContributor || !ev.AllowMaintainer || len(ev.AllowedModels) != 2 {
		t.Fatalf("unexpected saved PRSuperReview settings: %+v", ev)
	}
}

func TestMergeRiskDecisionWithModelOverrideAndEscalation(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	if err := e.st.SetSetting(publicAddressKey, "https://autobot.example.com"); err != nil {
		t.Fatal(err)
	}
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetGitHub(ws.ID, "flare-autobot", "tok", derek); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []string // "model@kind"
	var comments []string
	riskChoice := "medium_high"

	srvLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Tools    []any  `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		w.Header().Set("Content-Type", "application/json")

		// Decision block calls /v1/decisions.
		if r.URL.Path == "/v1/decisions" {
			mu.Lock()
			choice := riskChoice
			calls = append(calls, req.Model+":decision="+choice)
			mu.Unlock()
			other := "low"
			if choice == "low" {
				other = "medium_high"
			}
			w.Write([]byte(`{"answers":[{"choice":"` + choice + `","probabilities":[{"value":"` + choice + `","probability":0.9},{"value":"` + other + `","probability":0.1}]}]}`))
			return
		}
		stepTag := "agent"
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "STEP_EXPLORE") {
				stepTag = "explore"
			} else if strings.Contains(m.Content, "STEP_FINAL") {
				stepTag = "final"
			} else if strings.Contains(m.Content, "STEP_FMT") {
				stepTag = "fmt"
			} else if strings.Contains(m.Content, "STEP_AFTER") {
				stepTag = "after"
			}
		}
		mu.Lock()
		calls = append(calls, req.Model+":"+stepTag)
		mu.Unlock()
		reply := `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"` + stepTag + ` by ` + req.Model + `\"}"}}]}`
		w.Write([]byte(`{"choices":[{"message":` + reply + `}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`))
	}))
	defer srvLLM.Close()

	prSHA := map[int]string{
		50: "highrisk50000",
		51: "lowrisk510000",
	}
	srvGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(`[{"filename":"main.go","status":"modified","additions":5,"deletions":1,"patch":"@@ -1 +1 @@\n-a\n+b"}]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
			w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
			w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
			num, _ := strconv.Atoi(numStr)
			sha := prSHA[num]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": num, "html_url": "https://github.com/o/r/pull/" + numStr,
				"title": "PR " + numStr, "body": "Body", "state": "open", "draft": false,
				"author_association": "CONTRIBUTOR",
				"user":               map[string]any{"login": "alice"},
				"head":               map[string]any{"sha": sha},
				"base":               map[string]any{"ref": "main"},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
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
			w.Write([]byte(`{"id":` + strconv.Itoa(id) + `,"html_url":"https://github.com/o/r/pull/50#issuecomment-1"}`))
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
	_ = e.st.SetProviderModels(prov.ID, []string{"local-fast", "glm-decision", "frontier-super"})
	_ = e.st.SetProviderRoutes(prov.ID, true, false)
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	// Topology:
	//   pr_ready -> explore -> merge_risk (low | medium_high)
	//     low         -> fin -> fmt (NoTools) -> post
	//     medium_high -> mo (Model Override: Super, scope=next) -> fin -> after (Agent)
	//   sup (PR Super Review) -> mo
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent:    workflow.ModelRef{Provider: prov.ID, Model: "local-fast"},
			Super:    workflow.ModelRef{Provider: prov.ID, Model: "frontier-super"},
			Decision: workflow.ModelRef{Provider: prov.ID, Model: "glm-decision"},
		},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "sup", Type: workflow.PRSuperReview, Name: "SuperAgent Review", Settings: mustJSON(workflow.EventSettings{
				SummonPhrase: "@flare-autobot", AllowAuthor: true, AllowContributor: true, AllowMaintainer: true,
			})},
			{ID: "exp", Type: workflow.Agent, Name: "explore", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "STEP_EXPLORE", Goal: "Done", OutputTo: "explore", NoTools: true, MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "risk", Type: workflow.Decision, Name: "Merge Risk", Settings: mustJSON(workflow.DecisionSettings{
				Context: "{explore.report}", Question: "What is the merge risk?", Output: "decision",
				Choices: []workflow.Choice{
					{Name: "low", Description: "Low risk or docs"},
					{Name: "medium_high", Description: "Medium or high risk"},
				},
			})},
			{ID: "mo", Type: workflow.ModelOverride, Name: "Use Super Agent", Settings: mustJSON(workflow.ModelOverrideSettings{
				ModelTier: "super", Scope: "next",
			})},
			{ID: "fin", Type: workflow.Agent, Name: "Final review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "STEP_FINAL {explore.report}", Goal: "Done", OutputTo: "final_review", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "fmt", Type: workflow.Agent, Name: "Post summary", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "STEP_FMT {input.report}", Goal: "Done", OutputTo: "post_summary", NoTools: true, MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "after", Type: workflow.Agent, Name: "After review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "STEP_AFTER {final_review.report}", Goal: "Done", OutputTo: "after_review", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "post", Type: workflow.Post, Name: "Post 2", Settings: mustJSON(workflow.PostSettings{
				GitHub:  true,
				Message: "## Review\n{post_summary.report}\n\n{run:super_review_callout}",
			})},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "exp", In: "in"},
			{From: "exp", Out: "out", To: "risk", In: "in"},
			{From: "risk", Out: "low", To: "fin", In: "in"},
			{From: "risk", Out: "medium_high", To: "mo", In: "in"},
			{From: "sup", Out: "out", To: "mo", In: "in"},
			{From: "mo", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "fmt", In: "in"},
			{From: "fin", Out: "out", To: "after", In: "in"},
			{From: "fmt", Out: "out", To: "post", In: "in"},
		},
	}
	if err := g.Check(workflow.PR); err != nil {
		t.Fatalf("g.Check: %v", err)
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}

	// 1. Medium/High risk PR #50 -> Merge Risk routes through Model Override: Super.
	//    fin MUST run on frontier-super; fmt (NoTools) and after (beyond scope="next") MUST stay local-fast;
	//    Post 2 MUST NOT include escalation callout or mint a token.
	r50, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 50, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r50)

	mu.Lock()
	highCalls := append([]string(nil), calls...)
	highComment := comments[0]
	calls = nil
	mu.Unlock()

	hasCall := func(list []string, want string) bool {
		for _, c := range list {
			if c == want {
				return true
			}
		}
		return false
	}
	if !hasCall(highCalls, "local-fast:explore") || !hasCall(highCalls, "frontier-super:final") || !hasCall(highCalls, "local-fast:fmt") || !hasCall(highCalls, "local-fast:after") {
		t.Fatalf("unexpected model routing on medium_high PR #50: %v", highCalls)
	}
	if strings.Contains(highComment, "SuperAgent") {
		t.Fatalf("medium_high auto-Super review must suppress escalation callout, got:\n%s", highComment)
	}
	if _, err := e.st.LatestSuperReviewToken(ws.ID, 50, "highrisk50000"); err != store.ErrNotFound {
		t.Fatalf("medium_high auto-Super review must not mint escalation token, err=%v", err)
	}

	// 2. Low risk PR #51 -> Merge Risk takes low branch, skipping Model Override.
	//    fin runs on local-fast (budget protected!) and Post 2 includes the escalation callout + token.
	mu.Lock()
	riskChoice = "low"
	mu.Unlock()
	r51, err := e.ui.startWorkflow(t.Context(), ws, workflow.PR, "ev", 51, false, derek)
	if err != nil {
		t.Fatal(err)
	}
	waitRunDone(t, e.st, r51)

	mu.Lock()
	lowCalls := append([]string(nil), calls...)
	lowComment := comments[1]
	calls = nil
	mu.Unlock()

	if !hasCall(lowCalls, "local-fast:final") || hasCall(lowCalls, "frontier-super:final") {
		t.Fatalf("expected low-risk PR #51 to stay on local-fast, got %v", lowCalls)
	}
	if !strings.Contains(lowComment, "`@flare-autobot super`") {
		t.Fatalf("expected low-risk PR #51 to include SuperAgent override callout, got:\n%s", lowComment)
	}
	tok51, err := e.st.LatestSuperReviewToken(ws.ID, 51, "lowrisk510000")
	if err != nil {
		t.Fatalf("expected minted escalation token for low-risk PR #51: %v", err)
	}

	// 3. Override the low-risk budget decision via authenticated /r/{token} -> re-runs ONLY fin on frontier-super!
	auth := e.signIn("derek")
	_, body := auth.get("/r/" + tok51.Token)
	nm := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(body)
	cm := csrfRE.FindStringSubmatch(body)
	if len(nm) != 2 || len(cm) != 2 {
		t.Fatalf("missing nonce/csrf on /r/%s:\n%s", tok51.Token, body)
	}
	pcode, _, pbody := auth.post("/r/"+tok51.Token, url.Values{"csrf": {cm[1]}, "nonce": {nm[1]}})
	if pcode != http.StatusOK || !strings.Contains(pbody, "Re-review queued") {
		t.Fatalf("POST /r/%s: code=%d body=%s", tok51.Token, pcode, pbody)
	}
	tok51, _ = e.st.SuperReviewToken(tok51.Token)
	waitRunDone(t, e.st, tok51.NewRun)

	mu.Lock()
	escCalls := append([]string(nil), calls...)
	mu.Unlock()
	if !hasCall(escCalls, "frontier-super:final") || hasCall(escCalls, "local-fast:explore") {
		t.Fatalf("expected escalated override to run ONLY fin on frontier-super (skipping explore), got %v", escCalls)
	}
}

func TestModelOverrideCanvasFormSave(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: "http://127.0.0.1:1/v1", Key: "k"}, derek)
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
			{ID: "mo", Type: workflow.ModelOverride, Name: "Model Override"},
		},
	}
	rawG, _ := json.Marshal(g)
	ver, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek)
	if err != nil {
		t.Fatal(err)
	}

	b := e.signIn("derek")
	code, form := b.get("/w/o/r/workflows/pr/nodes/mo")
	if code != http.StatusOK || !strings.Contains(form, `name="scope"`) || !strings.Contains(form, "frontier-super") {
		t.Fatalf("GET model_override node form: code=%d body=%s", code, form)
	}

	pcode, _, pbody := b.post("/w/o/r/workflows/pr/nodes/mo", url.Values{
		"csrf":    {b.csrf()},
		"version": {strconv.Itoa(ver)},
		"name":    {"Escalate to Super"},
		"model":   {"super"},
		"scope":   {"downstream"},
	})
	if pcode != http.StatusOK {
		t.Fatalf("POST model_override node form: code=%d body=%s", pcode, pbody)
	}

	wf, err := e.st.Workflow(ws.ID, workflow.PR)
	if err != nil {
		t.Fatal(err)
	}
	var saved workflow.Graph
	if err := json.Unmarshal([]byte(wf.Graph), &saved); err != nil {
		t.Fatal(err)
	}
	mo, err := workflow.SettingsOf(saved.Nodes[0], workflow.DefaultModelOverride())
	if err != nil {
		t.Fatal(err)
	}
	if mo.ModelTier != "super" || mo.EffectiveScope() != "downstream" {
		t.Fatalf("unexpected saved ModelOverride settings: %+v", mo)
	}
}

func TestReviewCreditBadgeAndFootnote(t *testing.T) {
	if got := shieldsEscape("gemini-4-neon"); got != "gemini--4--neon" {
		t.Fatalf("shieldsEscape(gemini-4-neon) = %q", got)
	}
	if got := shieldsEscape("org/my_model v2"); got != "org%2Fmy__model_v2" {
		t.Fatalf("shieldsEscape(org/my_model v2) = %q", got)
	}

	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}

	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: 1, Model: "deepseek-4.1-flash-1017"},
			Super: workflow.ModelRef{Provider: 1, Model: "gemini-4-neon"},
		},
		Nodes: []workflow.Node{
			{ID: "ov", Type: workflow.ModelOverride, Name: "Use Super", Settings: mustJSON(workflow.ModelOverrideSettings{ModelTier: "super"})},
			{ID: "fin", Type: workflow.Agent, Name: "Final review", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Review", Goal: "Done", OutputTo: "final_review", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "fmt", Type: workflow.Agent, Name: "Post summary", Settings: mustJSON(workflow.AgentSettings{
				Persona: "custom", Instruction: "Format", Goal: "Done", OutputTo: "post_summary", NoTools: true, MaxTurns: 1, MaxMinutes: 1, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "post", Type: workflow.Post, Name: "Post Review", Settings: mustJSON(workflow.PostSettings{
				GitHub: true, Message: "## Autobot Review\n{post_summary}\n\n{run:review_credit}",
			})},
		},
		Links: []workflow.Link{
			{From: "ov", Out: "out", To: "fin", In: "in"},
			{From: "fin", Out: "out", To: "fmt", In: "in"},
			{From: "fmt", Out: "out", To: "post", In: "in"},
		},
	}
	rawGraph, _ := json.Marshal(g)

	// Case 1: Standard model review (override skipped) -> muted <sub>Reviewed by `deepseek-4.1-flash-1017`</sub>.
	runStd, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev", Item: 70, Graph: string(rawGraph),
	}, []string{"ov", "fin", "fmt", "post"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetWorkflowStep(runStd, store.WorkflowStep{NodeID: "ov", Status: "skipped"})
	_ = e.st.SetWorkflowStep(runStd, store.WorkflowStep{NodeID: "fin", Status: "done"})
	_ = e.st.SetWorkflowStep(runStd, store.WorkflowStep{NodeID: "fmt", Status: "done"})
	valsStd := map[string]string{"final_review.model": "deepseek-4.1-flash-1017", "post_summary.model": "deepseek-4.1-flash-1017"}
	e.ui.fillReviewCreditTag(&runState{ws: ws, run: &store.WorkflowRun{ID: runStd, Kind: workflow.PR}, g: g}, g.Nodes[3], "{run:review_credit}", valsStd)
	wantStd := "<sub>Reviewed by `deepseek-4.1-flash-1017`</sub>"
	if valsStd["run:review_credit"] != wantStd {
		t.Fatalf("standard review_credit = %q, want %q", valsStd["run:review_credit"], wantStd)
	}

	// Case 2: Frontier review (routed via ModelOverride: super -> gemini-4-neon, even though Post summary formatter ran on deepseek!)
	runFront, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev", Item: 71, Graph: string(rawGraph),
	}, []string{"ov", "fin", "fmt", "post"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetWorkflowStep(runFront, store.WorkflowStep{NodeID: "ov", Status: "done"})
	_ = e.st.SetWorkflowStep(runFront, store.WorkflowStep{NodeID: "fin", Status: "done"})
	_ = e.st.SetWorkflowStep(runFront, store.WorkflowStep{NodeID: "fmt", Status: "done"})
	valsFront := map[string]string{"final_review.model": "gemini-4-neon", "post_summary.model": "deepseek-4.1-flash-1017"}
	e.ui.fillReviewCreditTag(&runState{ws: ws, run: &store.WorkflowRun{ID: runFront, Kind: workflow.PR}, g: g}, g.Nodes[3], "{run:review_credit}", valsFront)
	wantFront := "![Frontier Review: gemini-4-neon](https://img.shields.io/badge/Frontier_Review-gemini--4--neon-16a34a?style=flat-square)"
	if valsFront["run:review_credit"] != wantFront {
		t.Fatalf("frontier review_credit = %q, want %q", valsFront["run:review_credit"], wantFront)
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
