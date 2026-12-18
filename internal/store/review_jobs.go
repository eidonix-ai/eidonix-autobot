package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ReviewJob is a single queued external-review task opened by an External Review canvas block
// and claimed/submitted by a trusted reviewer via a reviewer-scoped MCP token.
type ReviewJob struct {
	ID               int64
	WorkspaceID      int64
	WorkspaceName    string
	RunID            int64
	NodeID           string
	NodeName         string
	ItemKind         string
	ItemNumber       int
	HeadSHA          string
	Title            string
	Instruction      string
	Goal             string
	AllowedModels    string
	Status           string // open, claimed, completed, timed_out, cancelled
	LeaseMinutes     int
	ClaimID          string // unique per-assignment lease token preventing stale-slot overwrite
	ClaimedBy        int64
	ClaimedToken     int64
	ClaimedDiscord   string
	ClaimedModel     string
	ClaimedAt        time.Time
	LeaseExpires     time.Time
	SubmittedBy      int64
	SubmittedDiscord string
	SubmittedModel   string
	Summary          string
	Report           string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	FinishedAt       time.Time
}

const reviewJobSelect = `SELECT j.id, j.workspace_id, COALESCE(w.name, ''), j.run_id, j.node_id, j.node_name,
	j.item_kind, j.item_number, j.head_sha, j.title, j.instruction, j.goal, j.allowed_models,
	j.status, j.lease_minutes, j.claim_id, COALESCE(j.claimed_by, 0), COALESCE(j.claimed_token, 0),
	j.claimed_discord, j.claimed_model, j.claimed_at, j.lease_expires,
	COALESCE(j.submitted_by, 0), j.submitted_discord, j.submitted_model,
	j.summary, j.report, j.created_at, j.expires_at, j.finished_at
	FROM review_jobs j LEFT JOIN workspaces w ON w.id = j.workspace_id`

func scanReviewJob(row scanner) (*ReviewJob, error) {
	var j ReviewJob
	var claimedAt, leaseExp, createdAt, expiresAt, finishedAt int64
	err := row.Scan(
		&j.ID, &j.WorkspaceID, &j.WorkspaceName, &j.RunID, &j.NodeID, &j.NodeName,
		&j.ItemKind, &j.ItemNumber, &j.HeadSHA, &j.Title, &j.Instruction, &j.Goal, &j.AllowedModels,
		&j.Status, &j.LeaseMinutes, &j.ClaimID, &j.ClaimedBy, &j.ClaimedToken,
		&j.ClaimedDiscord, &j.ClaimedModel, &claimedAt, &leaseExp,
		&j.SubmittedBy, &j.SubmittedDiscord, &j.SubmittedModel,
		&j.Summary, &j.Report, &createdAt, &expiresAt, &finishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if claimedAt != 0 {
		j.ClaimedAt = time.Unix(claimedAt, 0)
	}
	if leaseExp != 0 {
		j.LeaseExpires = time.Unix(leaseExp, 0)
	}
	if createdAt != 0 {
		j.CreatedAt = time.Unix(createdAt, 0)
	}
	if expiresAt != 0 {
		j.ExpiresAt = time.Unix(expiresAt, 0)
	}
	if finishedAt != 0 {
		j.FinishedAt = time.Unix(finishedAt, 0)
	}
	return &j, nil
}

func newClaimID() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return "clm_" + hex.EncodeToString(buf[:])
}

// ModelAllowedForJob reports whether agreedModel matches the job's optional comma-separated
// AllowedModels allowlist (exact case-insensitive match; blank means any reviewer model is allowed).
func ModelAllowedForJob(allowedModels, agreedModel string) bool {
	allowedModels = strings.TrimSpace(allowedModels)
	if allowedModels == "" {
		return true
	}
	agreed := strings.ToLower(strings.TrimSpace(agreedModel))
	if agreed == "" {
		return false
	}
	for _, part := range strings.Split(allowedModels, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" && p == agreed {
			return true
		}
	}
	return false
}

// OpenReviewJob records a waiting external-review job for (runID, nodeID), or returns the existing
// one on restart/resume so a resumed workflow never duplicates an open/claimed/completed job.
// If a prior job for (runID, nodeID) ended cancelled or timed_out (e.g. superseded SHA before a
// manual resume or loop retry), it is cleanly reopened with the fresh head_sha and payload.
func (s *Store) OpenReviewJob(job ReviewJob) (*ReviewJob, error) {
	if job.LeaseMinutes <= 0 {
		job.LeaseMinutes = 20
	}
	ts := now()
	exp := job.ExpiresAt.Unix()
	if job.ExpiresAt.IsZero() {
		exp = ts + 6*3600
	}
	_, err := s.db.Exec(`INSERT INTO review_jobs
		(workspace_id, run_id, node_id, node_name, item_kind, item_number, head_sha, title,
		 instruction, goal, allowed_models, status, lease_minutes, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?)
		ON CONFLICT(run_id, node_id) DO UPDATE SET
			node_name = excluded.node_name,
			head_sha = excluded.head_sha,
			title = excluded.title,
			instruction = excluded.instruction,
			goal = excluded.goal,
			allowed_models = excluded.allowed_models,
			status = 'open',
			lease_minutes = excluded.lease_minutes,
			claimed_by = NULL,
			claimed_token = NULL,
			claimed_discord = '',
			claimed_model = '',
			claimed_at = 0,
			lease_expires = 0,
			claim_id = '',
			submitted_by = NULL,
			submitted_discord = '',
			submitted_model = '',
			summary = '',
			report = '',
			created_at = excluded.created_at,
			expires_at = excluded.expires_at,
			finished_at = 0
		WHERE review_jobs.status IN ('cancelled', 'timed_out')`,
		job.WorkspaceID, job.RunID, job.NodeID, job.NodeName, job.ItemKind, job.ItemNumber, job.HeadSHA, job.Title,
		job.Instruction, job.Goal, strings.TrimSpace(job.AllowedModels), job.LeaseMinutes, ts, exp)
	if err != nil {
		return nil, err
	}
	return s.ReviewJobFor(job.RunID, job.NodeID)
}

