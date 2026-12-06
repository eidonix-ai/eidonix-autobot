package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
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
	WorkspaceID     int64   // 0 = all workspaces (unless WorkspaceIDs is non-empty)
	WorkspaceIDs    []int64 // optional explicit multi-repo selection
	WorkspaceName   string  // human-readable repository list
	ReviewerDiscord string
	ReviewerModel   string
	Note            string
	Status          string // pending, approved, rejected
	CreatedAt       time.Time
	DecidedBy       int64
	DecidedAt       time.Time
	TokenID         int64
}

// HasWorkspace reports whether wsID is selected on this request (or the request is for all repos).
func (r ReviewerRequest) HasWorkspace(wsID int64) bool {
	if len(r.WorkspaceIDs) > 0 {
		return slices.Contains(r.WorkspaceIDs, wsID)
	}
	return r.WorkspaceID == 0 || r.WorkspaceID == wsID
}

const reviewerRequestSelect = `SELECT r.id, r.prefix, r.workspace_id, r.workspace_ids, COALESCE(w.name, ''),
	r.reviewer_discord, r.reviewer_model, r.note, r.status, r.created_at,
	COALESCE(r.decided_by, 0), r.decided_at, COALESCE(r.token_id, 0)
	FROM reviewer_requests r LEFT JOIN workspaces w ON w.id = r.workspace_id`

