package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
)

func mcpReviewerToolDefinitions() []map[string]any {
	strProp := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	intProp := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	schema := func(props map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}

	return []map[string]any{
		{
			"name":        "list_review_jobs",
			"description": "List external review jobs across your authorized workspace(s) (defaults to open jobs). Useful for checking queue depth before claiming.",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Optional workspace filter (owner/repo); omit to inspect all workspaces authorized for this token"),
				"status":    strProp("Status filter: open (default), active, claimed, completed, timed_out, cancelled, or all"),
				"limit":     intProp("Max jobs to return (default 50, max 100)"),
			}),
		},
		{
			"name":        "claim_review_job",
			"description": "Atomically claim the next open external review job (or a specific job_id) across your authorized workspace(s) matching your token's agreed model, returning the full self-contained review packet (instruction, goal, charter, touched files, diff, and lease expiry).",
			"inputSchema": schema(map[string]any{
				"workspace":     strProp("Optional workspace filter (owner/repo); omit to claim the oldest eligible open job across all authorized workspaces"),
				"job_id":        intProp("Optional specific review job ID to claim; omit to claim the oldest eligible open job"),
				"lease_minutes": intProp("Optional lease duration in minutes (5..120; defaults to the block's configured lease)"),
			}),
		},
		{
			"name":        "heartbeat_review_job",
			"description": "Extend the claim lease on a review job you currently hold if your review needs more time.",
			"inputSchema": schema(map[string]any{
				"job_id":         intProp("Review job ID currently claimed by this token"),
				"claim_id":       strProp("Claim ID returned by claim_review_job (strongly recommended when multiple slots share one token)"),
				"extend_minutes": intProp("Minutes to extend the lease from now (5..120, default 20)"),
			}, "job_id"),
		},
		{
			"name":        "submit_review_job",
			"description": "Submit your completed markdown review report and concise summary for a claimed review job, immediately resuming the Autobot workflow.",
			"inputSchema": schema(map[string]any{
				"job_id":   intProp("Review job ID currently claimed by this token"),
				"claim_id": strProp("Claim ID returned by claim_review_job"),
				"report":   strProp("Full markdown review report following the job's instruction and goal"),
				"summary":  strProp("Optional concise executive summary (auto-derived from report if omitted)"),
				"model":    strProp("Optional model confirmation; if provided, must match your token's agreed model"),
			}, "job_id", "report"),
		},
		{
			"name":        "release_review_job",
			"description": "Release a specific review job you currently hold back to the open queue so another reviewer can claim it.",
			"inputSchema": schema(map[string]any{
				"job_id":   intProp("Review job ID currently claimed by this token"),
				"claim_id": strProp("Claim ID returned by claim_review_job"),
			}, "job_id"),
		},
		{
			"name":        "report_worker_status",
			"description": "Report this reviewer worker's live availability, short/weekly quota percentages, and reset timestamps to Autobot's web UI. Reporting exhausted or cooldown blocks NEW claims until the reset deadline without disturbing other in-flight slots.",
			"inputSchema": schema(map[string]any{
				"state":           strProp("Current worker state: ready, busy, exhausted, or cooldown"),
				"short_pct":       intProp("Optional remaining quota percentage (0..100, or -1 for unknown) in the short/5-hour window"),
				"short_reset_at":  strProp("Optional RFC3339 timestamp when the short/5-hour window resets (e.g. 2026-12-07T00:18:24Z)"),
				"weekly_pct":      intProp("Optional remaining quota percentage (0..100, or -1 for unknown) in the weekly window"),
				"weekly_reset_at": strProp("Optional RFC3339 timestamp when the weekly window resets"),
				"cooldown_until":  strProp("Optional explicit RFC3339 deadline for exhausted/cooldown state"),
				"clear_cooldown":  map[string]any{"type": "boolean", "description": "Set true to explicitly clear an active cooldown when returning to ready"},
				"note":            strProp("Optional short status note shown in the Autobot web UI (up to 200 chars)"),
			}, "state"),
		},
	}
}

// mcpReviewerWorkspaces returns all workspaces a reviewer-scoped token may access: either its
// single pinned workspace or all workspaces the token's issuing user has access to.
func (s *Server) mcpReviewerWorkspaces(auth *mcpAuth, filterName string) ([]store.Workspace, error) {
	allowed, err := s.st.Workspaces(auth.user)
	if err != nil {
		return nil, err
	}
	var out []store.Workspace
	filter := strings.TrimSpace(filterName)
	for _, w := range allowed {
		if !auth.tok.AllowsWorkspace(w.ID) {
			continue
		}
		if filter != "" && !strings.EqualFold(w.Name, filter) {
			continue
		}
		out = append(out, w)
	}
	if len(out) == 0 {
		if filter != "" {
			return nil, fmt.Errorf("this reviewer token is not authorized for workspace %q", filter)
		}
		return nil, errors.New("this reviewer token has no accessible workspaces")
	}
	return out, nil
}

