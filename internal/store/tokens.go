package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// API token scopes for MCP and programmatic agent access.
const (
	TokenScopeRead     = "read"     // inspect workspaces, workflows, runs, transcripts, cases
	TokenScopeDraft    = "draft"    // read + edit draft snapshots / non-live canvases + dry runs + charter
	TokenScopeLive     = "live"     // draft + promote drafts to live / modify live workflows
	TokenScopeReviewer = "reviewer" // strictly sandboxed to claiming & submitting external review jobs for one workspace
)

// ValidTokenScope reports whether scope is one of the supported API token scopes.
func ValidTokenScope(scope string) bool {
	return scope == TokenScopeRead || scope == TokenScopeDraft || scope == TokenScopeLive || scope == TokenScopeReviewer
}

// APIToken is a personal access token belonging to an Autobot user. Its raw secret is never stored.
type APIToken struct {
	ID               int64
	UserID           int64
	Name             string
	Prefix           string
	Scope            string
	WorkspaceID      int64    // 0 means all workspaces (unless WorkspaceIDs is non-empty)
	WorkspaceIDs     []int64  // optional explicit multi-repo allowlist
	WorkspaceName    string   // display label for single or multi-repo scope
	ReviewerDiscord     string   // Discord username bound to a reviewer-scoped token
	ReviewerModel       string   // agreed frontier model bound to a reviewer-scoped token
	CreditPublic        bool     // whether to credit ReviewerDiscord publicly on GitHub/dashboard (false = anonymous community contributor)
	LeaderboardUnranked bool     // when true, shown at bottom of public leaderboard as Host without taking podium medals
	WorkerState      string   // ready, busy, exhausted, cooldown, or ""
	QuotaShortPct    int    // 0..100 remaining in short/5h window, or -1 if unknown
	QuotaShortReset  time.Time
	QuotaWeeklyPct   int // 0..100 remaining in weekly window, or -1 if unknown
	QuotaWeeklyReset time.Time
	CooldownUntil    time.Time // explicit deadline while worker_state is exhausted or cooldown
	WorkerClient     string    // MCP clientInfo name/version (e.g. antigravity-cli/1.5.25)
	WorkerNote       string
	WorkerUpdatedAt  time.Time
	CreatedAt        time.Time
	ExpiresAt        time.Time // zero if no expiry
	LastUsedAt       time.Time // zero if never used
	RevokedAt        time.Time // zero if active
}

// ReviewerStatusUpdate carries live quota and health telemetry from a reviewer worker.
type ReviewerStatusUpdate struct {
	State         string // ready, busy, exhausted, cooldown
	ShortPct      *int   // nil = leave unchanged; -1 = clear/unknown; 0..100
	ShortReset    *time.Time
	WeeklyPct     *int // nil = leave unchanged; -1 = clear/unknown; 0..100
	WeeklyReset   *time.Time
	CooldownUntil *time.Time // optional explicit cooldown deadline; computed from depleted window if nil
	ClearCooldown bool       // explicitly clear an active cooldown when transitioning back to ready
	Note          string
}

// Active reports whether the token is neither revoked nor expired.
func (t APIToken) Active() bool {
	if !t.RevokedAt.IsZero() {
		return false
	}
	if !t.ExpiresAt.IsZero() && time.Now().After(t.ExpiresAt) {
		return false
	}
	return true
}

// IsReviewer reports whether this token is a sandboxed external-reviewer worker token.
func (t APIToken) IsReviewer() bool {
	return t.Scope == TokenScopeReviewer
}

// CanDraft reports whether the token may edit drafts, update charters, and run dry runs.
func (t APIToken) CanDraft() bool {
	return t.Scope == TokenScopeDraft || t.Scope == TokenScopeLive
}

// CanLive reports whether the token may modify live workflows or promote drafts to live.
func (t APIToken) CanLive() bool {
	return t.Scope == TokenScopeLive
}

