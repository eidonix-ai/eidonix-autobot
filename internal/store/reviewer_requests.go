package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// PublicReviewerModels is the strict allowlist of models accepted on the public /contribute page.
var PublicReviewerModels = []string{
	"gemini-4-neon",
	"gpt-6.2-astra",
	"gpt-6.0-astra",
}

// IsPublicReviewerModel reports whether model is in the strict public /contribute allowlist.
func IsPublicReviewerModel(model string) bool {
	m := strings.TrimSpace(model)
	for _, allowed := range PublicReviewerModels {
		if m == allowed {
			return true
		}
	}
	return false
}

// ReviewerRequest is a self-service external reviewer token request submitted via /contribute
// that remains inert until a workspace maintainer approves it.
type ReviewerRequest struct {
	ID              int64
	Prefix          string
	WorkspaceID     int64  // 0 = all workspaces accessible to approving maintainer
	WorkspaceName   string // populated when WorkspaceID > 0
	ReviewerDiscord string
	ReviewerModel   string
	Note            string
	Status          string // pending, approved, rejected
	CreatedAt       time.Time
	DecidedBy       int64
	DecidedAt       time.Time
	TokenID         int64
}

const reviewerRequestSelect = `SELECT r.id, r.prefix, r.workspace_id, COALESCE(w.name, ''),
	r.reviewer_discord, r.reviewer_model, r.note, r.status, r.created_at,
	COALESCE(r.decided_by, 0), r.decided_at, COALESCE(r.token_id, 0)
	FROM reviewer_requests r LEFT JOIN workspaces w ON w.id = r.workspace_id`

