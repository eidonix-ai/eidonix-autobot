package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

// SuperReviewToken is a one-time escalation token embedded in a local review comment so the PR
// author or a maintainer can trigger a frontier Super Agent re-adjudication without signing in.
type SuperReviewToken struct {
	Token       string
	WorkspaceID int64
	SourceRun   int64
	Item        int
	HeadSHA     string
	NodeID      string
	CreatedAt   time.Time
	UsedAt      time.Time
	NewRun      int64
}

// CreateSuperReviewToken returns an existing unused token for sourceRun or mints a fresh one.
func (s *Store) CreateSuperReviewToken(workspaceID, sourceRun int64, item int, headSHA, nodeID string) (string, error) {
	var existing string
	err := s.db.QueryRow(`SELECT token FROM super_review_tokens WHERE source_run = ? AND used_at = 0 LIMIT 1`, sourceRun).Scan(&existing)
	if err == nil && existing != "" {
		return existing, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(buf)
	_, err = s.db.Exec(`INSERT INTO super_review_tokens (token, workspace_id, source_run, item, head_sha, node_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, tok, workspaceID, sourceRun, item, headSHA, nodeID, now())
	if err != nil {
		return "", err
	}
	return tok, nil
}

// SuperReviewToken loads one escalation token by its opaque token string.
func (s *Store) SuperReviewToken(token string) (*SuperReviewToken, error) {
	var t SuperReviewToken
	var createdAt, usedAt int64
	err := s.db.QueryRow(`SELECT token, workspace_id, source_run, item, head_sha, node_id, created_at, used_at, new_run
		FROM super_review_tokens WHERE token = ?`, token).Scan(
		&t.Token, &t.WorkspaceID, &t.SourceRun, &t.Item, &t.HeadSHA, &t.NodeID, &createdAt, &usedAt, &t.NewRun)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.CreatedAt = time.Unix(createdAt, 0)
	if usedAt != 0 {
		t.UsedAt = time.Unix(usedAt, 0)
	}
	return &t, nil
}

// LatestSuperReviewToken returns the most recent escalation token minted for (workspaceID, item, headSHA),
// whether unused or already claimed, or ErrNotFound when none exists for that commit.
func (s *Store) LatestSuperReviewToken(workspaceID int64, item int, headSHA string) (*SuperReviewToken, error) {
	var t SuperReviewToken
	var createdAt, usedAt int64
	err := s.db.QueryRow(`SELECT token, workspace_id, source_run, item, head_sha, node_id, created_at, used_at, new_run
		FROM super_review_tokens
		WHERE workspace_id = ? AND item = ? AND head_sha = ?
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1`, workspaceID, item, headSHA).Scan(
		&t.Token, &t.WorkspaceID, &t.SourceRun, &t.Item, &t.HeadSHA, &t.NodeID, &createdAt, &usedAt, &t.NewRun)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.CreatedAt = time.Unix(createdAt, 0)
	if usedAt != 0 {
		t.UsedAt = time.Unix(usedAt, 0)
	}
	return &t, nil
}

// ClaimSuperReviewToken atomically marks token used if it has not been used yet.
func (s *Store) ClaimSuperReviewToken(token string) (bool, error) {
	res, err := s.db.Exec(`UPDATE super_review_tokens SET used_at = ? WHERE token = ? AND used_at = 0`, now(), token)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ResetSuperReviewToken clears used_at if launching the escalated run failed before queueing.
func (s *Store) ResetSuperReviewToken(token string) error {
	_, err := s.db.Exec(`UPDATE super_review_tokens SET used_at = 0, new_run = 0 WHERE token = ? AND new_run = 0`, token)
	return err
}

// SetSuperReviewTokenRun records the workflow run started by claiming token.
func (s *Store) SetSuperReviewTokenRun(token string, newRun int64) error {
	_, err := s.db.Exec(`UPDATE super_review_tokens SET new_run = ? WHERE token = ?`, newRun, token)
	return err
}

// StartClonedWorkflowRun inserts a workflow run with pre-populated step states (used to clone an
// already-completed run from a downstream review node while keeping upstream steps done).
func (s *Store) StartClonedWorkflowRun(r WorkflowRun, steps map[string]WorkflowStep) (int64, error) {
	if r.Status == "" {
		r.Status = "running"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var startedBy sql.NullInt64
	if r.StartedByID != 0 {
		startedBy = sql.NullInt64{Int64: r.StartedByID, Valid: true}
	}
	res, err := tx.Exec(`INSERT INTO workflow_runs (workspace_id, kind, event_node, item, head_sha, trigger_data, dry_run, graph, status, note, started_by, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.WorkspaceID, r.Kind, r.EventNode, r.Item, r.HeadSHA, r.TriggerData, r.DryRun, r.Graph, r.Status, r.Note, startedBy, now())
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	unix := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.Unix()
	}
	for nid, st := range steps {
		status := st.Status
		if status == "" {
			status = "pending"
		}
		if _, err := tx.Exec(`INSERT INTO workflow_steps (run_id, node_id, status, port, output, error, agent_run, started_at, finished_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, nid, status, st.Port, st.Output, st.Error, st.AgentRun, unix(st.StartedAt), unix(st.FinishedAt)); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// CompletedReviewCount returns how many non-dry-run workflow runs on item have completed (excluding
// draft-only runs), used to populate {run:round} (1 for first review, 2+ for re-reviews).
func (s *Store) CompletedReviewCount(workspaceID int64, kind string, item int) int {
	var n int
	if kind == "pr" {
		_ = s.db.QueryRow(`SELECT count(*) FROM workflow_runs
			WHERE workspace_id = ? AND kind = ? AND item = ? AND dry_run = 0 AND status = 'done' AND head_sha != ''`,
			workspaceID, kind, item).Scan(&n)
		return n
	}
	_ = s.db.QueryRow(`SELECT count(*) FROM workflow_runs
		WHERE workspace_id = ? AND kind = ? AND item = ? AND dry_run = 0 AND status = 'done'`,
		workspaceID, kind, item).Scan(&n)
	return n
}