// AllowsWorkspace reports whether the token may access workspaceID (given user auth already passed).
func (t APIToken) AllowsWorkspace(workspaceID int64) bool {
	if len(t.WorkspaceIDs) > 0 {
		return slices.Contains(t.WorkspaceIDs, workspaceID)
	}
	return t.WorkspaceID == 0 || t.WorkspaceID == workspaceID
}

// EffectiveWorkspaceIDs returns the explicit workspace IDs bound to the token, or nil if global.
func (t APIToken) EffectiveWorkspaceIDs() []int64 {
	if len(t.WorkspaceIDs) > 0 {
		return t.WorkspaceIDs
	}
	if t.WorkspaceID > 0 {
		return []int64{t.WorkspaceID}
	}
	return nil
}

func parseWorkspaceIDList(raw string) []int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if id, err := strconv.ParseInt(part, 10, 64); err == nil && id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func formatWorkspaceIDList(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	seen := map[int64]bool{}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	return strings.Join(parts, ",")
}

func hashAPIToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CreateAPIToken mints a new personal access token for user and returns the record plus the raw
// token string (shown once to the user). ttlDays == 0 means no expiration.
func (s *Store) CreateAPIToken(user *User, name, scope string, workspaceID int64, ttlDays int) (*APIToken, string, error) {
	return s.createAPIToken(user, name, scope, workspaceID, "", "", ttlDays)
}

// CreateReviewerAPIToken mints a workspace-scoped external-reviewer MCP token bound to a trusted
// reviewer's Discord username and agreed model. Any logged-in member who can view the workspace
// may issue one.
func (s *Store) CreateReviewerAPIToken(user *User, name string, workspaceID int64, reviewerDiscord, reviewerModel string, ttlDays int) (*APIToken, string, error) {
	return s.createAPIToken(user, name, TokenScopeReviewer, workspaceID, reviewerDiscord, reviewerModel, ttlDays)
}

