package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// A run routes by a decision's choice, skips the branch not taken, rejoins at a merge, keeps output
// tags for the case, and writes the case entries it reaches; a dry run writes none of it.
func TestWorkflowRun(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")
	e.st.CreateWorkspace("o/r2", derek, "", "")
	llm, _ := llmServer(t) // its decisions answer "yes"
	p, _ := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llm.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(p.ID, []string{"m"})
	e.st.SetProviderRoutes(p.ID, true, false)
	e.st.LendProvider(p, []int64{ws.ID}, derek)
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	d := workflow.DefaultDecision(workflow.PR)
	d.Model, d.OutputTo = workflow.ModelRef{Provider: p.ID, Model: "m"}, "value_decision"
	entry := func(text string) json.RawMessage { return raw(workflow.CaseEntrySettings{Entry: text, Finalize: true}) }
	g := workflow.Graph{Nodes: []workflow.Node{
		{ID: "ev", Type: "pr_ready"},
		{ID: "de", Type: workflow.Decision, Name: "Deep review?", Settings: raw(d)},
		{ID: "ya", Type: workflow.CaseEntry, Name: "Yes branch", Settings: entry("Going deep on {pr_title}.")},
		{ID: "no", Type: workflow.CaseEntry, Name: "No branch", Settings: entry("Skipping {pr_title}.")},
		{ID: "jn", Type: workflow.CaseEntry, Name: "Join", Settings: entry("Decided {value_decision} after: {previous_output}")},
	}, Links: []workflow.Link{{From: "ev", Out: "out", To: "de", In: "in"}, {From: "de", Out: "yes", To: "ya", In: "in"}, {From: "de", Out: "no", To: "no", In: "in"}, {From: "ya", Out: "out", To: "jn", In: "in"}, {From: "no", Out: "out", To: "jn", In: "in"}}}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	b := e.signIn("derek")
	tok := b.csrf()
	run := func(dry bool) (string, map[string]store.WorkflowStep) {
		t.Helper()
		form := url.Values{"csrf": {tok}, "item": {"7"}}
		if dry {
			form.Set("dry_run", "on")
		}
		code, loc, body := b.post("/w/o/r/workflows/pr/nodes/ev/run", form)
		if code != http.StatusSeeOther {
			t.Fatalf("start: %d\n%s", code, body)
		}
		id := loc[strings.LastIndex(loc, "/")+1:]
		for i := 0; i < 100; i++ {
			r, _ := e.st.WorkflowRun(int64(atoi(id)))
			if r.Status != "running" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		steps, _ := e.st.WorkflowSteps(int64(atoi(id)))
		return loc, steps
	}

	loc, steps := run(true)
	if steps["de"].Port != "yes" || steps["ya"].Status != "done" || steps["no"].Status != "skipped" || steps["jn"].Status != "done" {
		t.Fatalf("routing: %+v", steps)
	}
	// A branch not taken is how routing works: the join is given only what ran.
	if got := steps["jn"].Output; got != "Decided yes after: Going deep on Retry uploads." {
		t.Fatalf("join output %q", got)
	}
	if _, err := e.st.CaseByNumber(ws.ID, 7); err == nil {
		t.Fatal("a dry run opened a case file")
	}
	// A run belongs to its workspace.
	if code, _ := b.get(strings.Replace(loc, "/w/o/r/", "/w/o/r2/", 1)); code != http.StatusNotFound {
		t.Fatalf("another workspace's run: %d", code)
	}
	if code, body := b.get(loc); code != 200 || !strings.Contains(body, "Yes branch") || !strings.Contains(body, "→ yes") {
		t.Fatalf("run page %d", code)
	}

	run(false)
	c, err := e.st.CaseByNumber(ws.ID, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.Contents, "Going deep on Retry uploads.") || strings.Contains(c.Contents, "Skipping") || !strings.Contains(c.Contents, "Decided yes") {
		t.Fatalf("case file:\n%s", c.Contents)
	}
	if v, _ := e.st.CaseValues(c.UUID); v["value_decision"] != "yes" {
		t.Fatalf("output tags %v", v)
	}
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

// The event check says why the poller would not have started a run.
func TestVerdict(t *testing.T) {
	ev := workflow.DefaultEvent("pr_ready")
	ev.Mode = "summoned"
	b, _ := json.Marshal(ev)
	n := workflow.Node{ID: "e", Type: "pr_ready", Settings: b}
	it := &item{kind: workflow.PR, number: 7, state: "open", author: "dependabot[bot]", pr: &github.PullRequest{Base: "main"},
		comments: []github.Comment{{Author: "alice", Body: "@autobot review please"}, {Author: "bob", Body: "Autobot: ignore this one"}}}
	author := func(who string) bool { return who == "bob" || who == it.author }
	ok, lines := verdict(n, it, false, "Autobot: ignore", author)
	all := strings.Join(lines, "\n")
	if ok || !strings.Contains(all, "✗ the opt-out tag “Autobot: ignore” is in a comment by bob") || !strings.Contains(all, "is a bot") {
		t.Fatalf("%v\n%s", ok, all)
	}
	it.comments, it.author = it.comments[:1], "alice"
	if ok, lines := verdict(n, it, false, "Autobot: ignore", author); !ok {
		t.Fatalf("should start:\n%s", strings.Join(lines, "\n"))
	}
}

// An Agent workflow step gets at least 4 hours so waiting for an earlier run on the same thread
// plus running and writing the report cannot time out the step; long blocks scale above 4 hours.
func TestAgentStepTimeout(t *testing.T) {
	for _, tc := range []struct {
		maxMinutes int
		want       time.Duration
	}{
		{0, 4 * time.Hour},
		{-5, 4 * time.Hour},
		{30, 4 * time.Hour},
		{60, 4 * time.Hour},
		{120, 285 * time.Minute},
		{240, 525 * time.Minute},
	} {
		if got := agentStepTimeout(tc.maxMinutes); got != tc.want {
			t.Errorf("agentStepTimeout(%d) = %v, want %v", tc.maxMinutes, got, tc.want)
		}
	}
}

func TestHasCompletedValuePropAndCaseTags(t *testing.T) {
	cases := []struct {
		name string
		tags map[string]string
		want string
	}{
		{"empty", nil, "no"},
		{"draft labels only", map[string]string{"classify_draft": "area:recipes"}, "no"},
		{"blank vp report", map[string]string{"value_proposition.report": "   ", "decide_value": "yes"}, "no"},
		{"vp without decide or review", map[string]string{"value_proposition.report": "Strong value"}, "no"},
		{"vp passed decide_value", map[string]string{"value_proposition.report": "Strong value", "decide_value": "yes\nyes: 99.6%"}, "yes"},
		{"vp rejected no", map[string]string{"value_proposition.report": "Low value", "decide_value": "no\nno: 97.3%"}, "no"},
		{"vp rejected superseded", map[string]string{"value_proposition.report": "Superseded", "decide_value": "superseded\nsuperseded: 99.1%"}, "no"},
		{"vp rejected then bypassed into final_review", map[string]string{"value_proposition.report": "Low value", "decide_value": "no", "final_review.report": "Reviewed anyway"}, "yes"},
		{"vp with re_review only", map[string]string{"value_proposition.report": "Strong value", "re_review.report": "Round 2"}, "yes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasCompletedValueProp(tc.tags); got != tc.want {
				t.Errorf("hasCompletedValueProp(%v) = %q, want %q", tc.tags, got, tc.want)
			}
		})
	}

	gotList := nonEmptyTagList(map[string]string{
		"z_tag": "ok",
		"empty": "  \n\t ",
		"a_tag": "yes",
	})
	if gotList != "a_tag,z_tag" {
		t.Errorf("nonEmptyTagList = %q, want %q", gotList, "a_tag,z_tag")
	}
}

