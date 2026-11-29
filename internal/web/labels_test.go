package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

type recordingLabelGH struct {
	fakeGitHub
	mu      sync.Mutex
	prLabs  []string
	added   []string
	removed []string
}

func (g *recordingLabelGH) PullRequest(ctx context.Context, token, name string, number int) (*github.PullRequest, error) {
	pr, err := g.fakeGitHub.PullRequest(ctx, token, name, number)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	pr.Labels = append([]string(nil), g.prLabs...)
	g.mu.Unlock()
	return pr, nil
}

func (g *recordingLabelGH) AddLabels(_ context.Context, _, _ string, _ int, labels []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.added = append(g.added, labels...)
	return nil
}

func (g *recordingLabelGH) RemoveLabel(_ context.Context, _, _ string, _ int, label string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.removed = append(g.removed, label)
	return nil
}

func TestClassifyAndApplyLabels(t *testing.T) {
	gh := &recordingLabelGH{prLabs: []string{"triage:investigate", "maintainer:keep"}}
	e := newEnvWith(t, gh)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "", "")
	if err := e.st.SetGitHub(ws.ID, "bot", "ghp_tok", derek); err != nil {
		t.Fatal(err)
	}

	// Fake /v1/decisions server returning both exclusive choice probabilities and yesno predicates.
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/decisions") {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input     string `json:"input"`
			Questions []struct {
				Type         string `json:"type"`
				Name         string `json:"name"`
				Instructions string `json:"instructions"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode decisions req: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(req.Input, "triage:investigate") {
			t.Errorf("expected {pr:labels} in context, got:\n%s", req.Input)
		}
		var answers []map[string]any
		for _, q := range req.Questions {
			switch q.Type {
			case "choice":
				answers = append(answers, map[string]any{
					"choice": "triage:review",
					"probabilities": []map[string]any{
						{"value": "triage:review", "probability": 0.88},
						{"value": "triage:investigate", "probability": 0.08},
						{"value": "none", "probability": 0.04},
					},
				})
			case "predicate":
				p := 0.20
				if strings.Contains(q.Instructions, `"area:engram"`) {
					p = 0.91
				}
				answers = append(answers, map[string]any{"probability": p})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer decSrv.Close()

	p, _ := e.st.CreateProvider(store.ProviderEdit{Name: "Dec", Kind: store.KindOpenAI, Endpoint: decSrv.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(p.ID, []string{"glm"})
	e.st.SetProviderRoutes(p.ID, true, false)
	e.st.LendProvider(p, []int64{ws.ID}, derek)

	b := e.signIn("derek")
	tok := b.csrf()

	// 1. Repo-labels JSON endpoint populates a ready-to-edit Classify spec.
	code, body := b.get("/w/o/r/workflows/pr/repo-labels")
	if code != http.StatusOK || !strings.Contains(body, "triage:review") || !strings.Contains(body, "[Triage | replace=triage:]") {
		t.Fatalf("repo-labels endpoint: %d %s", code, body)
	}

	raw := func(v any) json.RawMessage { out, _ := json.Marshal(v); return out }
	spec := `[Triage | replace=triage:]
? Which triage status applies?
triage:review: Needs implementation review.
triage:investigate: Needs diagnosis.
none: No triage status.

[Area]
area:engram: Engram disk I/O and row cache.
area:kernels: GPU kernels.`

	cls := workflow.ClassifySettings{
		Model:     workflow.ModelRef{Provider: p.ID, Model: "glm"},
		Context:   "Title: {pr:title}\nCurrent labels: {pr:labels}\nRepo labels:\n{repo:labels}",
		Questions: spec,
		Threshold: 0.60,
		OutputTo:  "classify_labels",
	}
	alTrial := workflow.ApplyLabelsSettings{
		Add:             "{classify_labels.selected}",
		Remove:          "{classify_labels.remove}",
		ReplacePrefixes: "triage:",
		Trial:           true,
		OutputTo:        "apply_labels",
	}
	makeGraph := func(trial bool) string {
		al := alTrial
		al.Trial = trial
		g := workflow.Graph{
			Nodes: []workflow.Node{
				{ID: "ev", Type: "pr_ready"},
				{ID: "cl", Type: workflow.Classify, Name: "Classify Labels", Settings: raw(cls)},
				{ID: "ap", Type: workflow.ApplyLabels, Name: "Apply Labels", Settings: raw(al)},
			},
			Links: []workflow.Link{
				{From: "ev", Out: "out", To: "cl", In: "in"},
				{From: "cl", Out: "out", To: "ap", In: "in"},
			},
		}
		return string(raw(g))
	}

	ver, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, makeGraph(true), derek)
	if err != nil {
		t.Fatal(err)
	}

	// Verify node forms render cleanly for both new blocks.
	if code, body := b.get("/w/o/r/workflows/pr/nodes/cl"); code != http.StatusOK || !strings.Contains(body, "Populate from repo labels") {
		t.Fatalf("classify modal: %d %s", code, body)
	}
	if code, body := b.get("/w/o/r/workflows/pr/nodes/ap"); code != http.StatusOK || !strings.Contains(body, "Replace existing labels with prefixes") {
		t.Fatalf("apply_labels modal: %d %s", code, body)
	}

	runAndWait := func() map[string]store.WorkflowStep {
		t.Helper()
		code, loc, body := b.post("/w/o/r/workflows/pr/nodes/ev/run", url.Values{"csrf": {tok}, "item": {"7"}})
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
		return steps
	}

	// 2. Trial mode: computes diff (+triage:review, +area:engram, -triage:investigate) without mutating GitHub.
	steps := runAndWait()
	if steps["cl"].Status != "done" || steps["ap"].Status != "done" {
		t.Fatalf("trial run failed: cl=%+v ap=%+v", steps["cl"], steps["ap"])
	}
	if !strings.Contains(steps["ap"].Output, "Trial:") || !strings.Contains(steps["ap"].Output, "+triage:review") || !strings.Contains(steps["ap"].Output, "+area:engram") || !strings.Contains(steps["ap"].Output, "-triage:investigate") {
		t.Fatalf("unexpected trial output: %q", steps["ap"].Output)
	}
	if len(gh.added) != 0 || len(gh.removed) != 0 {
		t.Fatalf("trial mode mutated GitHub: added=%v removed=%v", gh.added, gh.removed)
	}

	// 3. Live mode: applies adds and removes stale triage:investigate while preserving maintainer:keep.
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, ver, makeGraph(false), derek); err != nil {
		t.Fatal(err)
	}
	steps = runAndWait()
	if steps["ap"].Status != "done" || !strings.Contains(steps["ap"].Output, "Applied:") {
		t.Fatalf("live run failed: %+v", steps["ap"])
	}
	if !slices.Equal(gh.added, []string{"triage:review", "area:engram"}) {
		t.Fatalf("live added = %v, want [triage:review area:engram]", gh.added)
	}
	if !slices.Equal(gh.removed, []string{"triage:investigate"}) {
		t.Fatalf("live removed = %v, want [triage:investigate]", gh.removed)
	}
	// Verify both Classify probabilities and Apply Labels diff were recorded in the case file.
	c, err := e.st.CaseByNumber(ws.ID, 7)
	if err != nil {
		t.Fatalf("CaseByNumber: %v", err)
	}
	for _, want := range []string{"## Classify Labels", "88.0%", "91.0%", "## Apply Labels", "Applied: +triage:review, +area:engram, -triage:investigate"} {
		if !strings.Contains(c.Contents, want) {
			t.Errorf("case file missing %q:\n%s", want, c.Contents)
		}
	}
}