func (s *Store) createAPIToken(user *User, name, scope string, workspaceID int64, reviewerDiscord, reviewerModel string, ttlDays int) (*APIToken, string, error) {
	if user == nil {
		return nil, "", invalid("Sign in to create a token.")
	}
	if !ValidTokenScope(scope) {
		return nil, "", invalid("Choose a valid scope: read, draft, live, or reviewer.")
	}
	reviewerDiscord = strings.TrimPrefix(strings.TrimSpace(reviewerDiscord), "@")
	reviewerModel = strings.TrimSpace(reviewerModel)
	if scope == TokenScopeReviewer {
		if reviewerDiscord == "" || utf8.RuneCountInString(reviewerDiscord) > 64 || strings.ContainsFunc(reviewerDiscord, unicode.IsControl) {
			return nil, "", invalid("Enter the reviewer's Discord username (up to 64 characters).")
		}
		if reviewerModel == "" || utf8.RuneCountInString(reviewerModel) > 120 || strings.ContainsFunc(reviewerModel, unicode.IsControl) {
			return nil, "", invalid("Enter the agreed model name (up to 120 characters, e.g. gemini-4-neon or claude-opus-5.5).")
		}
		if strings.TrimSpace(name) == "" {
			name = "Reviewer @" + reviewerDiscord + " (" + reviewerModel + ")"
			if utf8.RuneCountInString(name) > 80 {
				name = string([]rune(name)[:80])
			}
		}
	} else {
		reviewerDiscord = ""
		reviewerModel = ""
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		return nil, "", invalid("Give the token a name of up to 80 characters, such as Claude Code.")
	}
	if ttlDays < 0 || ttlDays > 365 {
		return nil, "", invalid("Expiration must be between 0 (never) and 365 days.")
	}
	if workspaceID < 0 {
		return nil, "", invalid("Choose a valid workspace or All workspaces.")
	}
	if workspaceID > 0 {
		ws, err := s.WorkspaceByID(workspaceID)
		if err != nil {
			return nil, "", invalid("That workspace does not exist.")
		}
		if !user.IsAdmin {
			allowed, err := s.Workspaces(user)
			if err != nil {
				return nil, "", err
			}
			ok := false
			for _, w := range allowed {
				if w.ID == ws.ID {
					ok = true
					break
				}
			}
			if !ok {
				return nil, "", invalid("You do not have access to that workspace.")
			}
		}
	}

	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return nil, "", err
	}
	raw := "ab_" + hex.EncodeToString(buf[:])
	prefix := raw[:12]
	ts := now()
	var exp int64
	if ttlDays > 0 {
		exp = ts + int64(ttlDays)*86400
	}
	res, err := s.db.Exec(`INSERT INTO api_tokens (user_id, name, prefix, token_hash, scope, workspace_id, reviewer_discord, reviewer_model, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, user.ID, name, prefix, hashAPIToken(raw), scope, workspaceID, reviewerDiscord, reviewerModel, ts, exp)
	if err != nil {
		return nil, "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, "", err
	}
	tok, err := s.apiTokenByID(id)
	if err != nil {
		return nil, "", err
	}
	return tok, raw, nil
}

func scanAPIToken(row scanner) (*APIToken, error) {
	var t APIToken
	var created, expires, lastUsed, revoked, shortReset, weeklyReset, cooldownUntil, workerUpd int64
	var wsName sql.NullString
	var wsIDsRaw string
	err := row.Scan(
		&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.Scope, &t.WorkspaceID, &wsIDsRaw, &wsName,
		&t.ReviewerDiscord, &t.ReviewerModel, &t.CreditPublic, &t.LeaderboardUnranked,
		&t.WorkerState, &t.QuotaShortPct, &shortReset, &t.QuotaWeeklyPct, &weeklyReset, &cooldownUntil, &t.WorkerClient, &t.WorkerNote, &workerUpd,
		&created, &expires, &lastUsed, &revoked,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.WorkspaceIDs = parseWorkspaceIDList(wsIDsRaw)
	t.WorkspaceName = wsName.String
	t.CreatedAt = time.Unix(created, 0)
	if shortReset != 0 {
		t.QuotaShortReset = time.Unix(shortReset, 0)
	}
	if weeklyReset != 0 {
		t.QuotaWeeklyReset = time.Unix(weeklyReset, 0)
	}
	if cooldownUntil != 0 {
		t.CooldownUntil = time.Unix(cooldownUntil, 0)
	}
	if workerUpd != 0 {
		t.WorkerUpdatedAt = time.Unix(workerUpd, 0)
	}
	if expires != 0 {
		t.ExpiresAt = time.Unix(expires, 0)
	}
	if lastUsed != 0 {
		t.LastUsedAt = time.Unix(lastUsed, 0)
	}
	if revoked != 0 {
		t.RevokedAt = time.Unix(revoked, 0)
	}
	return &t, nil
}

const apiTokenSelect = `SELECT t.id, t.user_id, t.name, t.prefix, t.scope, t.workspace_id, t.workspace_ids, w.name,
	t.reviewer_discord, t.reviewer_model, t.credit_public, t.leaderboard_unranked,
	t.worker_state, t.quota_short_pct, t.quota_short_reset, t.quota_weekly_pct, t.quota_weekly_reset, t.cooldown_until, t.worker_client, t.worker_note, t.worker_updated_at,
	t.created_at, t.expires_at, t.last_used_at, t.revoked_at
	FROM api_tokens t LEFT JOIN workspaces w ON w.id = t.workspace_id`

// workspaceNameMap loads all workspace ID->name pairs in a single read-only query so listing
// functions never issue nested queries while holding an open rows cursor (avoiding deadlocks on
// SQLite's 1-connection writer pool).
func (s *Store) workspaceNameMap() map[int64]string {
	out := map[int64]string{}
	rows, err := s.ro().Query(`SELECT id, name FROM workspaces`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	return out
}

func formatWorkspaceNames(ids []int64, names map[int64]string) string {
	var parts []string
	for _, id := range ids {
		if n := names[id]; n != "" {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Store) fillTokenWorkspaceLabel(t *APIToken) {
	if t == nil || len(t.WorkspaceIDs) == 0 {
		return
	}
	if label := formatWorkspaceNames(t.WorkspaceIDs, s.workspaceNameMap()); label != "" {
		t.WorkspaceName = label
	}
}

func (s *Store) apiTokenByID(id int64) (*APIToken, error) {
	return scanAPIToken(s.ro().QueryRow(apiTokenSelect+` WHERE t.id = ?`, id))
}

// APITokens lists all tokens belonging to userID, newest first.
func (s *Store) APITokens(userID int64) ([]APIToken, error) {
	rows, err := s.ro().Query(apiTokenSelect+` WHERE t.user_id = ? ORDER BY t.created_at DESC, t.id DESC`, userID)
	if err != nil {
		return nil, err
	}
	var out []APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, *t)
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

// RevokeAPIToken revokes a user's token.
func (s *Store) RevokeAPIToken(userID, tokenID int64) error {
	res, err := s.db.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at = 0`, now(), tokenID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CanManageReviewerToken reports whether actor may revoke tok given actor's workspace membership set.
// Admins and the token's creator may always revoke it; a non-admin workspace maintainer may revoke
// a reviewer token only if it is scoped to explicit workspace(s) and they belong to every one of them.
func CanManageReviewerToken(actor *User, tok *APIToken, memberWS map[int64]bool) bool {
	if actor == nil || tok == nil || !tok.IsReviewer() {
		return false
	}
	if actor.IsAdmin || tok.UserID == actor.ID {
		return true
	}
	ids := tok.EffectiveWorkspaceIDs()
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if !memberWS[id] {
			return false
		}
	}
	return true
}