// Reproduces the Draft/backfill -> PR Activity bug (e.g. hyperflare-recipes PR #89):
// when a PR already has a case file from a draft/label run without a Value Proposition,
// PR Activity MUST still run Value Proposition + Decide Value and route to Final review
// on its first real review, and only skip Value Proposition / route to Re-review once
// Value Proposition and Final review have actually completed.
func TestDraftThenActivityRunsValuePropAndFirstReview(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/decisions" {
			io.WriteString(w, `{"answers":[{"choice":"yes","probabilities":[{"value":"yes","probability":0.99},{"value":"no","probability":0.01}]}]}`)
			return
		}
		reply := `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"Strong charter fit.\"}"}}]}`
		w.Write([]byte(`{"choices":[{"message":` + reply + `}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`))
	}))
	defer llm.Close()
	p, _ := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llm.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(p.ID, []string{"m"})
	e.st.SetProviderRoutes(p.ID, true, false)
	e.st.LendProvider(p, []int64{ws.ID}, derek)

	// Simulate prior draft/label back-flush: case exists with only classify_draft saved.
	c, _, err := e.st.OpenCase(ws, 7, workflow.PR, "Retry uploads", "Draft labeled")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetCaseValue(c.UUID, "classify_draft", "area:recipes", "opt2clsdrf01"); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	dec := workflow.DefaultDecision(workflow.PR)
	dec.Model, dec.OutputTo = workflow.ModelRef{Provider: p.ID, Model: "m"}, "decide_value"

	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "act", Type: "pr_activity", Name: "PR Activity"},
			{ID: "skipvp", Type: workflow.Condition, Name: "Skip Value on Re-review?", Settings: raw(workflow.ConditionSettings{
				Match: "all",
				TagRules: []workflow.TagRule{
					{Tag: "value_proposition.report", Op: "is_set"},
					{Tag: "final_review.report", Op: "is_set"},
				},
			})},
			{ID: "vp", Type: workflow.Agent, Name: "Value Proposition", Settings: raw(workflow.AgentSettings{
				Persona: "custom", OutputTo: "value_proposition", Model: workflow.ModelRef{Provider: p.ID, Model: "m"},
				NoTools: true, Instruction: "Evaluate {pr:title}.", Goal: "Done", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "dec", Type: workflow.Decision, Name: "Decide Value", Settings: raw(dec)},
			{ID: "jnc", Type: workflow.Junction, Name: "Proceed"},
			{ID: "isre", Type: workflow.Condition, Name: "Is Re-review?", Settings: raw(workflow.ConditionSettings{
				Match: "all",
				TagRules: []workflow.TagRule{
					{Tag: "final_review.report", Op: "is_set"},
				},
			})},
			{ID: "fin", Type: workflow.Agent, Name: "Final review", Settings: raw(workflow.AgentSettings{
				Persona: "custom", OutputTo: "final_review", Model: workflow.ModelRef{Provider: p.ID, Model: "m"},
				NoTools: true, Instruction: "Round 1.", Goal: "Done", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
			{ID: "rerev", Type: workflow.Agent, Name: "Re-review", Settings: raw(workflow.AgentSettings{
				Persona: "custom", OutputTo: "re_review", Model: workflow.ModelRef{Provider: p.ID, Model: "m"},
				NoTools: true, Instruction: "Round 2+.", Goal: "Done", MaxTurns: 2, MaxMinutes: 2, Closing: workflow.ClosingNone, Rerun: "fresh",
			})},
		},
		Links: []workflow.Link{
			{From: "act", Out: "out", To: "skipvp", In: "in"},
			{From: "skipvp", Out: "no", To: "vp", In: "in"},
			{From: "vp", Out: "out", To: "dec", In: "in"},
			{From: "dec", Out: "yes", To: "jnc", In: "in"},
			{From: "skipvp", Out: "yes", To: "jnc", In: "in"},
			{From: "jnc", Out: "out", To: "isre", In: "in"},
			{From: "isre", Out: "no", To: "fin", In: "in"},
			{From: "isre", Out: "yes", To: "rerev", In: "in"},
		},
	}
	if err := g.Check(workflow.PR); err != nil {
		t.Fatalf("g.Check: %v", err)
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}

	b := e.signIn("derek")
	tok := b.csrf()
	runActivity := func() map[string]store.WorkflowStep {
		t.Helper()
		code, loc, body := b.post("/w/o/r/workflows/pr/nodes/act/run", url.Values{"csrf": {tok}, "item": {"7"}})
		if code != http.StatusSeeOther {
			t.Fatalf("start: %d\n%s", code, body)
		}
		id := int64(atoi(loc[strings.LastIndex(loc, "/")+1:]))
		for i := 0; i < 100; i++ {
			r, _ := e.st.WorkflowRun(id)
			if r.Status != "running" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		steps, _ := e.st.WorkflowSteps(id)
		return steps
	}

	// Run 1 (PR Activity after draft-only case): MUST run Value Proposition + Decide Value + Final review.
	s1 := runActivity()
	if s1["skipvp"].Port != "no" || s1["vp"].Status != "done" || s1["dec"].Port != "yes" {
		t.Fatalf("run 1 should have run Value Proposition + Decide Value, got skipvp=%+v vp=%+v dec=%+v", s1["skipvp"], s1["vp"], s1["dec"])
	}
	if s1["isre"].Port != "no" || s1["fin"].Status != "done" || s1["rerev"].Status != "skipped" {
		t.Fatalf("run 1 should have routed to Final review, got isre=%+v fin=%+v rerev=%+v", s1["isre"], s1["fin"], s1["rerev"])
	}

	// Run 2 (true re-review after VP + Final review): MUST skip Value Proposition and route to Re-review.
	s2 := runActivity()
	if s2["skipvp"].Port != "yes" || s2["vp"].Status != "skipped" || s2["dec"].Status != "skipped" {
		t.Fatalf("run 2 should have skipped Value Proposition, got skipvp=%+v vp=%+v dec=%+v", s2["skipvp"], s2["vp"], s2["dec"])
	}
	if s2["isre"].Port != "yes" || s2["fin"].Status != "skipped" || s2["rerev"].Status != "done" {
		t.Fatalf("run 2 should have routed to Re-review, got isre=%+v fin=%+v rerev=%+v", s2["isre"], s2["fin"], s2["rerev"])
	}
}

// A lightweight PR Draft labeling chain with NoCaseEntry=true MUST pass tags in memory between
// Classify and Apply Labels, and MUST NOT auto-open a case file in SQLite.
func TestNoCaseEntryDraftLabelingDoesNotOpenCase(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"answers":[{"id":"q0","probability":0.95,"value":true}]}`)
	}))
	defer llm.Close()
	p, _ := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llm.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(p.ID, []string{"m"})
	e.st.SetProviderRoutes(p.ID, true, false)
	e.st.LendProvider(p, []int64{ws.ID}, derek)

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "drf", Type: "pr_draft", Name: "PR Draft"},
			{ID: "cls", Type: workflow.Classify, Name: "Classify draft", Settings: raw(workflow.ClassifySettings{
				Model:       workflow.ModelRef{Provider: p.ID, Model: "m"},
				OutputTo:    "classify_draft",
				Context:     "{pr:title}",
				Questions:   "[Type]\nbug: Bug fix.",
				Threshold:   0.5,
				NoCaseEntry: true,
			})},
			{ID: "app", Type: workflow.ApplyLabels, Name: "Apply Draft Labels", Settings: raw(workflow.ApplyLabelsSettings{
				Add:         "{classify_draft.selected}",
				Trial:       true,
				NoCaseEntry: true,
			})},
		},
		Links: []workflow.Link{
			{From: "drf", Out: "out", To: "cls", In: "in"},
			{From: "cls", Out: "out", To: "app", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	b := e.signIn("derek")
	code, loc, body := b.post("/w/o/r/workflows/pr/nodes/drf/run", url.Values{"csrf": {b.csrf()}, "item": {"7"}})
	if code != http.StatusSeeOther {
		t.Fatalf("start: %d\n%s", code, body)
	}
	id := int64(atoi(loc[strings.LastIndex(loc, "/")+1:]))
	for i := 0; i < 100; i++ {
		r, _ := e.st.WorkflowRun(id)
		if r.Status != "running" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	steps, _ := e.st.WorkflowSteps(id)
	if steps["cls"].Status != "done" || steps["app"].Status != "done" {
		t.Fatalf("expected cls & app done, got cls=%+v app=%+v", steps["cls"], steps["app"])
	}
	if !strings.Contains(steps["app"].Output, "bug") {
		t.Fatalf("expected Apply Labels to receive in-memory {classify_draft.selected}='bug', got %q", steps["app"].Output)
	}
	if c, err := e.st.CaseByNumber(ws.ID, 7); err == nil {
		t.Fatalf("NoCaseEntry draft labeling unexpectedly opened case file %s!", c.UUID)
	}
}
