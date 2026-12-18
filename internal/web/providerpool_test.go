package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/protocol"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestProviderPoolRoundRobinAndConcurrencyCap(t *testing.T) {
	pool := newProviderPool()
	now := time.Unix(1_700_000_000, 0)
	pool.now = func() time.Time { return now }
	pool.waitCap = 50 * time.Millisecond

	cands := []store.AvailableModel{
		{ProviderID: 1, ProviderName: "p1", Model: "ds41", Text: true, MaxConcurrent: 1},
		{ProviderID: 2, ProviderName: "p2", Model: "ds41", Text: true, MaxConcurrent: 2},
		{ProviderID: 3, ProviderName: "p3", Model: "ds41", Text: true, MaxConcurrent: 0},
	}

	// Sequential calls round-robin across p1 -> p2 -> p3 -> p1 -> p2 -> p3.
	var order []int64
	for i := 0; i < 6; i++ {
		got, rel, err := pool.acquire(context.Background(), cands, nil)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		order = append(order, got.ProviderID)
		rel(nil)
	}
	want := []int64{1, 2, 3, 1, 2, 3}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("round-robin order = %v, want %v", order, want)
		}
	}

	// Hold p1 at its cap (1) and verify next calls only use p2 and p3.
	g1, rel1, err := pool.acquire(context.Background(), cands, nil)
	if err != nil || g1.ProviderID != 1 {
		t.Fatalf("expected p1, got %+v err=%v", g1, err)
	}
	g2, rel2, err := pool.acquire(context.Background(), cands, nil)
	if err != nil || g2.ProviderID != 2 {
		t.Fatalf("expected p2, got %+v err=%v", g2, err)
	}
	g3, rel3, err := pool.acquire(context.Background(), cands, nil)
	if err != nil || g3.ProviderID != 3 {
		t.Fatalf("expected p3, got %+v err=%v", g3, err)
	}
	// p1 is capped at 1; p2 (cap 2, inFlight 1) and p3 (unlimited, inFlight 1) are available.
	g4, rel4, err := pool.acquire(context.Background(), cands, nil)
	if err != nil || g4.ProviderID == 1 {
		t.Fatalf("p1 exceeded MaxConcurrent=1: got %+v err=%v", g4, err)
	}
	rel4(nil)
	rel3(nil)
	rel2(nil)
	rel1(nil)

	// When the only candidate is at MaxConcurrent=1, a second caller waits and wakes as soon as
	// the first releases.
	only := []store.AvailableModel{{ProviderID: 1, ProviderName: "p1", Model: "ds41", Text: true, MaxConcurrent: 1}}
	pool.waitCap = 2 * time.Second
	_, holdRel, err := pool.acquire(context.Background(), only, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, r, err := pool.acquire(context.Background(), only, nil)
		if r != nil {
			r(nil)
		}
		done <- err
	}()
	time.Sleep(25 * time.Millisecond)
	holdRel(nil)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waiter failed after release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not wake after slot release")
	}
}