func workspaceIDsOf(wss []store.Workspace) ([]int64, map[int64]*store.Workspace) {
	ids := make([]int64, 0, len(wss))
	byID := make(map[int64]*store.Workspace, len(wss))
	for i := range wss {
		ids = append(ids, wss[i].ID)
		byID[wss[i].ID] = &wss[i]
	}
	return ids, byID
}

func (s *Server) mcpListReviewJobs(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Workspace string `json:"workspace"`
		Status    string `json:"status"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	var (
		wss  []store.Workspace
		err  error
		wsID []int64
	)
	if auth.tok.IsReviewer() {
		wss, err = s.mcpReviewerWorkspaces(auth, args.Workspace)
		if err != nil {
			return nil, err
		}
		wsID, _ = workspaceIDsOf(wss)
	} else {
		ws, werr := s.mcpWorkspace(auth, args.Workspace)
		if werr != nil {
			return nil, werr
		}
		wss = []store.Workspace{*ws}
		wsID = []int64{ws.ID}
	}
	jobs, err := s.st.ListReviewJobsForWorkspaces(wsID, args.Status, args.Limit)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		row := map[string]any{
			"job_id":         j.ID,
			"workspace":      j.WorkspaceName,
			"node_name":      j.NodeName,
			"item_kind":      j.ItemKind,
			"item_number":    j.ItemNumber,
			"head_sha":       j.HeadSHA,
			"title":          j.Title,
			"status":         j.Status,
			"allowed_models": j.AllowedModels,
			"lease_minutes":  j.LeaseMinutes,
			"created_at":     j.CreatedAt.UTC().Format(time.RFC3339),
			"expires_at":     j.ExpiresAt.UTC().Format(time.RFC3339),
		}
		if auth.tok.IsReviewer() {
			row["eligible_for_my_model"] = store.ModelAllowedForJob(j.AllowedModels, auth.tok.ReviewerModel)
		}
		if j.Status == "claimed" {
			row["claimed_by_discord"] = j.ClaimedDiscord
			row["claimed_model"] = j.ClaimedModel
			row["lease_expires_at"] = j.LeaseExpires.UTC().Format(time.RFC3339)
		}
		if j.Status == "completed" {
			row["submitted_by_discord"] = j.SubmittedDiscord
			row["submitted_model"] = j.SubmittedModel
			row["finished_at"] = j.FinishedAt.UTC().Format(time.RFC3339)
		}
		items = append(items, row)
	}
	wsNames := make([]string, len(wss))
	for i, w := range wss {
		wsNames[i] = w.Name
	}
	res := map[string]any{
		"workspaces": wsNames,
		"count":      len(items),
		"jobs":       items,
	}
	if len(wsNames) == 1 {
		res["workspace"] = wsNames[0]
	}
	if auth.tok.IsReviewer() {
		res["reviewer_discord"] = auth.tok.ReviewerDiscord
		res["agreed_model"] = auth.tok.ReviewerModel
	}
	return res, nil
}

func (s *Server) mcpClaimReviewJob(ctx context.Context, auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Workspace    string `json:"workspace"`
		JobID        int64  `json:"job_id"`
		LeaseMinutes int    `json:"lease_minutes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	wss, err := s.mcpReviewerWorkspaces(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	ids, byID := workspaceIDsOf(wss)
	wsNames := make([]string, len(wss))
	for i, w := range wss {
		wsNames[i] = w.Name
	}
	job, err := s.st.ClaimReviewJobInWorkspaces(ids, args.JobID, auth.tok, args.LeaseMinutes)
	if errors.Is(err, store.ErrNotFound) {
		if args.JobID > 0 {
			return nil, fmt.Errorf("review job #%d was not found in your authorized workspaces", args.JobID)
		}
		return map[string]any{
			"claimed":          false,
			"workspaces":       wsNames,
			"reviewer_discord": auth.tok.ReviewerDiscord,
			"agreed_model":     auth.tok.ReviewerModel,
			"message":          "No open review jobs are currently available across your authorized workspaces for your agreed model.",
		}, nil
	}
	if err != nil {
		return nil, err
	}
	ws := byID[job.WorkspaceID]
	if ws == nil {
		if ws, err = s.st.WorkspaceByID(job.WorkspaceID); err != nil {
			return nil, err
		}
	}
	pkt := s.buildReviewJobPacket(ctx, ws, job)
	pkt["claimed"] = true
	return pkt, nil
}

