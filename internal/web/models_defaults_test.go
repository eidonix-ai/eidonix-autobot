package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestWorkflowModelDefaultsInheritance(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")
	llm, _ := llmServer(t)
	p, _ := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llm.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(p.ID, []string{"fast", "super-model", "decider"})
	e.st.SetProviderRoutes(p.ID, true, false)
	e.st.LendProvider(p, []int64{ws.ID}, derek)

	b := e.signIn("derek")
	tok := b.csrf()

	// 1. Set workflow-level Default Agent, Super Agent, and Decision Model.
	code, _, body := b.post("/w/o/r/workflows/pr/models", url.Values{
		"csrf":           {tok},
		"default_agent":  {modelValue(workflow.ModelRef{Provider: p.ID, Model: "fast"})},
		"super_agent":    {modelValue(workflow.ModelRef{Provider: p.ID, Model: "super-model"})},
		"decision_model": {modelValue(workflow.ModelRef{Provider: p.ID, Model: "decider"})},
	})
	if code != http.StatusSeeOther {
		t.Fatalf("saveWorkflowModels: %d %s", code, body)
	}
	w, err := e.st.Workflow(ws.ID, workflow.PR)
	if err != nil {
		t.Fatal(err)
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(w.Graph), &g); err != nil {
		t.Fatal(err)
	}
	if g.Defaults.Agent.Model != "fast" || g.Defaults.Super.Model != "super-model" || g.Defaults.Decision.Model != "decider" {
		t.Fatalf("defaults not saved: %+v", g.Defaults)
	}

	// 2. Save layout with a regular Agent, a Super Agent (model_tier=super), a Decision, and a Case Entry.
	raw := func(v any) json.RawMessage { out, _ := json.Marshal(v); return out }
	dec := workflow.DefaultDecision(workflow.PR)
	dec.Model = workflow.ModelRef{} // inherits Decision Model
	dec.OutputTo = "gate"
	ce := workflow.CaseEntrySettings{Entry: "Head {pr:head_sha}: {gate}", Finalize: true}
	ag := workflow.DefaultAgent(workflow.PR)
	ag.Model = workflow.ModelRef{} // inherits Default Agent
	sup := workflow.DefaultAgent(workflow.PR)
	sup.Model = workflow.ModelRef{}
	sup.ModelTier = "super" // inherits Super Agent

	g2 := workflow.Graph{
		Defaults: g.Defaults,
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "de", Type: workflow.Decision, Name: "Gate", Settings: raw(dec)},
			{ID: "ce", Type: workflow.CaseEntry, Name: "Log", Settings: raw(ce)},
			{ID: "ag", Type: workflow.Agent, Name: "Worker", Settings: raw(ag)},
			{ID: "sa", Type: workflow.Agent, Name: "Super Agent", Settings: raw(sup)},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "de", In: "in"},
			{From: "de", Out: "yes", To: "ce", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, w.Version, string(raw(g2)), derek); err != nil {
		t.Fatal(err)
	}

	// 3. Canvas summaries and node modals reflect inherited models.
	code, page := b.get("/w/o/r/workflows/pr")
	if code != http.StatusOK || !strings.Contains(page, "Default · fast") || !strings.Contains(page, "Super · super-model") {
		t.Fatalf("workflow page missing inherited model summaries: %d", code)
	}
	code, modal := b.get("/w/o/r/workflows/pr/nodes/sa")
	if code != http.StatusOK || !strings.Contains(modal, `value="super" selected`) {
		t.Fatalf("super agent modal missing selected super option: %d\n%s", code, modal)
	}
	code, decModal := b.get("/w/o/r/workflows/pr/nodes/de")
	if code != http.StatusOK || !strings.Contains(decModal, `value="default" selected`) {
		t.Fatalf("decision modal missing selected default option: %d\n%s", code, decModal)
	}

	// 4. Running the workflow resolves the inherited Decision Model and renders {pr:head_sha}.
	code, loc, body := b.post("/w/o/r/workflows/pr/nodes/ev/run", url.Values{"csrf": {tok}, "item": {"7"}, "dry_run": {"on"}})
	if code != http.StatusSeeOther {
		t.Fatalf("start run: %d %s", code, body)
	}
	id := atoi(loc[strings.LastIndex(loc, "/")+1:])
	for i := 0; i < 100; i++ {
		r, _ := e.st.WorkflowRun(int64(id))
		if r.Status != "running" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	steps, _ := e.st.WorkflowSteps(int64(id))
	if steps["de"].Status != "done" || steps["de"].Port != "yes" {
		t.Fatalf("inherited decision step failed: %+v", steps["de"])
	}
	if steps["ce"].Status != "done" || !strings.Contains(steps["ce"].Output, "yes") {
		t.Fatalf("case entry output: %+v", steps["ce"])
	}
}
