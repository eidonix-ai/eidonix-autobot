package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestWorkflowLibrarySaveLoadDelete(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws, err := e.st.CreateWorkspace("o/r", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := e.st.CreateWorkspace("o/other", admin, "", "")

	g1 := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "ce1", Type: workflow.CaseEntry, Name: "Original Note", Settings: mustJSON(workflow.CaseEntrySettings{Entry: "v1"})},
		},
		Links: []workflow.Link{{From: "ev", Out: "out", To: "ce1", In: "in"}},
	}
	raw1, _ := json.Marshal(g1)
	v1, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw1), admin)
	if err != nil {
		t.Fatal(err)
	}

	b := e.signIn("admin")
	base := ws.Path() + "/workflows/pr"

	// Save v1 to library.
	code, loc, _ := b.post(base+"/library", url.Values{
		"csrf":        {b.csrf()},
		"name":        {"Baseline v1"},
		"description": {"Original single-note flow"},
	})
	if code != http.StatusSeeOther || loc != base {
		t.Fatalf("save library: code=%d loc=%q", code, loc)
	}

	// Page shows Library (1) and the saved snapshot.
	code, body := b.get(base)
	if code != http.StatusOK || !strings.Contains(body, "Library (1)") || !strings.Contains(body, "Baseline v1") {
		t.Fatalf("workflow page missing library entry: code=%d", code)
	}
	snaps, err := e.st.WorkflowSnapshots(ws.ID, workflow.PR)
	if err != nil || len(snaps) != 1 || snaps[0].SourceVersion != v1 {
		t.Fatalf("snaps = %+v err=%v", snaps, err)
	}
	snapID := snaps[0].ID

	// Mutate the live PR workflow to a different graph.
	g2 := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready"},
			{ID: "ce2", Type: workflow.CaseEntry, Name: "Experimental Note", Settings: mustJSON(workflow.CaseEntrySettings{Entry: "v2"})},
		},
		Links: []workflow.Link{{From: "ev", Out: "out", To: "ce2", In: "in"}},
	}
	raw2, _ := json.Marshal(g2)
	v2, err := e.st.SaveWorkflow(ws.ID, workflow.PR, v1, string(raw2), admin)
	if err != nil {
		t.Fatal(err)
	}

	// Cross-workspace load must 404.
	code, _, _ = b.post(fmt.Sprintf("%s/workflows/pr/library/%d/load", other.Path(), snapID), url.Values{"csrf": {b.csrf()}})
	if code != http.StatusNotFound {
		t.Fatalf("cross-workspace load = %d, want 404", code)
	}
	// Cross-kind load (PR snapshot onto Issue canvas) must refuse without overwriting Issue workflow.
	code, loc, _ = b.post(fmt.Sprintf("%s/workflows/issue/library/%d/load", ws.Path(), snapID), url.Values{"csrf": {b.csrf()}})
	if code != http.StatusSeeOther || !strings.Contains(loc, "error=") {
		t.Fatalf("cross-kind load should redirect with error: code=%d loc=%q", code, loc)
	}

	// Load Baseline v1 back onto PR canvas -> restores ce1 and bumps version past v2.
	code, loc, _ = b.post(fmt.Sprintf("%s/library/%d/load", base, snapID), url.Values{"csrf": {b.csrf()}})
	if code != http.StatusSeeOther || loc != base {
		t.Fatalf("load library: code=%d loc=%q", code, loc)
	}
	restored, err := e.st.Workflow(ws.ID, workflow.PR)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Version != v2+1 || !strings.Contains(restored.Graph, "Original Note") || strings.Contains(restored.Graph, "Experimental Note") {
		t.Fatalf("restored workflow unexpected: ver=%d graph=%s", restored.Version, restored.Graph)
	}

	// Delete snapshot.
	code, loc, _ = b.post(fmt.Sprintf("%s/library/%d/delete", base, snapID), url.Values{"csrf": {b.csrf()}})
	if code != http.StatusSeeOther || loc != base {
		t.Fatalf("delete library: code=%d loc=%q", code, loc)
	}
	snaps, _ = e.st.WorkflowSnapshots(ws.ID, workflow.PR)
	if len(snaps) != 0 {
		t.Fatalf("expected 0 snaps after delete, got %d", len(snaps))
	}
}