func scanReviewerRequest(row scanner) (*ReviewerRequest, error) {
	var r ReviewerRequest
	var created, decided int64
	var wsIDsRaw string
	err := row.Scan(
		&r.ID, &r.Prefix, &r.WorkspaceID, &wsIDsRaw, &r.WorkspaceName,
		&r.ReviewerDiscord, &r.ReviewerModel, &r.Note, &r.Status, &created,
		&r.DecidedBy, &decided, &r.TokenID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.WorkspaceIDs = parseWorkspaceIDList(wsIDsRaw)
	if r.WorkspaceID > 0 && len(r.WorkspaceIDs) == 0 {
		r.WorkspaceIDs = []int64{r.WorkspaceID}
	}
	r.CreatedAt = time.Unix(created, 0)
	if decided != 0 {
		r.DecidedAt = time.Unix(decided, 0)
	}
	return &r, nil
}

func (s *Store) fillRequestWorkspaceLabel(r *ReviewerRequest) {
	if r == nil || len(r.WorkspaceIDs) == 0 {
		return
	}
	var names []string
	for _, id := range r.WorkspaceIDs {
		if ws, err := s.WorkspaceByID(id); err == nil && ws != nil {
			names = append(names, ws.Name)
		}
	}
	if len(names) > 0 {
		r.WorkspaceName = strings.Join(names, ", ")
	}
}

// CreateReviewerRequest mints an inert pending reviewer token request for a single workspaceID
// (or 0 for all eligible workspaces).
func (s *Store) CreateReviewerRequest(workspaceID int64, discord, model, note string) (*ReviewerRequest, string, error) {
	var ids []int64
	if workspaceID > 0 {
		ids = []int64{workspaceID}
	}
	return s.CreateReviewerRequestMulti(ids, discord, model, note)
}

// CreateReviewerRequestMulti mints an inert pending reviewer token request via /contribute for
// an explicit multi-select slice of workspaceIDs (empty = all eligible workspaces).
func (s *Store) CreateReviewerRequestMulti(workspaceIDs []int64, discord, model, note string) (*ReviewerRequest, string, error) {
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
	var cleanIDs []int64
	seen := map[int64]bool{}
	for _, id := range workspaceIDs {
		if id <= 0 {
			return nil, "", invalid("Choose valid repositories.")
		}
		if seen[id] {
			continue
		}
		if _, err := s.WorkspaceByID(id); err != nil {
			return nil, "", invalid("One of the selected repositories does not exist.")
		}
		seen[id] = true
		cleanIDs = append(cleanIDs, id)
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
	var singleWS int64
	if len(cleanIDs) == 1 {
		singleWS = cleanIDs[0]
	}
	wsIDsStr := formatWorkspaceIDList(cleanIDs)
	res, err := s.db.Exec(`INSERT INTO reviewer_requests
		(prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, note, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		prefix, hashAPIToken(raw), singleWS, wsIDsStr, discord, model, note, ts)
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
	s.fillRequestWorkspaceLabel(req)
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
	req, err := scanReviewerRequest(s.db.QueryRow(reviewerRequestSelect+` WHERE r.token_hash = ? AND r.status = 'pending'`, hashAPIToken(raw)))
	if err != nil {
		return nil, err
	}
	s.fillRequestWorkspaceLabel(req)
	return req, nil
}

// PendingReviewerRequests lists pending reviewer requests that a user with access to workspaceIDs
// may approve or reject (empty slice = all workspaces when isAdmin).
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
		if !isAdmin {
			if len(allow) == 0 {
				continue
			}
			if len(r.WorkspaceIDs) > 0 {
				matched := false
				for _, id := range r.WorkspaceIDs {
					if allow[id] {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
		}
		s.fillRequestWorkspaceLabel(r)
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ApproveReviewerRequest promotes a pending request for a single workspaceID (0 = all workspaces).
func (s *Store) ApproveReviewerRequest(reqID int64, approver *User, targetWorkspaceID int64, ttlDays int) (*APIToken, error) {
	var ids []int64
	if targetWorkspaceID > 0 {
		ids = []int64{targetWorkspaceID}
	}
	return s.ApproveReviewerRequestMulti(reqID, approver, ids, ttlDays)
}

// ApproveReviewerRequestMulti promotes a pending public reviewer request into an active
// reviewer-scoped api_tokens row owned by approver, restricted to targetWorkspaceIDs (empty =
// all workspaces accessible to approver).
func (s *Store) ApproveReviewerRequestMulti(reqID int64, approver *User, targetWorkspaceIDs []int64, ttlDays int) (*APIToken, error) {
	if approver == nil {
		return nil, invalid("Sign in to approve reviewer requests.")
	}
	if ttlDays < 0 || ttlDays > 365 {
		ttlDays = 90
	}
	var cleanIDs []int64
	seen := map[int64]bool{}
	for _, id := range targetWorkspaceIDs {
		if id <= 0 {
			continue
		}
		if seen[id] {
			continue
		}
		if _, err := s.WorkspaceByID(id); err != nil {
			return nil, invalid("One of the selected workspaces does not exist.")
		}
		seen[id] = true
		cleanIDs = append(cleanIDs, id)
	}
	if !approver.IsAdmin {
		allowed, err := s.Workspaces(approver)
		if err != nil {
			return nil, err
		}
		if len(allowed) == 0 {
			return nil, invalid("You do not have access to any workspace.")
		}
		allowSet := map[int64]bool{}
		for _, w := range allowed {
			allowSet[w.ID] = true
		}
		for _, id := range cleanIDs {
			if !allowSet[id] {
				return nil, invalid("You do not have access to all selected workspaces.")
			}
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var (
		prefix, tokenHash, discord, model, status, reqWSIDsRaw string
		reqWSID                                                int64
	)
	err = tx.QueryRow(`SELECT prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, status
		FROM reviewer_requests WHERE id = ?`, reqID).Scan(&prefix, &tokenHash, &reqWSID, &reqWSIDsRaw, &discord, &model, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("That reviewer request was already %s.", status)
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
	var singleWS int64
	if len(cleanIDs) == 1 {
		singleWS = cleanIDs[0]
	}
	wsIDsStr := formatWorkspaceIDList(cleanIDs)
	res, err := tx.Exec(`INSERT INTO api_tokens
		(user_id, name, prefix, token_hash, scope, workspace_id, workspace_ids, reviewer_discord, reviewer_model, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		approver.ID, name, prefix, tokenHash, TokenScopeReviewer, singleWS, wsIDsStr, discord, model, ts, exp)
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
	s.fillTokenWorkspaceLabel(tok)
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
	if !decider.IsAdmin && len(req.WorkspaceIDs) > 0 {
		allowed, err := s.Workspaces(decider)
		if err != nil {
			return err
		}
		allowSet := map[int64]bool{}
		for _, w := range allowed {
			allowSet[w.ID] = true
		}
		matched := false
		for _, id := range req.WorkspaceIDs {
			if allowSet[id] {
				matched = true
				break
			}
		}
		if !matched {
			return invalid("You do not have access to any of the requested workspaces.")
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