func TestProviderPoolCooldownAndFailover(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")

	var badHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":"overloaded"}`))
	}))
	t.Cleanup(badSrv.Close)

	var goodHits atomic.Int32
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Questions []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		type prob struct {
			Value       string  `json:"value"`
			Probability float64 `json:"probability"`
		}
		type ans struct {
			Name          string  `json:"name"`
			Choice        string  `json:"choice,omitempty"`
			Probabilities []prob  `json:"probabilities,omitempty"`
			Probability   float64 `json:"probability,omitempty"`
		}
		var out []ans
		for _, q := range body.Questions {
			if q.Type == "predicate" || q.Type == "yesno" {
				out = append(out, ans{Name: q.Name, Probability: 0.9})
			} else {
				out = append(out, ans{Name: q.Name, Choice: "yes", Probabilities: []prob{{Value: "yes", Probability: 0.92}, {Value: "no", Probability: 0.08}}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": out})
	}))
	t.Cleanup(goodSrv.Close)

	// Name "A-Bad" sorts before "B-Good", so pooled selection hits A-Bad first.
	pBad, _ := e.st.CreateProvider(store.ProviderEdit{Name: "A-Bad", Kind: store.KindOpenAI, Endpoint: badSrv.URL + "/v1", Key: "k1"}, derek)
	e.st.SetProviderModels(pBad.ID, []string{"dec-model"})
	e.st.SetProviderRoutes(pBad.ID, true, false)
	e.st.LendProvider(pBad, []int64{ws.ID}, derek)

	pGood, _ := e.st.CreateProvider(store.ProviderEdit{Name: "B-Good", Kind: store.KindOpenAI, Endpoint: goodSrv.URL + "/v1", Key: "k2"}, derek)
	e.st.SetProviderModels(pGood.ID, []string{"dec-model"})
	e.st.SetProviderRoutes(pGood.ID, true, false)
	e.st.LendProvider(pGood, []int64{ws.ID}, derek)

	d := workflow.DefaultDecision(workflow.PR)
	d.Model = workflow.ModelRef{Provider: 0, Model: "dec-model"} // pooled!

	// First call tries A-Bad (503 -> cooldown), fails over to B-Good and succeeds.
	ans, err := e.ui.decide(context.Background(), ws, d, map[string]string{"pr": "https://github.com/o/r/pull/1"})
	if err != nil || ans.Choice != "yes" {
		t.Fatalf("pooled decide failover: ans=%+v err=%v", ans, err)
	}
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("hits after first decide: bad=%d good=%d", badHits.Load(), goodHits.Load())
	}
	snap := e.ui.pool.snapshot(pBad.ID)
	if snap.CoolUntil.IsZero() {
		t.Fatalf("expected pBad to be cooling down after 503, got %+v", snap)
	}

	// Second call skips cooling A-Bad entirely and goes straight to B-Good.
	ans2, err := e.ui.decide(context.Background(), ws, d, map[string]string{"pr": "https://github.com/o/r/pull/2"})
	if err != nil || ans2.Choice != "yes" {
		t.Fatalf("second pooled decide: ans=%+v err=%v", ans2, err)
	}
	if badHits.Load() != 1 || goodHits.Load() != 2 {
		t.Fatalf("hits after second decide: bad=%d good=%d (expected bad untouched)", badHits.Load(), goodHits.Load())
	}

	// Pooled classify also routes cleanly to B-Good while A-Bad cools down.
	c := workflow.DefaultClassify(workflow.PR)
	c.Model = workflow.ModelRef{Provider: 0, Model: "dec-model"}
	c.Questions = "- bug: a bug"
	res, err := e.ui.classify(context.Background(), ws, c, map[string]string{"pr": "https://github.com/o/r/pull/2"})
	if err != nil || len(res.Selected) != 1 || res.Selected[0] != "bug" {
		t.Fatalf("pooled classify: res=%+v err=%v", res, err)
	}
	if badHits.Load() != 1 {
		t.Fatalf("cooling provider was hit during classify: bad=%d", badHits.Load())
	}
}

type recordingGH struct {
	fakeGitHub
	comments []string
}

func (g *recordingGH) Comment(_ context.Context, _, _ string, _ int, body string) (int64, string, error) {
	g.comments = append(g.comments, body)
	return int64(len(g.comments)), "https://github.com/o/r/pull/7#issuecomment-1", nil
}