// RevokeReviewerToken revokes an active reviewer-scoped API token and immediately releases any
// in-flight review_jobs leases held by that token back to 'open'.
func (s *Store) RevokeReviewerToken(actor *User, tokenID int64) error {
	if actor == nil {
		return invalid("Sign in to revoke reviewer tokens.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tok, err := scanAPIToken(tx.QueryRow(apiTokenSelect+` WHERE t.id = ?`, tokenID))
	if err != nil {
		return err
	}
	if !tok.IsReviewer() || !tok.RevokedAt.IsZero() {
		return ErrNotFound
	}
	if !actor.IsAdmin && tok.UserID != actor.ID {
		ids := tok.EffectiveWorkspaceIDs()
		if len(ids) == 0 {
			return invalid("Only an admin can revoke a global reviewer token.")
		}
		for _, wsID := range ids {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, wsID, actor.ID).Scan(&member); err != nil {
				return err
			}
			if !member {
				return invalid("You do not have access to all workspaces assigned to this reviewer token.")
			}
		}
	}
	ts := now()
	res, err := tx.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND scope = 'reviewer' AND revoked_at = 0`, ts, tokenID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// Release any active review claims held by the revoked token so PR reviews are never stalled.
	if _, err := tx.Exec(`UPDATE review_jobs
		SET status = 'open', claim_id = '', claimed_by = NULL, claimed_token = NULL,
		    claimed_discord = '', claimed_model = '', claimed_at = 0, lease_expires = 0
		WHERE status = 'claimed' AND claimed_token = ?`, tokenID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetReviewerLeaderboardUnranked marks or unmarks an active reviewer token as an unranked host
// contributor (shown at the bottom of the public leaderboard without taking Gold/Silver/Bronze).
func (s *Store) SetReviewerLeaderboardUnranked(actor *User, tokenID int64, unranked bool) error {
	if actor == nil {
		return invalid("Sign in to update reviewer tokens.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tok, err := scanAPIToken(tx.QueryRow(apiTokenSelect+` WHERE t.id = ?`, tokenID))
	if err != nil {
		return err
	}
	if !tok.IsReviewer() || !tok.RevokedAt.IsZero() {
		return ErrNotFound
	}
	if !actor.IsAdmin && tok.UserID != actor.ID {
		ids := tok.EffectiveWorkspaceIDs()
		if len(ids) == 0 {
			return invalid("Only an admin can update a global reviewer token.")
		}
		for _, wsID := range ids {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, wsID, actor.ID).Scan(&member); err != nil {
				return err
			}
			if !member {
				return invalid("You do not have access to all workspaces assigned to this reviewer token.")
			}
		}
	}
	flag := 0
	if unranked {
		flag = 1
	}
	if _, err := tx.Exec(`UPDATE api_tokens SET leaderboard_unranked = ? WHERE id = ? AND scope = 'reviewer' AND revoked_at = 0`, flag, tokenID); err != nil {
		return err
	}
	return tx.Commit()
}

// AuthenticateAPIToken verifies a raw bearer token and returns the active token and enabled user.
func (s *Store) AuthenticateAPIToken(raw string) (*APIToken, *User, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "ab_") || len(raw) < 20 {
		return nil, nil, ErrNotFound
	}
	tok, err := scanAPIToken(s.ro().QueryRow(apiTokenSelect+` WHERE t.token_hash = ?`, hashAPIToken(raw)))
	if err != nil {
		return nil, nil, err
	}
	if !tok.RevokedAt.IsZero() {
		return nil, nil, ErrNotFound
	}
	ts := now()
	if !tok.ExpiresAt.IsZero() && ts > tok.ExpiresAt.Unix() {
		return nil, nil, ErrNotFound
	}
	u, err := s.User(tok.UserID)
	if err != nil {
		return nil, nil, err
	}
	if u.Disabled {
		return nil, nil, ErrNotFound
	}
	// Update last_used_at if older than 60s to avoid unnecessary writes on bursts.
	if tok.LastUsedAt.IsZero() || ts-tok.LastUsedAt.Unix() >= 60 {
		_, _ = s.db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, ts, tok.ID)
		tok.LastUsedAt = time.Unix(ts, 0)
	}
	return tok, u, nil
}

// UpdateReviewerStatus updates live health and quota telemetry reported by an external reviewer
// worker using its reviewer-scoped MCP token.
func (s *Store) UpdateReviewerStatus(tokenID int64, upd ReviewerStatusUpdate) (*APIToken, error) {
	state := strings.ToLower(strings.TrimSpace(upd.State))
	switch state {
	case "ready", "busy", "exhausted", "cooldown":
	default:
		return nil, invalid("Choose a valid worker state: ready, busy, exhausted, or cooldown.")
	}
	cur, err := s.apiTokenByID(tokenID)
	if err != nil {
		return nil, err
	}
	if !cur.IsReviewer() || !cur.Active() {
		return nil, invalid("Only active reviewer-scoped tokens may report worker status.")
	}
	shortPct := cur.QuotaShortPct
	if upd.ShortPct != nil {
		v := *upd.ShortPct
		if v < -1 || v > 100 {
			return nil, invalid("short_pct must be between 0 and 100 (or -1 for unknown).")
		}
		shortPct = v
	}
	var shortReset int64
	if !cur.QuotaShortReset.IsZero() {
		shortReset = cur.QuotaShortReset.Unix()
	}
	if upd.ShortReset != nil {
		if upd.ShortReset.IsZero() {
			shortReset = 0
		} else {
			shortReset = upd.ShortReset.Unix()
		}
	}
	weeklyPct := cur.QuotaWeeklyPct
	if upd.WeeklyPct != nil {
		v := *upd.WeeklyPct
		if v < -1 || v > 100 {
			return nil, invalid("weekly_pct must be between 0 and 100 (or -1 for unknown).")
		}
		weeklyPct = v
	}
	var weeklyReset int64
	if !cur.QuotaWeeklyReset.IsZero() {
		weeklyReset = cur.QuotaWeeklyReset.Unix()
	}
	if upd.WeeklyReset != nil {
		if upd.WeeklyReset.IsZero() {
			weeklyReset = 0
		} else {
			weeklyReset = upd.WeeklyReset.Unix()
		}
	}
	note := strings.TrimSpace(upd.Note)
	if utf8.RuneCountInString(note) > 200 {
		note = string([]rune(note)[:200])
	}
	ts := now()
	var cooldownUntil int64
	if !cur.CooldownUntil.IsZero() && cur.CooldownUntil.Unix() > ts {
		cooldownUntil = cur.CooldownUntil.Unix()
	}

	// Guard against a healthy sibling slot accidentally clearing an active cooldown/exhausted state.
	switch state {
	case "exhausted", "cooldown":
		if upd.CooldownUntil != nil && !upd.CooldownUntil.IsZero() {
			if upd.CooldownUntil.Unix() > cooldownUntil {
				cooldownUntil = upd.CooldownUntil.Unix()
			}
		} else {
			// Derive exact deadline from whichever window is actually depleted (never a healthy weekly window!).
			var derived int64
			if weeklyPct >= 0 && weeklyPct <= 5 && weeklyReset > ts {
				derived = weeklyReset
			} else if shortPct >= 0 && shortPct <= 5 && shortReset > ts {
				derived = shortReset
			} else if shortReset > ts {
				derived = shortReset
			} else if weeklyReset > ts && state == "exhausted" {
				derived = weeklyReset
			} else {
				derived = ts + 15*60
			}
			if derived > cooldownUntil {
				cooldownUntil = derived
			}
		}
	case "ready", "busy":
		// Only clear an active cooldown if explicitly cleared OR verified healthy quota (>5%) OR expired.
		verifiedHealthy := upd.ShortPct != nil && shortPct > 5 && (weeklyPct < 0 || weeklyPct > 5)
		if cooldownUntil > ts && !upd.ClearCooldown && !verifiedHealthy {
			// Preserve existing exhausted/cooldown state & note so a sibling slot cannot clear it!
			state = cur.WorkerState
			if note == "" {
				note = cur.WorkerNote
			}
		} else {
			cooldownUntil = 0
		}
	}

	if _, err := s.db.Exec(`UPDATE api_tokens
		SET worker_state = ?, quota_short_pct = ?, quota_short_reset = ?,
		    quota_weekly_pct = ?, quota_weekly_reset = ?, cooldown_until = ?, worker_note = ?, worker_updated_at = ?
		WHERE id = ?`, state, shortPct, shortReset, weeklyPct, weeklyReset, cooldownUntil, note, ts, tokenID); err != nil {
		return nil, err
	}
	return s.apiTokenByID(tokenID)
}

// RecordAPITokenClient stores the MCP client harness name/version observed for tokenID
// (e.g. "antigravity-cli/1.5.25" or "codex/0.174.0").
func (s *Store) RecordAPITokenClient(tokenID int64, client string) {
	client = strings.TrimSpace(client)
	if tokenID <= 0 || client == "" {
		return
	}
	if utf8.RuneCountInString(client) > 80 {
		client = string([]rune(client)[:80])
	}
	_, _ = s.db.Exec(`UPDATE api_tokens SET worker_client = ? WHERE id = ? AND worker_client != ?`, client, tokenID, client)
}

// ActiveReviewerTokens lists all active (non-revoked, non-expired, enabled-user) reviewer-scoped
// tokens that can access at least one workspace in workspaceIDs (empty = all workspaces).
func (s *Store) ActiveReviewerTokens(workspaceIDs []int64) ([]APIToken, error) {
	ts := now()
	rows, err := s.ro().Query(apiTokenSelect+`
		JOIN users u ON u.id = t.user_id
		WHERE t.scope = 'reviewer' AND t.revoked_at = 0 AND (t.expires_at = 0 OR t.expires_at > ?) AND u.disabled = 0
		ORDER BY t.worker_updated_at DESC, t.id ASC`, ts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allow := map[int64]bool{}
	for _, id := range workspaceIDs {
		allow[id] = true
	}
	var out []APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		if len(allow) > 0 {
			if len(t.WorkspaceIDs) > 0 {
				matched := false
				for _, id := range t.WorkspaceIDs {
					if allow[id] {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			} else if t.WorkspaceID > 0 && !allow[t.WorkspaceID] {
				continue
			}
		}
		out = append(out, *t)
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

// AddEvent records a line in a workspace's audit history.
func (s *Store) AddEvent(workspaceID int64, actor *User, summary string) error {
	return addEvent(s.db, workspaceID, actor, summary)
}
