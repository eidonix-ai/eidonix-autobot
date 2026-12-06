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
	WorkspaceID     int64   // 0 = multi-repo (see WorkspaceIDs)
	WorkspaceIDs    []int64 // explicit multi-repo selection
	WorkspaceName   string  // human-readable repository list
	ReviewerDiscord string
	ReviewerModel   string
	CreditPublic    bool
	Note            string
	Status          string // pending, approved, rejected
	CreatedAt       time.Time
	DecidedBy       int64
	DecidedAt       time.Time
	TokenID         int64
}

// HasWorkspace reports whether wsID is selected on this request.
func (r ReviewerRequest) HasWorkspace(wsID int64) bool {
	if len(r.WorkspaceIDs) > 0 {
		return slices.Contains(r.WorkspaceIDs, wsID)
	}
	return r.WorkspaceID > 0 && r.WorkspaceID == wsID
}

const reviewerRequestSelect = `SELECT r.id, r.prefix, r.workspace_id, r.workspace_ids, COALESCE(w.name, ''),
	r.reviewer_discord, r.reviewer_model, r.credit_public, r.note, r.status, r.created_at,
	COALESCE(r.decided_by, 0), r.decided_at, COALESCE(r.token_id, 0)
	FROM reviewer_requests r LEFT JOIN workspaces w ON w.id = r.workspace_id`

