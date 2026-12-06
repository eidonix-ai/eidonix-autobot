package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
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
// one on restart/resume so a resumed workflow never duplicates the job.
func (s *Store) OpenReviewJob(job ReviewJob) (*ReviewJob, error) {
	if job.LeaseMinutes <= 0 {
		job.LeaseMinutes = 20
	}
	ts := now()
	exp := job.ExpiresAt.Unix()
	if job.ExpiresAt.IsZero() {
		exp = ts + 6*3600
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO review_jobs
		(workspace_id, run_id, node_id, node_name, item_kind, item_number, head_sha, title,
		 instruction, goal, allowed_models, status, lease_minutes, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?)`,
		job.WorkspaceID, job.RunID, job.NodeID, job.NodeName, job.ItemKind, job.ItemNumber, job.HeadSHA, job.Title,
		job.Instruction, job.Goal, strings.TrimSpace(job.AllowedModels), job.LeaseMinutes, ts, exp)
	if err != nil {
		return nil, err
	}
	return s.ReviewJobFor(job.RunID, job.NodeID)
}

// ReviewJobFor returns the external-review job for one workflow run step, or ErrNotFound.
func (s *Store) ReviewJobFor(runID int64, nodeID string) (*ReviewJob, error) {
	return scanReviewJob(s.db.QueryRow(reviewJobSelect+` WHERE j.run_id = ? AND j.node_id = ?`, runID, nodeID))
}

// ReviewJobByID returns a single review job by ID, or ErrNotFound.
func (s *Store) ReviewJobByID(id int64) (*ReviewJob, error) {
	return scanReviewJob(s.db.QueryRow(reviewJobSelect+` WHERE j.id = ?`, id))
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
	_ = s.releaseExpiredReviewLeases(s.db, ts)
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
	rows, err := s.db.Query(reviewJobSelect+` WHERE `+strings.Join(where, " AND ")+` ORDER BY j.created_at ASC, j.id ASC LIMIT ?`, args...)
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
		} else {
			candidate = j
		}
	} else {
		qArgs := append(append([]any{}, wsArgs...), ts)
		rows, err := tx.Query(reviewJobSelect+` WHERE j.workspace_id IN `+inClause+` AND j.status = 'open' AND j.expires_at > ? ORDER BY j.created_at ASC, j.id ASC`, qArgs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			j, err := scanReviewJob(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if ModelAllowedForJob(j.AllowedModels, freshTok.ReviewerModel) {
				candidate = j
				break
			}
		}
		rows.Close()
		if candidate == nil {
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
	switch j.Status {
	case "cancelled":
		return nil, invalid("This review job was cancelled (the PR was updated, closed, or the run was stopped).")
	case "timed_out":
		return nil, invalid("This review job already timed out.")
	case "completed":
		return nil, invalid("This review job was already completed.")
	case "open":
		return nil, invalid("Claim this review job first with claim_review_job before submitting.")
	case "claimed":
		if j.ClaimedToken != tok.ID {
			return nil, invalid("This review job is currently claimed by another reviewer.")
		}
		claimID = strings.TrimSpace(claimID)
		if claimID != "" && j.ClaimID != "" && j.ClaimID != claimID {
			return nil, invalid("Claim ID mismatch: your lease on review job #%d was superseded by a newer claim.", jobID)
		}
		if j.LeaseExpires.Unix() > 0 && j.LeaseExpires.Unix() <= ts {
			_ = s.releaseExpiredReviewLeases(tx, ts)
			_ = tx.Commit()
			return nil, invalid("Your claim lease expired before submission; call claim_review_job again if it is still open.")
		}
	}

	// Guard against submitting an obsolete review after a newer commit was pushed to the PR.
	if j.ItemKind == "pr" && j.ItemNumber > 0 && j.HeadSHA != "" {
		var curSHA, curState string
		if err := tx.QueryRow(`SELECT head_sha, state FROM items WHERE workspace_id = ? AND number = ?`, j.WorkspaceID, j.ItemNumber).Scan(&curSHA, &curState); err == nil {
			if curState != "" && curState != "open" {
				_, _ = tx.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE id = ?`, ts, jobID)
				_ = tx.Commit()
				return nil, invalid("PR #%d is now %s; this review job has been cancelled.", j.ItemNumber, curState)
			}
			if curSHA != "" && !strings.EqualFold(curSHA, j.HeadSHA) {
				_, _ = tx.Exec(`UPDATE review_jobs SET status = 'cancelled', finished_at = ? WHERE id = ?`, ts, jobID)
				_ = tx.Commit()
				return nil, invalid("PR #%d moved to a newer commit (%s); this review for %s has been cancelled.", j.ItemNumber, shortSHA(curSHA), shortSHA(j.HeadSHA))
			}
		}
	}

	submittedDiscord := ""
	if tok.CreditPublic {
		submittedDiscord = tok.ReviewerDiscord
	}
	res, err := tx.Exec(`UPDATE review_jobs
		SET status = 'completed', submitted_by = ?, submitted_discord = ?, submitted_model = ?,
		    summary = ?, report = ?, finished_at = ?
		WHERE id = ? AND status = 'claimed' AND claimed_token = ? AND (? = '' OR claim_id = ?)`,
		tok.UserID, submittedDiscord, tok.ReviewerModel, summary, report, ts, jobID, tok.ID, claimID, claimID)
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
	_ = s.releaseExpiredReviewLeases(s.db, ts)
	rows, err := s.db.Query(`SELECT claimed_token, COUNT(*) FROM review_jobs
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