func (s *Server) mcpHeartbeatReviewJob(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID         int64  `json:"job_id"`
		ClaimID       string `json:"claim_id"`
		ExtendMinutes int    `json:"extend_minutes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args.JobID <= 0 {
		return nil, errors.New("job_id is required")
	}
	wss, err := s.mcpReviewerWorkspaces(auth, "")
	if err != nil {
		return nil, err
	}
	_, byID := workspaceIDsOf(wss)
	existing, err := s.st.ReviewJobByID(args.JobID)
	if err != nil {
		return nil, err
	}
	if byID[existing.WorkspaceID] == nil {
		return nil, errors.New("this reviewer token is not authorized for that review job's workspace")
	}
	job, err := s.st.HeartbeatReviewJob(args.JobID, args.ClaimID, auth.tok, args.ExtendMinutes)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"job_id":           job.ID,
		"claim_id":         job.ClaimID,
		"workspace":        job.WorkspaceName,
		"status":           job.Status,
		"lease_expires_at": job.LeaseExpires.UTC().Format(time.RFC3339),
		"job_expires_at":   job.ExpiresAt.UTC().Format(time.RFC3339),
	}, nil
}

func (s *Server) mcpSubmitReviewJob(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID   int64  `json:"job_id"`
		ClaimID string `json:"claim_id"`
		Report  string `json:"report"`
		Summary string `json:"summary"`
		Model   string `json:"model"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args.JobID <= 0 {
		return nil, errors.New("job_id is required")
	}
	wss, err := s.mcpReviewerWorkspaces(auth, "")
	if err != nil {
		return nil, err
	}
	_, byID := workspaceIDsOf(wss)
	existing, err := s.st.ReviewJobByID(args.JobID)
	if err != nil {
		return nil, err
	}
	ws := byID[existing.WorkspaceID]
	if ws == nil {
		return nil, errors.New("this reviewer token is not authorized for that review job's workspace")
	}
	job, err := s.st.SubmitReviewJob(args.JobID, args.ClaimID, auth.tok, args.Summary, args.Report, args.Model)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"submitted":        true,
		"job_id":           job.ID,
		"workspace":        ws.Name,
		"item_number":      job.ItemNumber,
		"head_sha":         job.HeadSHA,
		"reviewer_discord": job.SubmittedDiscord,
		"model":            job.SubmittedModel,
		"message":          fmt.Sprintf("Review submitted for %s #%d. Autobot is resuming the workflow.", ws.Name, job.ItemNumber),
	}, nil
}

func (s *Server) mcpReleaseReviewJob(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID   int64  `json:"job_id"`
		ClaimID string `json:"claim_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args.JobID <= 0 {
		return nil, errors.New("job_id is required to release a specific claimed review job")
	}
	wss, err := s.mcpReviewerWorkspaces(auth, "")
	if err != nil {
		return nil, err
	}
	_, byID := workspaceIDsOf(wss)
	existing, err := s.st.ReviewJobByID(args.JobID)
	if err != nil {
		return nil, err
	}
	if byID[existing.WorkspaceID] == nil {
		return nil, errors.New("this reviewer token is not authorized for that review job's workspace")
	}
	job, err := s.st.ReleaseReviewJob(args.JobID, args.ClaimID, auth.tok)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"released":  true,
		"job_id":    job.ID,
		"workspace": job.WorkspaceName,
		"status":    job.Status,
	}, nil
}

func (s *Server) mcpReportWorkerStatus(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		State         string `json:"state"`
		ShortPct      *int   `json:"short_pct"`
		ShortResetAt  string `json:"short_reset_at"`
		WeeklyPct     *int   `json:"weekly_pct"`
		WeeklyResetAt string `json:"weekly_reset_at"`
		CooldownUntil string `json:"cooldown_until"`
		ClearCooldown bool   `json:"clear_cooldown"`
		Note          string `json:"note"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	upd := store.ReviewerStatusUpdate{
		State:         args.State,
		ShortPct:      args.ShortPct,
		WeeklyPct:     args.WeeklyPct,
		ClearCooldown: args.ClearCooldown,
		Note:          args.Note,
	}
	parseTS := func(raw string) (*time.Time, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, nil
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, fmt.Errorf("invalid RFC3339 timestamp %q", raw)
		}
		if t.Unix() <= 0 {
			zero := time.Time{}
			return &zero, nil
		}
		return &t, nil
	}
	if ts, err := parseTS(args.ShortResetAt); err != nil {
		return nil, err
	} else if ts != nil {
		upd.ShortReset = ts
	}
	if ts, err := parseTS(args.WeeklyResetAt); err != nil {
		return nil, err
	} else if ts != nil {
		upd.WeeklyReset = ts
	}
	if ts, err := parseTS(args.CooldownUntil); err != nil {
		return nil, err
	} else if ts != nil {
		upd.CooldownUntil = ts
	}
	tok, err := s.st.UpdateReviewerStatus(auth.tok.ID, upd)
	if err != nil {
		return nil, err
	}
	res := map[string]any{
		"recorded":         true,
		"state":            tok.WorkerState,
		"reviewer_discord": tok.ReviewerDiscord,
		"agreed_model":     tok.ReviewerModel,
		"short_pct":        tok.QuotaShortPct,
		"weekly_pct":       tok.QuotaWeeklyPct,
	}
	if !tok.CooldownUntil.IsZero() {
		res["cooldown_until"] = tok.CooldownUntil.UTC().Format(time.RFC3339)
	}
	return res, nil
}
