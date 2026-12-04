package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// WorkflowSnapshot is a saved copy of a workflow canvas in a workspace's library.
type WorkflowSnapshot struct {
	ID            int64
	WorkspaceID   int64
	Kind          string // base kind: "pr", "issue", "discord", or "lfa"
	Name          string
	Description   string
	Graph         string
	SourceVersion int
	CreatedBy     string
	CreatedAt     time.Time
}

// SaveWorkflowSnapshot archives graph under name in workspaceID's library for base kind.
func (s *Store) SaveWorkflowSnapshot(workspaceID int64, kind, name, description, graph string, sourceVersion int, actor *User) (*WorkflowSnapshot, error) {
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if name == "" {
		return nil, invalid("Give the saved workflow a name.")
	}
	if len(name) > 80 {
		return nil, invalid("Workflow name must be at most 80 characters.")
	}
	if len(description) > 400 {
		return nil, invalid("Description must be at most 400 characters.")
	}
	var by sql.NullInt64
	if actor != nil {
		by = sql.NullInt64{Int64: actor.ID, Valid: true}
	}
	ts := now()
	res, err := s.db.Exec(`INSERT INTO workflow_library (workspace_id, kind, name, description, graph, source_ver, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, workspaceID, kind, name, description, graph, sourceVersion, by, ts)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	_ = addEvent(s.db, workspaceID, actor, "saved workflow snapshot \""+name+"\" ("+kind+")")
	return s.WorkflowSnapshotByID(workspaceID, id)
}

// WorkflowSnapshots returns all saved snapshots for workspaceID and base kind, newest first.
func (s *Store) WorkflowSnapshots(workspaceID int64, kind string) ([]WorkflowSnapshot, error) {
	rows, err := s.db.Query(`SELECT l.id, l.workspace_id, l.kind, l.name, l.description, l.graph, l.source_ver, `+authorName+`, l.created_at
		FROM workflow_library l
		LEFT JOIN users u ON u.id = l.created_by
		WHERE l.workspace_id = ? AND l.kind = ?
		ORDER BY l.created_at DESC, l.id DESC`, workspaceID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowSnapshot
	for rows.Next() {
		var sn WorkflowSnapshot
		var at int64
		if err := rows.Scan(&sn.ID, &sn.WorkspaceID, &sn.Kind, &sn.Name, &sn.Description, &sn.Graph, &sn.SourceVersion, &sn.CreatedBy, &at); err != nil {
			return nil, err
		}
		sn.CreatedAt = time.Unix(at, 0)
		out = append(out, sn)
	}
	return out, rows.Err()
}

// WorkflowSnapshotByID returns one saved snapshot scoped to workspaceID.
func (s *Store) WorkflowSnapshotByID(workspaceID, id int64) (*WorkflowSnapshot, error) {
	var sn WorkflowSnapshot
	var at int64
	err := s.db.QueryRow(`SELECT l.id, l.workspace_id, l.kind, l.name, l.description, l.graph, l.source_ver, `+authorName+`, l.created_at
		FROM workflow_library l
		LEFT JOIN users u ON u.id = l.created_by
		WHERE l.workspace_id = ? AND l.id = ?`, workspaceID, id).
		Scan(&sn.ID, &sn.WorkspaceID, &sn.Kind, &sn.Name, &sn.Description, &sn.Graph, &sn.SourceVersion, &sn.CreatedBy, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sn.CreatedAt = time.Unix(at, 0)
	return &sn, nil
}

// UpdateWorkflowSnapshot replaces the graph (and optionally description) of an existing library
// snapshot in place, allowing iterative draft editing without touching the live canvas.
func (s *Store) UpdateWorkflowSnapshot(workspaceID, id int64, graph, description string, actor *User) (*WorkflowSnapshot, error) {
	sn, err := s.WorkflowSnapshotByID(workspaceID, id)
	if err != nil {
		return nil, err
	}
	desc := sn.Description
	if description != "" {
		desc = strings.TrimSpace(description)
		if len(desc) > 400 {
			return nil, invalid("Description must be at most 400 characters.")
		}
	}
	if _, err := s.db.Exec(`UPDATE workflow_library SET graph = ?, description = ? WHERE workspace_id = ? AND id = ?`,
		graph, desc, workspaceID, id); err != nil {
		return nil, err
	}
	_ = addEvent(s.db, workspaceID, actor, "updated workflow snapshot \""+sn.Name+"\" ("+sn.Kind+")")
	return s.WorkflowSnapshotByID(workspaceID, id)
}

// DeleteWorkflowSnapshot removes a saved snapshot from workspaceID's library.
func (s *Store) DeleteWorkflowSnapshot(workspaceID, id int64, actor *User) error {
	sn, err := s.WorkflowSnapshotByID(workspaceID, id)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM workflow_library WHERE workspace_id = ? AND id = ?`, workspaceID, id); err != nil {
		return err
	}
	_ = addEvent(s.db, workspaceID, actor, "deleted workflow snapshot \""+sn.Name+"\" ("+sn.Kind+")")
	return nil
}