func scanReviewerRequest(row scanner) (*ReviewerRequest, error) {
	var r ReviewerRequest
	var created, decided int64
	var wsIDsRaw string
	err := row.Scan(
		&r.ID, &r.Prefix, &r.WorkspaceID, &wsIDsRaw, &r.WorkspaceName,
		&r.ReviewerDiscord, &r.ReviewerModel, &r.CreditPublic, &r.Note, &r.Status, &created,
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
	if label := formatWorkspaceNames(r.WorkspaceIDs, s.workspaceNameMap()); label != "" {
		r.WorkspaceName = label
	}
}

// CreateReviewerRequest creates a pending public reviewer request for a single workspaceID.
func (s *Store) CreateReviewerRequest(workspaceID int64, reviewerDiscord, reviewerModel, note string) (*ReviewerRequest, string, error) {
	var ids []int64
	if workspaceID > 0 {
		ids = []int64{workspaceID}
	}
	return s.CreateReviewerRequestWithCredit(ids, reviewerDiscord, reviewerModel, note, true)
}

// CreateReviewerRequestMulti creates a pending public reviewer token request scoped to an explicit
// list of workspaceIDs with public credit enabled.
func (s *Store) CreateReviewerRequestMulti(workspaceIDs []int64, reviewerDiscord, reviewerModel, note string) (*ReviewerRequest, string, error) {
	return s.CreateReviewerRequestWithCredit(workspaceIDs, reviewerDiscord, reviewerModel, note, true)
}

// CreateReviewerRequestWithCredit creates a pending public reviewer token request atomically
// validating workspace existence and the global pending queue cap inside a single transaction.
func (s *Store) CreateReviewerRequestWithCredit(workspaceIDs []int64, reviewerDiscord, reviewerModel, note string, creditPublic bool) (*ReviewerRequest, string, error) {
	discord := strings.TrimPrefix(strings.TrimSpace(reviewerDiscord), "@")
	model := strings.TrimSpace(reviewerModel)
	note = strings.TrimSpace(note)

	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return nil, "", invalid("Enter your Discord username (1 to 64 characters, no spaces).")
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
		seen[id] = true
		cleanIDs = append(cleanIDs, id)
	}
	if len(cleanIDs) == 0 {
		return nil, "", invalid("Select at least one repository you would like to review.")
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

	tx, err := s.db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	for _, id := range cleanIDs {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = ?)`, id).Scan(&exists); err != nil {
			return nil, "", err
		}
		if !exists {
			return nil, "", invalid("One of the selected repositories does not exist.")
		}
	}
	var pendingCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM reviewer_requests WHERE status = 'pending'`).Scan(&pendingCount); err != nil {
		return nil, "", err
	}
	if pendingCount >= 50 {
		return nil, "", invalid("Too many pending reviewer requests are waiting for approval; please ask a maintainer in Discord.")
	}
	res, err := tx.Exec(`INSERT INTO reviewer_requests
		(prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, credit_public, note, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		prefix, hashAPIToken(raw), singleWS, wsIDsStr, discord, model, creditPublic, note, ts)
	if err != nil {
		return nil, "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, "", err
	}
	req, err := scanReviewerRequest(tx.QueryRow(reviewerRequestSelect+` WHERE r.id = ?`, id))
	if err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	s.fillRequestWorkspaceLabel(req)
	return req, raw, nil
}

// PendingReviewerRequestByRawToken reports whether rawToken belongs to a still-pending public
// reviewer request.
func (s *Store) PendingReviewerRequestByRawToken(raw string) (*ReviewerRequest, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "ab_") || len(raw) < 20 {
		return nil, ErrNotFound
	}
	req, err := scanReviewerRequest(s.ro().QueryRow(reviewerRequestSelect+` WHERE r.token_hash = ? AND r.token_hash != '' AND r.status = 'pending'`, hashAPIToken(raw)))
	if err != nil {
		return nil, err
	}
	s.fillRequestWorkspaceLabel(req)
	return req, nil
}

// PendingReviewerRequests lists pending reviewer requests that a user with access to workspaceIDs
// may approve or reject. Non-admins only see requests where they belong to every requested workspace.
func (s *Store) PendingReviewerRequests(workspaceIDs []int64, isAdmin bool) ([]ReviewerRequest, error) {
	rows, err := s.ro().Query(reviewerRequestSelect + ` WHERE r.status = 'pending' ORDER BY r.created_at DESC, r.id DESC`)
	if err != nil {
		return nil, err
	}
	allow := map[int64]bool{}
	for _, id := range workspaceIDs {
		allow[id] = true
	}
	var out []ReviewerRequest
	for rows.Next() {
		r, err := scanReviewerRequest(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if !isAdmin {
			if len(r.WorkspaceIDs) == 0 {
				continue
			}
			ok := true
			for _, id := range r.WorkspaceIDs {
				if !allow[id] {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, *r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	names := s.workspaceNameMap()
	for i := range out {
		if len(out[i].WorkspaceIDs) > 0 {
			if label := formatWorkspaceNames(out[i].WorkspaceIDs, names); label != "" {
				out[i].WorkspaceName = label
			}
		}
	}
	return out, nil
}

// ApproveReviewerRequest promotes a pending request for a single workspaceID.
func (s *Store) ApproveReviewerRequest(reqID int64, approver *User, targetWorkspaceID int64, ttlDays int) (*APIToken, error) {
	var ids []int64
	if targetWorkspaceID > 0 {
		ids = []int64{targetWorkspaceID}
	}
	return s.ApproveReviewerRequestMulti(reqID, approver, ids, ttlDays)
}

// ApproveReviewerRequestMulti promotes a pending public reviewer request into an active
// reviewer-scoped api_tokens row owned by approver. Destination workspaces MUST be non-empty,
// within the requested scope (for non-admins and to prevent widening to private repos), and within
// approver's workspace membership.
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
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		cleanIDs = append(cleanIDs, id)
	}
	if len(cleanIDs) == 0 {
		return nil, invalid("Select at least one repository to approve for this reviewer.")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var (
		prefix, tokenHash, discord, model, status, reqWSIDsRaw string
		reqWSID                                                int64
		creditPublic                                           bool
	)
	err = tx.QueryRow(`SELECT prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, credit_public, status
		FROM reviewer_requests WHERE id = ?`, reqID).Scan(&prefix, &tokenHash, &reqWSID, &reqWSIDsRaw, &discord, &model, &creditPublic, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("That reviewer request was already %s.", status)
	}
	reqIDs := parseWorkspaceIDList(reqWSIDsRaw)
	if reqWSID > 0 && len(reqIDs) == 0 {
		reqIDs = []int64{reqWSID}
	}
	if len(reqIDs) == 0 && !approver.IsAdmin {
		return nil, invalid("Only an admin can approve an unscoped legacy request.")
	}

	// Verify destination workspaces exist, stay within requested scope, and are accessible to approver.
	for _, id := range cleanIDs {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = ?)`, id).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, invalid("One of the selected workspaces does not exist.")
		}
		if len(reqIDs) > 0 && !slices.Contains(reqIDs, id) {
			return nil, invalid("Approved workspaces must be within the repositories requested by the contributor.")
		}
		if !approver.IsAdmin {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, id, approver.ID).Scan(&member); err != nil {
				return nil, err
			}
			if !member {
				return nil, invalid("You do not have access to all selected workspaces.")
			}
		}
	}
	// Non-admin approver must also have access to every workspace on the persisted request.
	if !approver.IsAdmin {
		for _, id := range reqIDs {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, id, approver.ID).Scan(&member); err != nil {
				return nil, err
			}
			if !member {
				return nil, invalid("You do not have access to all repositories requested by this contributor.")
			}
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
	var singleWS int64
	if len(cleanIDs) == 1 {
		singleWS = cleanIDs[0]
	}
	wsIDsStr := formatWorkspaceIDList(cleanIDs)
	res, err := tx.Exec(`INSERT INTO api_tokens
		(user_id, name, prefix, token_hash, scope, workspace_id, workspace_ids, reviewer_discord, reviewer_model, credit_public, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		approver.ID, name, prefix, tokenHash, TokenScopeReviewer, singleWS, wsIDsStr, discord, model, creditPublic, ts, exp)
	if err != nil {
		return nil, err
	}
	tokID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE reviewer_requests SET status = 'approved', token_hash = '', decided_by = ?, decided_at = ?, token_id = ? WHERE id = ? AND status = 'pending'`,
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

// RejectReviewerRequest marks a pending public reviewer request as rejected and wipes its token hash.
// Non-admins must be a member of every requested workspace.
func (s *Store) RejectReviewerRequest(reqID int64, decider *User) error {
	if decider == nil {
		return invalid("Sign in to reject reviewer requests.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var status, reqWSIDsRaw string
	var reqWSID int64
	err = tx.QueryRow(`SELECT workspace_id, workspace_ids, status FROM reviewer_requests WHERE id = ?`, reqID).
		Scan(&reqWSID, &reqWSIDsRaw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "pending" {
		return invalid("That reviewer request was already %s.", status)
	}
	reqIDs := parseWorkspaceIDList(reqWSIDsRaw)
	if reqWSID > 0 && len(reqIDs) == 0 {
		reqIDs = []int64{reqWSID}
	}
	if !decider.IsAdmin {
		if len(reqIDs) == 0 {
			return invalid("Only an admin can reject an unscoped request.")
		}
		for _, id := range reqIDs {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, id, decider.ID).Scan(&member); err != nil {
				return err
			}
			if !member {
				return invalid("You do not have access to all repositories on this request.")
			}
		}
	}
	res, err := tx.Exec(`UPDATE reviewer_requests SET status = 'rejected', token_hash = '', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		decider.ID, now(), reqID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}