func TestPooledAgentAttributionAndModelOutputTag(t *testing.T) {
	gh := &recordingGH{}
	e := newEnvWith(t, gh)
	derek := e.user("derek", true)
	alice := e.user("alice", false)
	bob := e.user("bob", false)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "bot", "tok-good")
	if err := e.st.SetMembers(ws.ID, []int64{alice.ID, bob.ID}, derek); err != nil {
		t.Fatal(err)
	}

	// Two donated OpenAI-compatible servers for the same model.
	makeAgentLLM := func(tag string) (*httptest.Server, *atomic.Int32) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "finish",
								"arguments": `{"status":"met","report":"Looks clean (` + tag + `)."}`,
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		t.Cleanup(srv.Close)
		return srv, &hits
	}

	srvA, hitsA := makeAgentLLM("runA")
	srvB, hitsB := makeAgentLLM("runB")

	pA, err := e.st.CreateProvider(store.ProviderEdit{Name: "alice-spark", Kind: store.KindOpenAI, Endpoint: srvA.URL + "/v1", Key: "ka"}, alice)
	if err != nil {
		t.Fatal(err)
	}
	e.st.SetProviderModels(pA.ID, []string{"deepseek-4.1-flash-1017"})
	e.st.LendProvider(pA, []int64{ws.ID}, alice)

	pB, err := e.st.CreateProvider(store.ProviderEdit{Name: "bob-spark", Kind: store.KindOpenAI, Endpoint: srvB.URL + "/v1", Key: "kb"}, bob)
	if err != nil {
		t.Fatal(err)
	}
	e.st.SetProviderModels(pB.ID, []string{"deepseek-4.1-flash-1017"})
	e.st.LendProvider(pB, []int64{ws.ID}, bob)

	// Verify modelOptions exposes the pooled option ("0:deepseek-4.1-flash-1017") at the top.
	opts, err := e.ui.modelOptions(ws, false, workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1017"})
	if err != nil || len(opts) != 3 {
		t.Fatalf("modelOptions = %+v err=%v", opts, err)
	}
	if opts[0].Value != "0:deepseek-4.1-flash-1017" || !opts[0].Selected || !strings.Contains(opts[0].Label, "2 pooled") {
		t.Fatalf("expected pooled option first, got %+v", opts[0])
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	ag := workflow.DefaultAgent(workflow.PR)
	ag.Persona = "custom"
	ag.NoTools = true
	ag.NoCitationMarks = true
	ag.Model = workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1017"} // pooled!
	ag.Instruction = "Review {pr:title}"
	ag.Goal = "Write a concise review"
	ag.OutputTo = "final_review"

	post := workflow.PostSettings{
		Message: "{final_review.report}\n\n_Final review by `{final_review.model}`._",
		GitHub:  true,
	}

	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "rev", Type: workflow.Agent, Name: "Final Review", Settings: raw(ag)},
			{ID: "pst", Type: workflow.Post, Name: "Post Review", Settings: raw(post)},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "rev", In: "in"},
			{From: "rev", Out: "out", To: "pst", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}

	b := e.signIn("derek")
	tok := b.csrf()

	runPR := func(item string) (int64, map[string]store.WorkflowStep) {
		t.Helper()
		code, loc, body := b.post("/w/o/r/workflows/pr/nodes/ev/run", url.Values{"csrf": {tok}, "item": {item}})
		if code != http.StatusSeeOther {
			t.Fatalf("start PR %s: %d\n%s", item, code, body)
		}
		id := int64(atoi(loc[strings.LastIndex(loc, "/")+1:]))
		waitFor(t, "workflow run "+item+" done", func() bool {
			r, err := e.st.WorkflowRun(id)
			return err == nil && r.Status != "running" && r.Status != "queued"
		})
		steps, _ := e.st.WorkflowSteps(id)
		return id, steps
	}

	run1ID, steps1 := runPR("7")
	run2ID, steps2 := runPR("7")

	if steps1["rev"].Status != "done" || steps2["rev"].Status != "done" {
		t.Fatalf("steps not done: s1=%+v s2=%+v", steps1["rev"], steps2["rev"])
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("expected round-robin across alice-spark and bob-spark: hitsA=%d hitsB=%d", hitsA.Load(), hitsB.Load())
	}

	ar1, err := e.st.AgentRun(steps1["rev"].AgentRun)
	if err != nil {
		t.Fatal(err)
	}
	ar2, err := e.st.AgentRun(steps2["rev"].AgentRun)
	if err != nil {
		t.Fatal(err)
	}
	if ar1.ProviderID == ar2.ProviderID {
		t.Fatalf("expected different providers across runs: r1=%+v r2=%+v", ar1, ar2)
	}
	if ar1.ProviderName != "alice-spark" || ar1.ProviderOwner != "alice" {
		t.Fatalf("run1 provider attribution = (%d, %q, %q)", ar1.ProviderID, ar1.ProviderName, ar1.ProviderOwner)
	}
	if ar2.ProviderName != "bob-spark" || ar2.ProviderOwner != "bob" {
		t.Fatalf("run2 provider attribution = (%d, %q, %q)", ar2.ProviderID, ar2.ProviderName, ar2.ProviderOwner)
	}

	// Internal agent run & workflow run pages display provider attribution for debugging.
	if code, body := b.get("/w/o/r/agent-runs/" + itoa(ar1.ID)); code != 200 || !strings.Contains(body, "alice-spark") || !strings.Contains(body, "alice") {
		t.Fatalf("agent run page missing provider attribution (%d): %s", code, body)
	}
	if code, body := b.get("/w/o/r/workflow-runs/" + itoa(run1ID)); code != 200 || !strings.Contains(body, "alice-spark") {
		t.Fatalf("workflow run page missing provider attribution (%d): %s", code, body)
	}
	if code, body := b.get("/w/o/r/workflow-runs/" + itoa(run2ID)); code != 200 || !strings.Contains(body, "bob-spark") {
		t.Fatalf("workflow run 2 page missing provider attribution (%d): %s", code, body)
	}

	// GitHub comment transparently shows the model that ran, and NEVER leaks internal provider info.
	if len(gh.comments) < 2 {
		t.Fatalf("expected 2 GitHub comments, got %v", gh.comments)
	}
	for i, c := range gh.comments {
		if !strings.Contains(c, "_Final review by `deepseek-4.1-flash-1017`._") {
			t.Errorf("comment %d missing model attribution: %q", i, c)
		}
		for _, secret := range []string{"alice-spark", "bob-spark", "alice", "bob"} {
			if strings.Contains(c, secret) {
				t.Errorf("comment %d leaked internal provider info %q: %q", i, secret, c)
			}
		}
	}
}