// ReviewJobFor returns the external-review job for one workflow run step, or ErrNotFound.
func (s *Store) ReviewJobFor(runID int64, nodeID string) (*ReviewJob, error) {
	return scanReviewJob(s.ro().QueryRow(reviewJobSelect+` WHERE j.run_id = ? AND j.node_id = ?`, runID, nodeID))
}

// ReviewJobByID returns a single review job by ID, or ErrNotFound.
func (s *Store) ReviewJobByID(id int64) (*ReviewJob, error) {
	return scanReviewJob(s.ro().QueryRow(reviewJobSelect+` WHERE j.id = ?`, id))
}

// prJobObsolete reports whether a PR review job has been superseded because the PR is no longer
// open or moved to a newer head_sha in the local item index.
func prJobObsolete(q querier, j *ReviewJob) (bool, string) {
	if j == nil || j.ItemKind != "pr" || j.ItemNumber <= 0 || j.HeadSHA == "" {
		return false, ""
	}
	var curSHA, curState string
	if err := q.QueryRow(`SELECT head_sha, state FROM items WHERE workspace_id = ? AND number = ?`, j.WorkspaceID, j.ItemNumber).Scan(&curSHA, &curState); err != nil {
		return false, ""
	}
	if curState != "" && curState != "open" {
		return true, "PR #" + strconv.Itoa(j.ItemNumber) + " is now " + curState
	}
	if curSHA != "" && !strings.EqualFold(curSHA, j.HeadSHA) {
		return true, "PR #" + strconv.Itoa(j.ItemNumber) + " moved to a newer commit (" + shortSHA(curSHA) + " vs " + shortSHA(j.HeadSHA) + ")"
	}
	return false, ""
}

func (s *Store) releaseExpiredReviewLeases(q querier, ts int64) error {
	_, err := q.Exec(`UPDATE review_jobs
		SET status = 'open', claim_id = '', claimed_by = NULL, claimed_token = NULL,
		    claimed_discord = '', claimed_model = '', claimed_at = 0, lease_expires = 0
		WHERE status = 'claimed' AND lease_expires > 0 AND lease_expires <= ?`, ts)
	return err
}

// ListReviewJobs lists review jobs for workspaceID (0 = all workspaces), optionally filtered by
// status ("open", "claimed", "active" = open+claimed, "completed", "all"). Expired leases are
// automatically returned to open first.
func (s *Store) ListReviewJobs(workspaceID int64, status string, limit int) ([]ReviewJob, error) {
	if workspaceID > 0 {
		return s.ListReviewJobsForWorkspaces([]int64{workspaceID}, status, limit)
	}
	return s.ListReviewJobsForWorkspaces(nil, status, limit)
}

