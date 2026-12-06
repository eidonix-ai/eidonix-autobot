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
			"description": "List external review jobs in your authorized workspace (defaults to open jobs). Useful for checking queue depth before claiming.",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Optional workspace name (owner/repo); reviewer tokens automatically default to their bound workspace"),
				"status":    strProp("Status filter: open (default), active, claimed, completed, timed_out, cancelled, or all"),
				"limit":     intProp("Max jobs to return (default 50, max 100)"),
			}),
		},
		{
			"name":        "claim_review_job",
			"description": "Atomically claim the next open external review job (or a specific job_id) matching your token's agreed model, returning the full self-contained review packet (instruction, goal, charter, touched files, diff, and lease expiry).",
			"inputSchema": schema(map[string]any{
				"job_id":        intProp("Optional specific review job ID to claim; omit to claim the oldest eligible open job"),
				"lease_minutes": intProp("Optional lease duration in minutes (5..120; defaults to the block's configured lease)"),
			}),
		},
		{
			"name":        "heartbeat_review_job",
			"description": "Extend the claim lease on a review job you currently hold if your review needs more time.",
			"inputSchema": schema(map[string]any{
				"job_id":         intProp("Review job ID currently claimed by this token"),
				"extend_minutes": intProp("Minutes to extend the lease from now (5..120, default 20)"),
			}, "job_id"),
		},
		{
			"name":        "submit_review_job",
			"description": "Submit your completed markdown review report and concise summary for a claimed review job, immediately resuming the Autobot workflow.",
			"inputSchema": schema(map[string]any{
				"job_id":  intProp("Review job ID currently claimed by this token"),
				"report":  strProp("Full markdown review report following the job's instruction and goal"),
				"summary": strProp("Optional concise executive summary (auto-derived from report if omitted)"),
				"model":   strProp("Optional model confirmation; if provided, must match your token's agreed model"),
			}, "job_id", "report"),
		},
		{
			"name":        "release_review_job",
			"description": "Release a review job you currently hold back to the open queue so another reviewer can claim it.",
			"inputSchema": schema(map[string]any{
				"job_id": intProp("Review job ID currently claimed by this token"),
			}, "job_id"),
		},
	}
}

func (s *Server) mcpReviewerWorkspace(auth *mcpAuth) (*store.Workspace, error) {
	if auth.tok.WorkspaceID <= 0 {
		return nil, errors.New("this reviewer token is not bound to a workspace")
	}
	ws, err := s.st.WorkspaceByID(auth.tok.WorkspaceID)
	if err != nil {
		return nil, fmt.Errorf("workspace for reviewer token not found: %w", err)
	}
	if !auth.user.IsAdmin {
		allowed, err := s.st.Workspaces(auth.user)
		if err != nil {
			return nil, err
		}
		ok := false
		for _, w := range allowed {
			if w.ID == ws.ID {
				ok = true
				break
			}
		}
		if !ok {
			return nil, fmt.Errorf("token issuer no longer has access to workspace %q", ws.Name)
		}
	}
	return ws, nil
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
	var ws *store.Workspace
	var err error
	if auth.tok.IsReviewer() {
		ws, err = s.mcpReviewerWorkspace(auth)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(args.Workspace) != "" && !strings.EqualFold(strings.TrimSpace(args.Workspace), ws.Name) {
			return nil, fmt.Errorf("this reviewer token is locked to workspace %q", ws.Name)
		}
	} else {
		ws, err = s.mcpWorkspace(auth, args.Workspace)
		if err != nil {
			return nil, err
		}
	}
	jobs, err := s.st.ListReviewJobs(ws.ID, args.Status, args.Limit)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		row := map[string]any{
			"job_id":         j.ID,
			"workspace":      ws.Name,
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
	res := map[string]any{
		"workspace": ws.Name,
		"count":     len(items),
		"jobs":      items,
	}
	if auth.tok.IsReviewer() {
		res["reviewer_discord"] = auth.tok.ReviewerDiscord
		res["agreed_model"] = auth.tok.ReviewerModel
	}
	return res, nil
}

func (s *Server) mcpClaimReviewJob(ctx context.Context, auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID        int64 `json:"job_id"`
		LeaseMinutes int   `json:"lease_minutes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	ws, err := s.mcpReviewerWorkspace(auth)
	if err != nil {
		return nil, err
	}
	job, err := s.st.ClaimReviewJob(ws.ID, args.JobID, auth.tok, args.LeaseMinutes)
	if errors.Is(err, store.ErrNotFound) {
		return map[string]any{
			"claimed":          false,
			"workspace":        ws.Name,
			"reviewer_discord": auth.tok.ReviewerDiscord,
			"agreed_model":     auth.tok.ReviewerModel,
			"message":          "No open review jobs are currently available for your workspace and agreed model.",
		}, nil
	}
	if err != nil {
		return nil, err
	}
	pkt := s.buildReviewJobPacket(ctx, ws, job)
	pkt["claimed"] = true
	return pkt, nil
}

func (s *Server) mcpHeartbeatReviewJob(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID         int64 `json:"job_id"`
		ExtendMinutes int   `json:"extend_minutes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args.JobID <= 0 {
		return nil, errors.New("job_id is required")
	}
	if _, err := s.mcpReviewerWorkspace(auth); err != nil {
		return nil, err
	}
	job, err := s.st.HeartbeatReviewJob(args.JobID, auth.tok, args.ExtendMinutes)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"job_id":           job.ID,
		"status":           job.Status,
		"lease_expires_at": job.LeaseExpires.UTC().Format(time.RFC3339),
		"job_expires_at":   job.ExpiresAt.UTC().Format(time.RFC3339),
	}, nil
}

func (s *Server) mcpSubmitReviewJob(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID   int64  `json:"job_id"`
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
	ws, err := s.mcpReviewerWorkspace(auth)
	if err != nil {
		return nil, err
	}
	job, err := s.st.SubmitReviewJob(args.JobID, auth.tok, args.Summary, args.Report, args.Model)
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
		JobID int64 `json:"job_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args.JobID <= 0 {
		return nil, errors.New("job_id is required")
	}
	if _, err := s.mcpReviewerWorkspace(auth); err != nil {
		return nil, err
	}
	job, err := s.st.ReleaseReviewJob(args.JobID, auth.tok)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"released": true,
		"job_id":   job.ID,
		"status":   job.Status,
	}, nil
}