func TestProviderMaxConcurrentUI(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	p, err := e.st.CreateProvider(store.ProviderEdit{Name: "Donor1", Kind: store.KindOpenAI, Endpoint: "https://api.example.com/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	b := e.signIn("derek")
	tok := b.csrf()

	code, _, body := b.post("/providers/"+itoa(p.ID), url.Values{
		"csrf":           {tok},
		"name":           {"Donor1"},
		"kind":           {store.KindOpenAI},
		"endpoint":       {"https://api.example.com/v1"},
		"max_concurrent": {"4"},
	})
	if code != http.StatusSeeOther {
		t.Fatalf("update provider max_concurrent: %d\n%s", code, body)
	}
	got, err := e.st.Provider(p.ID)
	if err != nil || got.MaxConcurrent != 4 {
		t.Fatalf("saved MaxConcurrent = %+v err=%v", got, err)
	}
	if code, body := b.get("/providers"); code != 200 || !strings.Contains(body, "<td>4</td>") {
		t.Fatalf("providers list missing max_concurrent (%d): %s", code, body)
	}

	// Invalid max_concurrent returns 400.
	code, _, _ = b.post("/providers/"+itoa(p.ID), url.Values{
		"csrf":           {tok},
		"name":           {"Donor1"},
		"kind":           {store.KindOpenAI},
		"endpoint":       {"https://api.example.com/v1"},
		"max_concurrent": {"150"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for max_concurrent=150, got %d", code)
	}
}

func TestOpenSandboxLRUDispatch(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "bot", "tok-good")

	m1, _, err := e.st.AddMachine(ws.ID, "cn5", derek)
	if err != nil {
		t.Fatal(err)
	}
	m2, _, err := e.st.AddMachine(ws.ID, "cn7", derek)
	if err != nil {
		t.Fatal(err)
	}
	online := protocol.Status{Arch: "amd64", JobCPUs: 8, JobMemoryGiB: 32, JobScratchGiB: 50}
	e.ui.live.set(m1.ID, online)
	e.ui.live.set(m2.ID, online)

	ag := workflow.DefaultAgent(workflow.PR)
	ag.Machines = []int64{m1.ID, m2.ID}
	ag.MaxMinutes = 5

	var picked []string
	for i := 0; i < 4; i++ {
		sess, note, err := e.ui.openSandbox(context.Background(), ws, ag, "tok-good", "0123456789abcdef0123456789abcdef01234567", derek, false)
		if err != nil {
			t.Fatalf("openSandbox %d: %v", i, err)
		}
		if strings.Contains(note, "machine cn5") {
			picked = append(picked, "cn5")
		} else if strings.Contains(note, "machine cn7") {
			picked = append(picked, "cn7")
		} else {
			t.Fatalf("unexpected sandbox note: %s", note)
		}
		sess.Close()
		// Finish the queued test_run in DB so the machine becomes idle again.
		_ = e.st.FinishRun(sess.RunID(), "passed", "done")
	}
	want := []string{"cn5", "cn7", "cn5", "cn7"}
	for i := range want {
		if picked[i] != want[i] {
			t.Fatalf("LRU machine dispatch = %v, want %v", picked, want)
		}
	}
}

// Verify errNoEligibleProvider is returned cleanly when all candidates are excluded.
func TestProviderPoolAllExcluded(t *testing.T) {
	pool := newProviderPool()
	cands := []store.AvailableModel{{ProviderID: 1, Model: "m"}}
	if _, _, err := pool.acquire(context.Background(), cands, map[int64]bool{1: true}); !errors.Is(err, errNoEligibleProvider) {
		t.Fatalf("got %v, want errNoEligibleProvider", err)
	}
}

// A crawling donor (< 12 tok/s over >= 30s) or one causing wall-clock timeouts must have its health
// score degraded and enter cooldown so pooled work routes exclusively to healthy peers until the
// donor recovers via half-open decay.
func TestProviderHealthSlowDegradationAndRecovery(t *testing.T) {
	pool := newProviderPool()
	now := time.Unix(1_700_000_000, 0)
	pool.now = func() time.Time { return now }

	cands := []store.AvailableModel{
		{ProviderID: 1, ProviderName: "FastA", Model: "deepseek-4.1-flash-1214"},
		{ProviderID: 2, ProviderName: "SlowB", Model: "deepseek-4.1-flash-1214"},
	}

	// FastA serves at 80 tok/s (400 tokens in 5s); SlowB crawls at 5 tok/s (200 tokens in 40s).
	if slow := pool.recordTurn(1, "deepseek-4.1-flash-1214", 400, 5*time.Second, nil); slow {
		t.Fatal("FastA should not be flagged slow")
	}
	if slow := pool.recordTurn(2, "deepseek-4.1-flash-1214", 200, 40*time.Second, nil); !slow {
		t.Fatal("SlowB crawling at 5 tok/s over 40s should be flagged slow")
	}

	snapFast := pool.snapshot(1)
	snapSlow := pool.snapshot(2)
	if snapFast.HealthScore < 95 || snapFast.Degraded {
		t.Fatalf("FastA should be healthy, got %+v", snapFast)
	}
	if !snapSlow.Degraded || snapSlow.HealthScore >= healthDegradedThresh || snapSlow.CoolUntil.IsZero() {
		t.Fatalf("SlowB should be degraded and cooling down, got %+v", snapSlow)
	}

	// Subsequent acquisitions must bypass SlowB completely and route to FastA.
	for i := 0; i < 4; i++ {
		chosen, release, err := pool.acquire(context.Background(), cands, nil)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if chosen.ProviderID != 1 {
			t.Fatalf("acquire %d picked degraded provider %d, want FastA (1)", i, chosen.ProviderID)
		}
		release(nil)
	}

	// Even after the 2m slow cooldown AND 20m idle time elapse, SlowB MUST remain quarantined in
	// Tier 2 (no blind time-decay back into production traffic) until it passes an inference canary.
	now = now.Add(20 * time.Minute)
	chosen, release, err := pool.acquire(context.Background(), cands, nil)
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	if chosen.ProviderID != 1 {
		t.Fatalf("before passing canary, picked SlowB (%d), want FastA (1)", chosen.ProviderID)
	}
	targets := pool.canaryTargets(2)
	if len(targets) != 1 || targets[0] != "deepseek-4.1-flash-1214" {
		t.Fatalf("expected SlowB model in canaryTargets, got %v", targets)
	}

	// A slow/failed canary keeps SlowB quarantined and extends cooldown.
	pool.recordCanary(2, "deepseek-4.1-flash-1214", false, 12*time.Second, "timeout")
	if got := pool.canaryTargets(2); len(got) != 0 {
		t.Fatalf("expected SlowB cooling after failed canary, got targets %v", got)
	}
	now = now.Add(6 * time.Minute)

	// Passing a fast inference canary (< 10s) restores SlowB cleanly to healthy Tier 1.
	pool.recordCanary(2, "deepseek-4.1-flash-1214", true, 400*time.Millisecond, "")
	snapSlowAfter := pool.snapshot(2)
	if snapSlowAfter.Degraded || snapSlowAfter.HealthScore < healthDegradedThresh {
		t.Fatalf("SlowB should recover after passing fast canary, got %+v", snapSlowAfter)
	}
	// FastA was just used, so round-robin now gives recovered SlowB a chance.
	chosen, release, err = pool.acquire(context.Background(), cands, nil)
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	if chosen.ProviderID != 2 {
		t.Fatalf("after passing canary, expected recovered SlowB (2), got %d", chosen.ProviderID)
	}

	// Recording a wall-clock timeout run outcome immediately penalizes and cools down the provider.
	pool.recordRunOutcome(2, "deepseek-4.1-flash-1214", false, "stopped at the time limit without finishing")
	snapTimeout := pool.snapshot(2)
	if !snapTimeout.Degraded || snapTimeout.CoolUntil.IsZero() {
		t.Fatalf("SlowB should be degraded and cooling down after time-limit failure, got %+v", snapTimeout)
	}
}

// Verify that a hung turn on a pooled provider aborts after pooledTurnTimeout while the parent
// step context stays alive, cools down the hung provider, and fails over that exact turn to a peer.
func TestPooledAgentTurnTimeoutFailsOver(t *testing.T) {
	orig := pooledTurnTimeout
	pooledTurnTimeout = 80 * time.Millisecond
	t.Cleanup(func() { pooledTurnTimeout = orig })

	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")

	var hungHits, fastHits atomic.Int32
	hungSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hungHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer hungSrv.Close()
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fastHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"fast ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer fastSrv.Close()

	pHung, _ := e.st.CreateProvider(store.ProviderEdit{Name: "A-Hung", Kind: store.KindOpenAI, Endpoint: hungSrv.URL, Key: "k"}, derek)
	pFast, _ := e.st.CreateProvider(store.ProviderEdit{Name: "B-Fast", Kind: store.KindOpenAI, Endpoint: fastSrv.URL, Key: "k"}, derek)
	_ = e.st.SetProviderModels(pHung.ID, []string{"deepseek-4.1-flash-1214"})
	_ = e.st.SetProviderModels(pFast.ID, []string{"deepseek-4.1-flash-1214"})
	_ = e.st.LendProvider(pHung, []int64{ws.ID}, derek)
	_ = e.st.LendProvider(pFast, []int64{ws.ID}, derek)

	m := e.ui.newPooledAgentModel(ws, workflow.ModelRef{Model: "deepseek-4.1-flash-1214"}, pHung, "k", "deepseek-4.1-flash-1214", "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, _, err := m.Complete(ctx, []agent.Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil {
		t.Fatalf("expected failover to fast peer after turn timeout, got err: %v", err)
	}
	if reply.Content != "fast ok" {
		t.Fatalf("reply = %q, want %q", reply.Content, "fast ok")
	}
	if hungHits.Load() != 1 || fastHits.Load() != 1 {
		t.Fatalf("hits hung=%d fast=%d, want 1, 1", hungHits.Load(), fastHits.Load())
	}
	if snap := e.ui.pool.snapshot(pHung.ID); snap.CoolUntil.IsZero() {
		t.Fatalf("expected hung provider to be cooling down after turn timeout, got %+v", snap)
	}
}
