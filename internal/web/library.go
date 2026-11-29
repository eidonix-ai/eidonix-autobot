package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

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
