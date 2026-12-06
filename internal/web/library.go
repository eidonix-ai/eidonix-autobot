package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// saveLibrarySnapshot saves the current workflow canvas for kind into the workspace's Workflow Library.
func (s *Server) saveLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	stored, err := s.st.Workflow(ws.ID, kind)
	if err != nil {
		s.fail(w, err)
		return
	}
	name := r.FormValue("name")
	desc := r.FormValue("description")
	if _, err := s.st.SaveWorkflowSnapshot(ws.ID, workflow.BaseKind(kind), name, desc, stored.Graph, stored.Version, me(r)); err != nil {
		if msg, ok := inputError(err); ok {
			http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape(msg), http.StatusSeeOther)
			return
		}
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, ws.Path()+"/workflows/"+kind, http.StatusSeeOther)
}

// loadLibrarySnapshot restores a saved snapshot onto the current workflow canvas as the next version.
func (s *Server) loadLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	sn, err := s.st.WorkflowSnapshotByID(ws.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if sn.Kind != workflow.BaseKind(kind) {
		http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape("That saved snapshot is for a different workflow type."), http.StatusSeeOther)
		return
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(sn.Graph), &g); err != nil {
		http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape("Saved snapshot graph is unreadable: "+err.Error()), http.StatusSeeOther)
		return
	}
	if err := g.Check(kind); err != nil {
		http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape("Saved snapshot graph is invalid: "+err.Error()), http.StatusSeeOther)
		return
	}
	stored, err := s.st.Workflow(ws.ID, kind)
	if err != nil {
		s.fail(w, err)
		return
	}
	if _, err := s.st.SaveWorkflow(ws.ID, kind, stored.Version, sn.Graph, me(r)); err != nil {
		if errors.Is(err, store.ErrStaleWorkflow) {
			http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape("The workflow changed while loading; try again."), http.StatusSeeOther)
			return
		}
		s.fail(w, err)
		return
	}
	s.backlog.clearWorkspace(ws.ID, kind)
	http.Redirect(w, r, ws.Path()+"/workflows/"+kind, http.StatusSeeOther)
}

// deleteLibrarySnapshot removes a saved snapshot from the workspace's Workflow Library.
func (s *Server) deleteLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := s.st.DeleteWorkflowSnapshot(ws.ID, id, me(r)); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, ws.Path()+"/workflows/"+kind, http.StatusSeeOther)
}

// viewLibrarySnapshot shows a human-readable semantic diff of a saved draft snapshot against the
// current workflow canvas, recent dry runs against the draft, and a 1-click Promote button.
func (s *Server) viewLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	stored, cur, err := s.loadWorkflow(ws, kind)
	if err != nil {
		s.fail(w, err)
		return
	}
	sn, err := s.st.WorkflowSnapshotByID(ws.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if sn.Kind != workflow.BaseKind(kind) {
		http.Redirect(w, r, ws.Path()+"/workflows/"+kind+"?error="+urlQueryEscape("That saved snapshot is for a different workflow type."), http.StatusSeeOther)
		return
	}
	var snapGraph workflow.Graph
	var problems []string
	if err := json.Unmarshal([]byte(sn.Graph), &snapGraph); err != nil {
		problems = append(problems, "Unreadable snapshot graph: "+err.Error())
	} else {
		if err := snapGraph.Check(kind); err != nil {
			problems = append(problems, err.Error())
		}
		if err := s.checkGraphModels(ws, snapGraph, kind); err != nil {
			problems = append(problems, err.Error())
		}
	}
	diff := workflow.DiffGraphs(cur, snapGraph, kind)
	dryRuns := s.snapshotDryRuns(ws.ID, sn.ID, 20)
	canDryRun := kind == workflow.PR || kind == workflow.Issue || kind == workflow.Testing
	data := map[string]any{
		"Title":     sn.Name + " · Review draft · " + ws.Name,
		"WS":        ws,
		"Kind":      kind,
		"Base":      ws.Path() + "/workflows/" + kind,
		"Current":   stored,
		"Snapshot":  sn,
		"Diff":      diff,
		"Problems":  problems,
		"DryRuns":   dryRuns,
		"CanDryRun": canDryRun,
		"Error":     r.URL.Query().Get("error"),
		"Notice":    r.URL.Query().Get("notice"),
	}
	s.render(w, r, http.StatusOK, "snapshot_review.html", data)
}

// promoteLibrarySnapshot archives the current canvas to the library and promotes snapshot id onto
// the canvas as the next version.
func (s *Server) promoteLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if _, _, err := s.promoteLibrarySnapshotCore(ws, kind, id, me(r)); err != nil {
		http.Redirect(w, r, fmt.Sprintf("%s/workflows/%s/library/%d?error=%s", ws.Path(), kind, id, urlQueryEscape(err.Error())), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, ws.Path()+"/workflows/"+kind, http.StatusSeeOther)
}

// dryRunLibrarySnapshot starts an isolated dry run against a saved draft snapshot on a PR or issue.
func (s *Server) dryRunLibrarySnapshot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	kind, ok := s.workflowKindFor(w, r, ws)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	item, err := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("item")))
	if err != nil || item <= 0 {
		http.Redirect(w, r, fmt.Sprintf("%s/workflows/%s/library/%d?error=%s", ws.Path(), kind, id, urlQueryEscape("Enter a pull request or issue number.")), http.StatusSeeOther)
		return
	}
	_, sn, g, err := s.mcpLoadGraph(ws, kind, id)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("%s/workflows/%s/library/%d?error=%s", ws.Path(), kind, id, urlQueryEscape(err.Error())), http.StatusSeeOther)
		return
	}
	evID := ""
	wantType := "pr_ready"
	if kind == workflow.Issue {
		wantType = "issue_new"
	} else if kind == workflow.Testing {
		wantType = workflow.TestRequested
	}
	for _, n := range g.Nodes {
		if n.Type == wantType {
			evID = n.ID
			break
		}
	}
	if evID == "" {
		for _, n := range g.Nodes {
			if t, _ := workflow.TypeOf(n.Type); t.Event && n.Type != workflow.PRSuperReview {
				evID = n.ID
				break
			}
		}
	}
	if evID == "" {
		http.Redirect(w, r, fmt.Sprintf("%s/workflows/%s/library/%d?error=%s", ws.Path(), kind, id, urlQueryEscape("No event block found in this draft.")), http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	runID, err := s.startWorkflowGraph(ctx, ws, kind, g, evID, "out", item, true, me(r), sn.ID, sn.Name)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("%s/workflows/%s/library/%d?error=%s", ws.Path(), kind, id, urlQueryEscape(err.Error())), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), runID), http.StatusSeeOther)
}