// ListReviewJobsForWorkspaces lists review jobs scoped to workspaceIDs (empty slice = all
// workspaces). Expired leases are automatically returned to open first.
func (s *Store) ListReviewJobsForWorkspaces(workspaceIDs []int64, status string, limit int) ([]ReviewJob, error) {
	ts := now()
	var hasExpired bool
	if s.ro().QueryRow(`SELECT EXISTS (SELECT 1 FROM review_jobs WHERE status = 'claimed' AND lease_expires > 0 AND lease_expires <= ?)`, ts).Scan(&hasExpired) == nil && hasExpired {
		_ = s.releaseExpiredReviewLeases(s.db, ts)
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	where := []string{"1=1"}
	var args []any
	if len(workspaceIDs) > 0 {
		placeholders := make([]string, len(workspaceIDs))
		for i, id := range workspaceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where = append(where, "j.workspace_id IN ("+strings.Join(placeholders, ",")+")")
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "open":
		where = append(where, "j.status = 'open' AND j.expires_at > ?")
		args = append(args, ts)
	case "active":
		where = append(where, "j.status IN ('open','claimed') AND j.expires_at > ?")
		args = append(args, ts)
	case "claimed", "completed", "timed_out", "cancelled":
		where = append(where, "j.status = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(status)))
	case "all":
	default:
		return nil, invalid("Unknown status filter; use open, active, claimed, completed, timed_out, cancelled, or all.")
	}
	args = append(args, limit)
	rows, err := s.ro().Query(reviewJobSelect+` WHERE `+strings.Join(where, " AND ")+` ORDER BY j.created_at ASC, j.id ASC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewJob
	for rows.Next() {
		j, err := scanReviewJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// WorkerUnavailableReason returns a non-empty reason if tok is currently marked exhausted or
// in cooldown and its explicit CooldownUntil deadline has not elapsed.
func (t APIToken) WorkerUnavailableReason(nowUnix int64) string {
	st := strings.ToLower(strings.TrimSpace(t.WorkerState))
	if st != "exhausted" && st != "cooldown" {
		return ""
	}
	if !t.CooldownUntil.IsZero() && t.CooldownUntil.Unix() > nowUnix {
		return "This reviewer account is currently " + st + " until " + t.CooldownUntil.UTC().Format(time.RFC3339) + "."
	}
	if t.CooldownUntil.IsZero() && !t.WorkerUpdatedAt.IsZero() && nowUnix-t.WorkerUpdatedAt.Unix() < 15*60 {
		return "This reviewer account is currently marked " + st + "; update status to ready before claiming work."
	}
	return ""
}

// ClaimReviewJob atomically claims either a specific jobID (when > 0) or the oldest eligible open
// job in workspaceID for the given reviewer API token. Returns ErrNotFound when no eligible job is
// available.
func (s *Store) ClaimReviewJob(workspaceID, jobID int64, tok *APIToken, leaseMinutes int) (*ReviewJob, error) {
	return s.ClaimReviewJobInWorkspaces([]int64{workspaceID}, jobID, tok, leaseMinutes)
}

// ClaimReviewJobInWorkspaces atomically claims either a specific jobID (when > 0) or the oldest
// eligible open job across workspaceIDs for the given reviewer API token, minting a fresh unique
// claim_id. Returns ErrNotFound when no eligible job is available.
func (s *Store) ClaimReviewJobInWorkspaces(workspaceIDs []int64, jobID int64, tok *APIToken, leaseMinutes int) (*ReviewJob, error) {
	if tok == nil || !tok.IsReviewer() {
		return nil, invalid("Claiming review jobs requires a reviewer-scoped MCP token.")
	}
	var allowed []int64
	for _, id := range workspaceIDs {
		if id > 0 && tok.AllowsWorkspace(id) {
			allowed = append(allowed, id)
		}
	}
	if len(allowed) == 0 {
		return nil, invalid("This reviewer token is not authorized for any requested workspace.")
	}
	placeholders := make([]string, len(allowed))
	wsArgs := make([]any, len(allowed))
	for i, id := range allowed {
		placeholders[i] = "?"
		wsArgs[i] = id
	}
	inClause := "(" + strings.Join(placeholders, ",") + ")"

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	ts := now()
	// Re-read the token's live cooldown/revocation state inside the transaction so a sibling slot's
	// concurrent cooldown immediately blocks new claims.
	freshTok, err := scanAPIToken(tx.QueryRow(apiTokenSelect+` WHERE t.id = ?`, tok.ID))
	if err != nil {
		return nil, err
	}
	if !freshTok.Active() {
		return nil, invalid("This reviewer token is no longer active.")
	}
	if reason := freshTok.WorkerUnavailableReason(ts); reason != "" {
		return nil, invalid("%s", reason)
	}

	if err := s.releaseExpiredReviewLeases(tx, ts); err != nil {
		return nil, err
	}

	var candidate *ReviewJob
	if jobID > 0 {
		qArgs := append([]any{jobID}, wsArgs...)
		j, err := scanReviewJob(tx.QueryRow(reviewJobSelect+` WHERE j.id = ? AND j.workspace_id IN `+inClause, qArgs...))
		if err != nil {
			return nil, err
		}
		if j.Status != "open" {
			return nil, invalid("Review job #%d is not open (current status: %s).", jobID, j.Status)
		} else if j.ExpiresAt.Unix() <= ts {
			return nil, invalid("Review job #%d has expired.", jobID)
		} else if !ModelAllowedForJob(j.AllowedModels, freshTok.ReviewerModel) {
			return nil, invalid("Review job #%d requires model matching %q (this token is agreed for %q).", jobID, j.AllowedModels, freshTok.ReviewerModel)
		} else if obs, reason := prJobObsolete(tx, j); obs {
			_, _ = tx.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE id = ? AND status = 'open'`, ts, j.ID)
			_ = tx.Commit()
			return nil, invalid("%s; review job #%d has been cancelled so you don't waste tokens on obsolete code.", reason, jobID)
		} else {
			candidate = j
		}
	} else {
		qArgs := append(append([]any{}, wsArgs...), ts)
		rows, err := tx.Query(reviewJobSelect+` WHERE j.workspace_id IN `+inClause+` AND j.status = 'open' AND j.expires_at > ? ORDER BY j.created_at ASC, j.id ASC`, qArgs...)
		if err != nil {
			return nil, err
		}
		var openList []ReviewJob
		for rows.Next() {
			j, err := scanReviewJob(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			openList = append(openList, *j)
		}
		rows.Close()
		var cancelledAny bool
		// Fair load distribution: if this reviewer already holds >= 1 active unexpired claim, check
		// whether other online idle reviewers exist so one fast multi-slot worker doesn't starve
		// 5-minute community donors on freshly opened (< 5 min) jobs.
		const fairGraceSeconds = 300
		const peerOnlineSeconds = 600
		var myActiveClaims int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM review_jobs
			WHERE status = 'claimed' AND expires_at > ? AND (claimed_token = ? OR (claimed_discord != '' AND LOWER(claimed_discord) = LOWER(?)))`,
			ts, freshTok.ID, freshTok.ReviewerDiscord).Scan(&myActiveClaims)
		var idlePeers []APIToken
		if myActiveClaims > 0 {
			prows, perr := tx.Query(apiTokenSelect+`
				JOIN users u ON u.id = t.user_id
				WHERE t.scope = 'reviewer' AND t.revoked_at = 0 AND (t.expires_at = 0 OR t.expires_at > ?) AND u.disabled = 0
				  AND t.id != ? AND LOWER(t.reviewer_discord) != LOWER(?)
				  AND (t.last_used_at >= ? OR t.worker_updated_at >= ?)
				  AND t.cooldown_until <= ? AND LOWER(t.worker_state) NOT IN ('exhausted', 'cooldown')
				  AND NOT EXISTS (
				      SELECT 1 FROM review_jobs rj
				      WHERE rj.status = 'claimed' AND rj.expires_at > ?
				        AND (rj.claimed_token = t.id OR (rj.claimed_discord != '' AND LOWER(rj.claimed_discord) = LOWER(t.reviewer_discord)))
				  )`, ts, freshTok.ID, freshTok.ReviewerDiscord, ts-peerOnlineSeconds, ts-peerOnlineSeconds, ts, ts)
			if perr == nil {
				for prows.Next() {
					if pt, serr := scanAPIToken(prows); serr == nil {
						idlePeers = append(idlePeers, *pt)
					}
				}
				prows.Close()
			}
		}
		hasIdlePeerFor := func(j *ReviewJob) bool {
			for i := range idlePeers {
				p := &idlePeers[i]
				if p.AllowsWorkspace(j.WorkspaceID) && ModelAllowedForJob(j.AllowedModels, p.ReviewerModel) {
					return true
				}
			}
			return false
		}
		for i := range openList {
			j := &openList[i]
			if obs, _ := prJobObsolete(tx, j); obs {
				_, _ = tx.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE id = ? AND status = 'open'`, ts, j.ID)
				cancelledAny = true
				continue
			}
			if !ModelAllowedForJob(j.AllowedModels, freshTok.ReviewerModel) {
				continue
			}
			if myActiveClaims > 0 && ts-j.CreatedAt.Unix() < fairGraceSeconds && hasIdlePeerFor(j) {
				continue
			}
			candidate = j
			break
		}
		if candidate == nil {
			if cancelledAny {
				_ = tx.Commit()
			}
			return nil, ErrNotFound
		}
	}

	lm := candidate.LeaseMinutes
	if leaseMinutes > 0 {
		lm = leaseMinutes
	}
	if lm < 5 {
		lm = 5
	}
	if lm > 120 {
		lm = 120
	}
	leaseExp := ts + int64(lm)*60
	if candidate.ExpiresAt.Unix() > ts && leaseExp > candidate.ExpiresAt.Unix() {
		leaseExp = candidate.ExpiresAt.Unix()
	}
	claimID := newClaimID()

	res, err := tx.Exec(`UPDATE review_jobs
		SET status = 'claimed', claim_id = ?, claimed_by = ?, claimed_token = ?,
		    claimed_discord = ?, claimed_model = ?, claimed_at = ?, lease_expires = ?
		WHERE id = ? AND status = 'open'`,
		claimID, freshTok.UserID, freshTok.ID, freshTok.ReviewerDiscord, freshTok.ReviewerModel, ts, leaseExp, candidate.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, invalid("That review job was just claimed by another reviewer.")
	}
	claimed, err := scanReviewJob(tx.QueryRow(reviewJobSelect+` WHERE j.id = ?`, candidate.ID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// HeartbeatReviewJob extends the claim lease for a job currently held by tok (enforcing claimID
// when provided).
func (s *Store) HeartbeatReviewJob(jobID int64, claimID string, tok *APIToken, extendMinutes int) (*ReviewJob, error) {
	if tok == nil || !tok.IsReviewer() {
		return nil, invalid("Heartbeating review jobs requires a reviewer-scoped MCP token.")
	}
	if extendMinutes <= 0 {
		extendMinutes = 20
	}
	if extendMinutes < 5 {
		extendMinutes = 5
	}
	if extendMinutes > 120 {
		extendMinutes = 120
	}
	ts := now()
	j, err := s.ReviewJobByID(jobID)
	if err != nil {
		return nil, err
	}
	if !tok.AllowsWorkspace(j.WorkspaceID) || j.Status != "claimed" || j.ClaimedToken != tok.ID {
		return nil, invalid("This token does not hold an active claim on that review job.")
	}
	claimID = strings.TrimSpace(claimID)
	if claimID != "" && j.ClaimID != "" && j.ClaimID != claimID {
		return nil, invalid("Claim ID mismatch: your lease on review job #%d was superseded.", jobID)
	}
	if j.ExpiresAt.Unix() <= ts {
		return nil, invalid("That review job has expired.")
	}
	newExp := ts + int64(extendMinutes)*60
	if newExp > j.ExpiresAt.Unix() {
		newExp = j.ExpiresAt.Unix()
	}
	res, err := s.db.Exec(`UPDATE review_jobs SET lease_expires = ?
		WHERE id = ? AND status = 'claimed' AND claimed_token = ? AND (? = '' OR claim_id = ?)`,
		newExp, jobID, tok.ID, claimID, claimID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, invalid("Your claim on review job #%d is no longer active.", jobID)
	}
	return s.ReviewJobByID(jobID)
}

// ReleaseReviewJob returns a single claimed job back to open so another reviewer can claim it
// (enforcing claimID when provided so a stale slot cannot release a sibling slot's fresh lease).
func (s *Store) ReleaseReviewJob(jobID int64, claimID string, tok *APIToken) (*ReviewJob, error) {
	if tok == nil || !tok.IsReviewer() {
		return nil, invalid("Releasing review jobs requires a reviewer-scoped MCP token.")
	}
	j, err := s.ReviewJobByID(jobID)
	if err != nil {
		return nil, err
	}
	if !tok.AllowsWorkspace(j.WorkspaceID) || j.Status != "claimed" || j.ClaimedToken != tok.ID {
		return nil, invalid("This token does not hold an active claim on that review job.")
	}
	claimID = strings.TrimSpace(claimID)
	if claimID != "" && j.ClaimID != "" && j.ClaimID != claimID {
		return nil, invalid("Claim ID mismatch: review job #%d is now held by a newer lease.", jobID)
	}
	res, err := s.db.Exec(`UPDATE review_jobs
		SET status = 'open', claim_id = '', claimed_by = NULL, claimed_token = NULL,
		    claimed_discord = '', claimed_model = '', claimed_at = 0, lease_expires = 0
		WHERE id = ? AND status = 'claimed' AND claimed_token = ? AND (? = '' OR claim_id = ?)`,
		jobID, tok.ID, claimID, claimID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, invalid("Your claim on review job #%d is no longer active.", jobID)
	}
	return s.ReviewJobByID(jobID)
}

// SubmitReviewJob completes a claimed review job with the reviewer's report and summary, recording
// the token's canonical ReviewerDiscord and ReviewerModel. Enforces claimID (when provided) and
// verifies the PR head SHA has not been superseded since the job was opened.
func (s *Store) SubmitReviewJob(jobID int64, claimID string, tok *APIToken, summary, report, reportedModel string) (*ReviewJob, error) {
	if tok == nil || !tok.IsReviewer() {
		return nil, invalid("Submitting review jobs requires a reviewer-scoped MCP token.")
	}
	report = strings.TrimSpace(report)
	if report == "" {
		return nil, invalid("Review report cannot be empty.")
	}
	if reportedModel = strings.TrimSpace(reportedModel); reportedModel != "" && !strings.EqualFold(reportedModel, tok.ReviewerModel) {
		return nil, invalid("Model mismatch: this token is agreed for %q, not %q.", tok.ReviewerModel, reportedModel)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		var lines []string
		for _, line := range strings.Split(report, "\n") {
			if strings.TrimSpace(line) == "" && len(lines) == 0 {
				continue
			}
			lines = append(lines, line)
			if len(lines) >= 8 || len(strings.Join(lines, "\n")) >= 600 {
				break
			}
		}
		summary = strings.TrimSpace(strings.Join(lines, "\n"))
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	ts := now()
	j, err := scanReviewJob(tx.QueryRow(reviewJobSelect+` WHERE j.id = ?`, jobID))
	if err != nil {
		return nil, err
	}
	if !tok.AllowsWorkspace(j.WorkspaceID) {
		return nil, invalid("This reviewer token is not authorized for that workspace.")
	}
	claimID = strings.TrimSpace(claimID)
	switch j.Status {
	case "cancelled":
		return nil, invalid("This review job was cancelled (the PR was updated, closed, or the run was stopped).")
	case "timed_out":
		return nil, invalid("This review job already timed out.")
	case "completed":
		// Idempotent retry: if the client lost the HTTP response and retried submit_review_job
		// with the same token and claim_id, return the already-completed job as success.
		if j.ClaimedToken == tok.ID && (claimID == "" || j.ClaimID == "" || j.ClaimID == claimID) {
			return j, nil
		}
		return nil, invalid("This review job was already completed by another reviewer.")
	case "open":
		// Late-submission grace: if the contributor's lease expired and returned the job to open
		// but NOBODY else claimed it yet, accept their completed review rather than wasting their tokens.
		if j.ExpiresAt.Unix() <= ts {
			return nil, invalid("This review job has expired.")
		}
		if !ModelAllowedForJob(j.AllowedModels, tok.ReviewerModel) {
			return nil, invalid("Review job #%d requires model matching %q (this token is agreed for %q).", jobID, j.AllowedModels, tok.ReviewerModel)
		}
	case "claimed":
		if j.ClaimedToken != tok.ID {
			return nil, invalid("This review job is currently claimed by another reviewer.")
		}
		if claimID != "" && j.ClaimID != "" && j.ClaimID != claimID {
			return nil, invalid("Claim ID mismatch: your lease on review job #%d was superseded by a newer claim.", jobID)
		}
		if j.ExpiresAt.Unix() <= ts {
			return nil, invalid("This review job has expired.")
		}
		// Note: if lease_expires <= ts but nobody else has reclaimed the job yet, accept the
		// completed review cleanly so the contributor's frontier tokens are never wasted!
	}

	// Guard against submitting an obsolete review after a newer commit was pushed to the PR.
	if obs, reason := prJobObsolete(tx, j); obs {
		_, _ = tx.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE id = ?`, ts, jobID)
		_ = tx.Commit()
		return nil, invalid("%s; this review job has been cancelled.", reason)
	}

	submittedDiscord := ""
	if tok.CreditPublic {
		submittedDiscord = tok.ReviewerDiscord
	}
	var res sql.Result
	if j.Status == "open" {
		cid := claimID
		if cid == "" {
			cid = newClaimID()
		}
		res, err = tx.Exec(`UPDATE review_jobs
			SET status = 'completed', claim_id = ?, claimed_by = ?, claimed_token = ?,
			    claimed_discord = ?, claimed_model = ?, claimed_at = ?, lease_expires = ?,
			    submitted_by = ?, submitted_discord = ?, submitted_model = ?,
			    summary = ?, report = ?, finished_at = ?
			WHERE id = ? AND status = 'open'`,
			cid, tok.UserID, tok.ID, tok.ReviewerDiscord, tok.ReviewerModel, ts, ts,
			tok.UserID, submittedDiscord, tok.ReviewerModel, summary, report, ts, jobID)
	} else {
		res, err = tx.Exec(`UPDATE review_jobs
			SET status = 'completed', submitted_by = ?, submitted_discord = ?, submitted_model = ?,
			    summary = ?, report = ?, finished_at = ?
			WHERE id = ? AND status = 'claimed' AND claimed_token = ? AND (? = '' OR claim_id = ?)`,
			tok.UserID, submittedDiscord, tok.ReviewerModel, summary, report, ts, jobID, tok.ID, claimID, claimID)
	}
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, invalid("Could not complete review job (it may have timed out, been cancelled, or been reclaimed).")
	}
	out, err := scanReviewJob(tx.QueryRow(reviewJobSelect+` WHERE j.id = ?`, jobID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// TimeoutReviewJob transitions an open or claimed review job to timed_out if it has not completed.
func (s *Store) TimeoutReviewJob(jobID int64) error {
	_, err := s.db.Exec(`UPDATE review_jobs SET status = 'timed_out', finished_at = ? WHERE id = ? AND status IN ('open','claimed')`, now(), jobID)
	return err
}

// CancelReviewJobsForRun cancels any open or claimed review jobs belonging to runID when the run
// is stopped, superseded, or its PR closes.
func (s *Store) CancelReviewJobsForRun(runID int64) error {
	_, err := s.db.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE run_id = ? AND status IN ('open','claimed')`, now(), runID)
	return err
}

// CancelSupersededReviewJobs cancels open or claimed PR review jobs whose head_sha is older than
// newHeadSHA so reviewers never waste effort or submit verdicts for obsolete commits.
func (s *Store) CancelSupersededReviewJobs(workspaceID int64, itemNumber int, newHeadSHA string) error {
	newHeadSHA = strings.TrimSpace(newHeadSHA)
	if workspaceID <= 0 || itemNumber <= 0 || newHeadSHA == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ?
		WHERE workspace_id = ? AND item_kind = 'pr' AND item_number = ?
		  AND status IN ('open', 'claimed') AND head_sha != '' AND LOWER(head_sha) != LOWER(?)`,
		now(), workspaceID, itemNumber, newHeadSHA)
	return err
}

// LatestCompletedReviewJobForRun returns the most recently completed external review job for
// runID, or ErrNotFound when none completed in this run.
func (s *Store) LatestCompletedReviewJobForRun(runID int64) (*ReviewJob, error) {
	return scanReviewJob(s.db.QueryRow(reviewJobSelect+` WHERE j.run_id = ? AND j.status = 'completed' ORDER BY j.finished_at DESC, j.id DESC LIMIT 1`, runID))
}

// ReviewQueueSummary summarizes active external review queue counts across workspaceIDs.
type ReviewQueueSummary struct {
	Open    int
	Claimed int
}

// ReviewQueueCounts returns open and claimed external review job counts across workspaceIDs
// (after releasing any expired leases).
func (s *Store) ReviewQueueCounts(workspaceIDs []int64) (ReviewQueueSummary, error) {
	ts := now()
	_ = s.releaseExpiredReviewLeases(s.db, ts)
	var out ReviewQueueSummary
	where := "status IN ('open','claimed') AND expires_at > ?"
	args := []any{ts}
	if len(workspaceIDs) > 0 {
		ph := make([]string, len(workspaceIDs))
		for i, id := range workspaceIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		where += " AND workspace_id IN (" + strings.Join(ph, ",") + ")"
	}
	rows, err := s.db.Query(`SELECT status, COUNT(*) FROM review_jobs WHERE `+where+` GROUP BY status`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var c int
		if err := rows.Scan(&st, &c); err != nil {
			return out, err
		}
		switch st {
		case "open":
			out.Open = c
		case "claimed":
			out.Claimed = c
		}
	}
	return out, rows.Err()
}

// ActiveClaimCountsByToken returns the number of active (unexpired) claimed review jobs per
// reviewer API token ID, used to derive "Reviewing (N)" status without racy busy/ready flipping.
func (s *Store) ActiveClaimCountsByToken() (map[int64]int, error) {
	ts := now()
	rows, err := s.ro().Query(`SELECT claimed_token, COUNT(*) FROM review_jobs
		WHERE status = 'claimed' AND claimed_token IS NOT NULL AND expires_at > ?
		GROUP BY claimed_token`, ts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ReviewerTokenStats summarizes completed review volume for one reviewer API token.
type ReviewerTokenStats struct {
	TotalCompleted  int
	Recent7d        int
	Recent24h       int
	LastCompletedAt time.Time
}

// ReviewerStatsByToken aggregates completed review counts per reviewer token ID across
// workspaceIDs (empty = all workspaces). Read-only against s.ro().
func (s *Store) ReviewerStatsByToken(workspaceIDs []int64) (map[int64]ReviewerTokenStats, error) {
	ts := now()
	cut7d := ts - 7*86400
	cut24h := ts - 86400
	var (
		query string
		args  []any
	)
	args = append(args, cut7d, cut24h)
	if len(workspaceIDs) > 0 {
		qs := make([]string, len(workspaceIDs))
		for i, id := range workspaceIDs {
			qs[i] = "?"
			args = append(args, id)
		}
		query = `SELECT claimed_token, COUNT(*),
			SUM(CASE WHEN finished_at >= ? THEN 1 ELSE 0 END),
			SUM(CASE WHEN finished_at >= ? THEN 1 ELSE 0 END),
			MAX(finished_at)
			FROM review_jobs
			WHERE status = 'completed' AND claimed_token IS NOT NULL AND workspace_id IN (` + strings.Join(qs, ",") + `)
			GROUP BY claimed_token`
	} else {
		query = `SELECT claimed_token, COUNT(*),
			SUM(CASE WHEN finished_at >= ? THEN 1 ELSE 0 END),
			SUM(CASE WHEN finished_at >= ? THEN 1 ELSE 0 END),
			MAX(finished_at)
			FROM review_jobs
			WHERE status = 'completed' AND claimed_token IS NOT NULL
			GROUP BY claimed_token`
	}
	rows, err := s.ro().Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]ReviewerTokenStats{}
	for rows.Next() {
		var tokID, lastAt int64
		var st ReviewerTokenStats
		if err := rows.Scan(&tokID, &st.TotalCompleted, &st.Recent7d, &st.Recent24h, &lastAt); err != nil {
			return nil, err
		}
		if lastAt > 0 {
			st.LastCompletedAt = time.Unix(lastAt, 0)
		}
		out[tokID] = st
	}
	return out, rows.Err()
}

// LeaderboardEntry represents one public-credit community reviewer on a join-link leaderboard.
type LeaderboardEntry struct {
	Rank         int
	Discord      string
	TotalReviews int
	Recent7d     int
	Recent24h    int
	Models       []string
	ActiveClaims int
	Online       bool
	StatusLabel  string // Reviewing (N), Online, Low quota, Cooldown, Exhausted, Idle
	StatusTone   string // busy, ok, warn, err, muted
	LastReviewAt time.Time
	Tier         string // Frontier Legend, Code Guardian, Bug Hunter, First Review, On Deck
	TierTone     string // gold, ok, info, muted
	Unranked     bool   // host/operator contributor appended after ranked community standings (excluded from podium)
}

// Leaderboard is the public community review scoreboard scoped to an invite link's repositories.
// Contributors who opted out of public credit (credit_public = 0) are never named and are only
// counted in AnonymousReviews / AnonymousRecent7d.
type Leaderboard struct {
	Entries               []LeaderboardEntry // ranked contributors with >= 1 completed review
	OnDeck                []LeaderboardEntry // approved public-credit reviewers with 0 completed reviews yet
	TotalReviews          int
	TotalRecent7d         int
	AnonymousReviews      int
	AnonymousRecent7d     int
	ActiveReviewersOnline int
	ActiveReviewersTotal  int
}

func leaderboardTier(total int) (string, string) {
	switch {
	case total >= 50:
		return "Frontier Legend", "gold"
	case total >= 15:
		return "Code Guardian", "ok"
	case total >= 5:
		return "Bug Hunter", "info"
	case total >= 1:
		return "First Review", "ok"
	default:
		return "On Deck", "muted"
	}
}

// ContributorLeaderboard computes the public-safe community reviewer leaderboard for workspaceIDs.
// Fail-closed: returns an empty leaderboard if workspaceIDs is empty.
func (s *Store) ContributorLeaderboard(workspaceIDs []int64, nowT time.Time) (*Leaderboard, error) {
	lb := &Leaderboard{}
	if len(workspaceIDs) == 0 {
		return lb, nil
	}
	if nowT.IsZero() {
		nowT = time.Now()
	}
	ts := nowT.Unix()
	cut7d := ts - 7*86400
	cut24h := ts - 86400

	qs := make([]string, len(workspaceIDs))
	args := make([]any, 0, len(workspaceIDs))
	for i, id := range workspaceIDs {
		qs[i] = "?"
		args = append(args, id)
	}
	rows, err := s.ro().Query(`SELECT j.submitted_discord, j.submitted_model, j.finished_at, COALESCE(t.credit_public, 1), COALESCE(t.leaderboard_unranked, 0)
		FROM review_jobs j LEFT JOIN api_tokens t ON t.id = j.claimed_token
		WHERE j.status = 'completed' AND j.workspace_id IN (`+strings.Join(qs, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	type agg struct {
		discord   string
		total     int
		recent7d  int
		recent24  int
		lastAt    int64
		models    map[string]bool
		claims    int
		online    bool
		readyOK   bool
		lowQuota  bool
		cooldown  bool
		exhausted bool
		unranked  bool
	}
	byKey := map[string]*agg{}
	for rows.Next() {
		var disc, model string
		var finishedAt int64
		var creditPub, unranked bool
		if err := rows.Scan(&disc, &model, &finishedAt, &creditPub, &unranked); err != nil {
			rows.Close()
			return nil, err
		}
		lb.TotalReviews++
		is7d := finishedAt >= cut7d
		is24h := finishedAt >= cut24h
		if is7d {
			lb.TotalRecent7d++
		}
		disc = strings.TrimPrefix(strings.TrimSpace(disc), "@")
		if disc == "" || !creditPub {
			lb.AnonymousReviews++
			if is7d {
				lb.AnonymousRecent7d++
			}
			continue
		}
		key := strings.ToLower(disc)
		a := byKey[key]
		if a == nil {
			a = &agg{discord: disc, models: map[string]bool{}}
			byKey[key] = a
		}
		if unranked {
			a.unranked = true
		}
		a.total++
		if is7d {
			a.recent7d++
		}
		if is24h {
			a.recent24++
		}
		if finishedAt > a.lastAt {
			a.lastAt = finishedAt
		}
		if m := strings.TrimSpace(model); m != "" {
			a.models[m] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	// Overlay live presence & models from active reviewer tokens scoped to these workspaces.
	activeToks, err := s.ActiveReviewerTokens(workspaceIDs)
	if err != nil {
		return nil, err
	}
	claimCounts, _ := s.ActiveClaimCountsByToken()
	lb.ActiveReviewersTotal = len(activeToks)
	for _, t := range activeToks {
		claims := claimCounts[t.ID]
		lastSeen := t.WorkerUpdatedAt
		if t.LastUsedAt.After(lastSeen) {
			lastSeen = t.LastUsedAt
		}
		fresh := !lastSeen.IsZero() && nowT.Sub(lastSeen) <= 15*time.Minute
		ws := strings.ToLower(strings.TrimSpace(t.WorkerState))
		cooldownActive := !t.CooldownUntil.IsZero() && t.CooldownUntil.After(nowT)
		resumedAfterStatus := !t.WorkerUpdatedAt.IsZero() && t.LastUsedAt.After(t.WorkerUpdatedAt) && fresh

		var online, readyOK, lowQuota, isCooldown, isExhausted bool
		switch {
		case claims > 0:
			online = true
		case ws == "exhausted":
			if cooldownActive {
				isExhausted = true
			} else if resumedAfterStatus {
				online, readyOK = true, true
			} else if fresh {
				isExhausted = true
			}
		case ws == "cooldown":
			if cooldownActive {
				isCooldown = true
			} else if resumedAfterStatus {
				online, readyOK = true, true
			} else if fresh {
				isCooldown = true
			}
		case fresh:
			online = true
			if !t.WorkerUpdatedAt.IsZero() && ((t.QuotaShortPct >= 0 && t.QuotaShortPct <= 20) || (t.QuotaWeeklyPct >= 0 && t.QuotaWeeklyPct <= 20)) {
				lowQuota = true
			} else {
				readyOK = true
			}
		}
		if online {
			lb.ActiveReviewersOnline++
		}
		if !t.CreditPublic {
			continue // Never expose anonymous reviewers by handle on the public board!
		}
		disc := strings.TrimPrefix(strings.TrimSpace(t.ReviewerDiscord), "@")
		if disc == "" {
			continue
		}
		key := strings.ToLower(disc)
		a := byKey[key]
		if a == nil {
			a = &agg{discord: disc, models: map[string]bool{}}
			byKey[key] = a
		}
		a.claims += claims
		if online {
			a.online = true
		}
		if readyOK {
			a.readyOK = true
		}
		if lowQuota {
			a.lowQuota = true
		}
		if isCooldown {
			a.cooldown = true
		}
		if isExhausted {
			a.exhausted = true
		}
		if t.LeaderboardUnranked {
			a.unranked = true
		}
		if m := strings.TrimSpace(t.ReviewerModel); m != "" {
			a.models[m] = true
		}
	}

	for _, a := range byKey {
		models := make([]string, 0, len(a.models))
		for m := range a.models {
			models = append(models, m)
		}
		sort.Strings(models)
		tier, tone := leaderboardTier(a.total)
		if a.unranked {
			tier, tone = "", ""
		}
		statusLabel, statusTone := "Idle", "muted"
		switch {
		case a.claims > 0:
			statusLabel, statusTone = "Reviewing ("+strconv.Itoa(a.claims)+")", "busy"
		case a.readyOK:
			statusLabel, statusTone = "Online", "ok"
		case a.lowQuota:
			statusLabel, statusTone = "Low quota", "warn"
		case a.cooldown:
			statusLabel, statusTone = "Cooldown", "warn"
		case a.exhausted:
			statusLabel, statusTone = "Exhausted", "err"
		}
		ent := LeaderboardEntry{
			Discord:      a.discord,
			TotalReviews: a.total,
			Recent7d:     a.recent7d,
			Recent24h:    a.recent24,
			Models:       models,
			ActiveClaims: a.claims,
			Online:       a.online,
			StatusLabel:  statusLabel,
			StatusTone:   statusTone,
			Tier:         tier,
			TierTone:     tone,
			Unranked:     a.unranked,
		}
		if a.lastAt > 0 {
			ent.LastReviewAt = time.Unix(a.lastAt, 0)
		}
		if a.total > 0 {
			lb.Entries = append(lb.Entries, ent)
		} else {
			lb.OnDeck = append(lb.OnDeck, ent)
		}
	}
	sort.Slice(lb.Entries, func(i, j int) bool {
		if lb.Entries[i].Unranked != lb.Entries[j].Unranked {
			return !lb.Entries[i].Unranked
		}
		if lb.Entries[i].TotalReviews != lb.Entries[j].TotalReviews {
			return lb.Entries[i].TotalReviews > lb.Entries[j].TotalReviews
		}
		if lb.Entries[i].Recent7d != lb.Entries[j].Recent7d {
			return lb.Entries[i].Recent7d > lb.Entries[j].Recent7d
		}
		if !lb.Entries[i].LastReviewAt.Equal(lb.Entries[j].LastReviewAt) {
			return lb.Entries[i].LastReviewAt.After(lb.Entries[j].LastReviewAt)
		}
		return strings.ToLower(lb.Entries[i].Discord) < strings.ToLower(lb.Entries[j].Discord)
	})
	rank := 0
	for i := range lb.Entries {
		if lb.Entries[i].Unranked {
			lb.Entries[i].Rank = 0
			continue
		}
		rank++
		lb.Entries[i].Rank = rank
	}
	sort.Slice(lb.OnDeck, func(i, j int) bool {
		if lb.OnDeck[i].Online != lb.OnDeck[j].Online {
			return lb.OnDeck[i].Online
		}
		return strings.ToLower(lb.OnDeck[i].Discord) < strings.ToLower(lb.OnDeck[j].Discord)
	})
	return lb, nil
}