func scanReviewerRequest(row scanner) (*ReviewerRequest, error) {
	var r ReviewerRequest
	var created, decided int64
	err := row.Scan(
		&r.ID, &r.Prefix, &r.WorkspaceID, &r.WorkspaceName,
		&r.ReviewerDiscord, &r.ReviewerModel, &r.Note, &r.Status, &created,
		&r.DecidedBy, &decided, &r.TokenID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt = time.Unix(created, 0)
	if decided != 0 {
		r.DecidedAt = time.Unix(decided, 0)
	}
	return &r, nil
}

// CreateReviewerRequest mints an inert pending reviewer token request via /contribute and returns
// the request record plus the raw ab_... token (shown once to the contributor). It cannot
// authenticate any MCP work until approved by a workspace maintainer.
func (s *Store) CreateReviewerRequest(workspaceID int64, discord, model, note string) (*ReviewerRequest, string, error) {
	discord = strings.TrimPrefix(strings.TrimSpace(discord), "@")
	model = strings.TrimSpace(model)
	note = strings.TrimSpace(note)
	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, unicode.IsControl) {
		return nil, "", invalid("Enter your Discord username (up to 64 characters).")
	}
	if !IsPublicReviewerModel(model) {
		return nil, "", invalid("Choose one of the accepted models: gemini-4-neon, gpt-6.2-astra, or gpt-6.0-astra.")
	}
	if utf8.RuneCountInString(note) > 200 || strings.ContainsFunc(note, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
		return nil, "", invalid("Optional note must be at most 200 characters.")
	}
	if workspaceID < 0 {
		return nil, "", invalid("Choose a valid repository.")
	}
	if workspaceID > 0 {
		if _, err := s.WorkspaceByID(workspaceID); err != nil {
			return nil, "", invalid("That repository does not exist.")
		}
	}
	var pendingCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM reviewer_requests WHERE status = 'pending'`).Scan(&pendingCount); err != nil {
		return nil, "", err
	}
	if pendingCount >= 50 {
		return nil, "", invalid("Too many pending reviewer requests are waiting for approval; please ask a maintainer in Discord.")
	}

	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return nil, "", err
	}
	raw := "ab_" + hex.EncodeToString(buf[:])
	prefix := raw[:12]
	ts := now()
	res, err := s.db.Exec(`INSERT INTO reviewer_requests
		(prefix, token_hash, workspace_id, reviewer_discord, reviewer_model, note, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`,
		prefix, hashAPIToken(raw), workspaceID, discord, model, note, ts)
	if err != nil {
		return nil, "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, "", err
	}
	req, err := scanReviewerRequest(s.db.QueryRow(reviewerRequestSelect+` WHERE r.id = ?`, id))
	if err != nil {
		return nil, "", err
	}
	return req, raw, nil
}

// PendingReviewerRequestByRawToken reports whether rawToken belongs to a still-pending public
// reviewer request (used by /mcp to return a clear "pending approval" message without exposing
// any workspace data).
func (s *Store) PendingReviewerRequestByRawToken(raw string) (*ReviewerRequest, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "ab_") || len(raw) < 20 {
		return nil, ErrNotFound
	}
	return scanReviewerRequest(s.db.QueryRow(reviewerRequestSelect+` WHERE r.token_hash = ? AND r.status = 'pending'`, hashAPIToken(raw)))
}

// PendingReviewerRequests lists pending reviewer requests that a user with access to workspaceIDs
// may approve or reject (empty slice = all workspaces, e.g. admin).
func (s *Store) PendingReviewerRequests(workspaceIDs []int64, isAdmin bool) ([]ReviewerRequest, error) {
	rows, err := s.db.Query(reviewerRequestSelect + ` WHERE r.status = 'pending' ORDER BY r.created_at DESC, r.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allow := map[int64]bool{}
	for _, id := range workspaceIDs {
		allow[id] = true
	}
	var out []ReviewerRequest
	for rows.Next() {
		r, err := scanReviewerRequest(rows)
		if err != nil {
			return nil, err
		}
		if !isAdmin && r.WorkspaceID > 0 && !allow[r.WorkspaceID] {
			continue
		}
		if !isAdmin && r.WorkspaceID == 0 && len(allow) == 0 {
			continue
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ApproveReviewerRequest promotes a pending public reviewer request into an active reviewer-scoped
// api_tokens row owned by approver (inheriting approver's workspace access for targetWorkspaceID,
// where 0 means all workspaces accessible to approver).
func (s *Store) ApproveReviewerRequest(reqID int64, approver *User, targetWorkspaceID int64, ttlDays int) (*APIToken, error) {
	if approver == nil {
		return nil, invalid("Sign in to approve reviewer requests.")
	}
	if ttlDays < 0 || ttlDays > 365 {
		ttlDays = 90
	}
	if targetWorkspaceID < 0 {
		return nil, invalid("Choose a valid workspace.")
	}
	if targetWorkspaceID > 0 {
		if _, err := s.WorkspaceByID(targetWorkspaceID); err != nil {
			return nil, invalid("That workspace does not exist.")
		}
	}
	if !approver.IsAdmin {
		allowed, err := s.Workspaces(approver)
		if err != nil {
			return nil, err
		}
		if len(allowed) == 0 {
			return nil, invalid("You do not have access to any workspace.")
		}
		if targetWorkspaceID > 0 {
			ok := false
			for _, w := range allowed {
				if w.ID == targetWorkspaceID {
					ok = true
					break
				}
			}
			if !ok {
				return nil, invalid("You do not have access to that workspace.")
			}
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var (
		prefix, tokenHash, discord, model, status string
		reqWSID                                   int64
	)
	err = tx.QueryRow(`SELECT prefix, token_hash, workspace_id, reviewer_discord, reviewer_model, status
		FROM reviewer_requests WHERE id = ?`, reqID).Scan(&prefix, &tokenHash, &reqWSID, &discord, &model, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("That reviewer request was already %s.", status)
	}
	// If approver did not override workspace_id, verify approver has access to the requested workspace.
	if targetWorkspaceID == 0 && reqWSID > 0 && !approver.IsAdmin {
		allowed, err := s.Workspaces(approver)
		if err != nil {
			return nil, err
		}
		ok := false
		for _, w := range allowed {
			if w.ID == reqWSID {
				ok = true
				break
			}
		}
		if !ok {
			return nil, invalid("You do not have access to the requested workspace.")
		}
	}

	name := "Reviewer @" + discord + " (" + model + ")"
	if utf8.RuneCountInString(name) > 80 {
		name = string([]rune(name)[:80])
	}
	ts := now()
	var exp int64
	if ttlDays > 0 {
		exp = ts + int64(ttlDays)*86400
	}
	res, err := tx.Exec(`INSERT INTO api_tokens
		(user_id, name, prefix, token_hash, scope, workspace_id, reviewer_discord, reviewer_model, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		approver.ID, name, prefix, tokenHash, TokenScopeReviewer, targetWorkspaceID, discord, model, ts, exp)
	if err != nil {
		return nil, err
	}
	tokID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE reviewer_requests SET status = 'approved', decided_by = ?, decided_at = ?, token_id = ? WHERE id = ? AND status = 'pending'`,
		approver.ID, ts, tokID, reqID); err != nil {
		return nil, err
	}
	tok, err := scanAPIToken(tx.QueryRow(apiTokenSelect+` WHERE t.id = ?`, tokID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tok, nil
}

// RejectReviewerRequest marks a pending public reviewer request as rejected.
func (s *Store) RejectReviewerRequest(reqID int64, decider *User) error {
	if decider == nil {
		return invalid("Sign in to reject reviewer requests.")
	}
	req, err := scanReviewerRequest(s.db.QueryRow(reviewerRequestSelect+` WHERE r.id = ?`, reqID))
	if err != nil {
		return err
	}
	if req.Status != "pending" {
		return invalid("That reviewer request was already %s.", req.Status)
	}
	if !decider.IsAdmin && req.WorkspaceID > 0 {
		allowed, err := s.Workspaces(decider)
		if err != nil {
			return err
		}
		ok := false
		for _, w := range allowed {
			if w.ID == req.WorkspaceID {
				ok = true
				break
			}
		}
		if !ok {
			return invalid("You do not have access to that workspace.")
		}
	}
	res, err := s.db.Exec(`UPDATE reviewer_requests SET status = 'rejected', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		decider.ID, now(), reqID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
