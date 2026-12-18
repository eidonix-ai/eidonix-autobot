package web

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func mcpToolDefinitions() []map[string]any {
	strProp := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	intProp := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	boolProp := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
	schema := func(props map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}

	return []map[string]any{
		{
			"name":        "list_workspaces",
			"description": "List workspaces accessible with this API token, including live status and workflow versions.",
			"inputSchema": schema(map[string]any{}),
		},
		{
			"name":        "get_workspace",
			"description": "Get workspace overview: charter, available models (pooled and pinned), machines, opt-out tag, max_runs, maintenance mode, and workflow summaries.",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Workspace name (owner/repo)"),
			}, "workspace"),
		},
		{
			"name":        "get_workflow",
			"description": "Get a compact summary of a workflow graph (version, live flag, defaults, nodes metadata without long prompt bodies, links, validation problems). Pass snapshot_id to inspect a draft snapshot instead of the active canvas.",
			"inputSchema": schema(map[string]any{
				"workspace":   strProp("Workspace name (owner/repo)"),
				"kind":        strProp("Workflow kind: pr, issue, discord, or lfa:<page_id> (default: pr)"),
				"snapshot_id": intProp("Optional Workflow Library snapshot ID to inspect instead of the active canvas"),
			}, "workspace"),
		},
		{
			"name":        "get_node",
			"description": "Get full settings and prompts for one node, plus its exact valid upstream {tags} and incoming/outgoing links.",
			"inputSchema": schema(map[string]any{
				"workspace":   strProp("Workspace name (owner/repo)"),
				"kind":        strProp("Workflow kind (default: pr)"),
				"node_id":     strProp("Node ID"),
				"snapshot_id": intProp("Optional draft snapshot ID"),
			}, "workspace", "node_id"),
		},
		{
			"name":        "list_runs",
			"description": "List recent workflow runs (status, kind, event_node, PR/issue number, dry_run, snapshot_id, duration).",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Workspace name (owner/repo)"),
				"kind":      strProp("Optional workflow kind filter: pr, issue, discord"),
				"item":      intProp("Optional PR or issue number to filter by"),
				"dry_run":   boolProp("Optional filter: true = dry runs only, false = non-dry runs only"),
				"limit":     intProp("Max runs to return (default 20, max 100)"),
			}, "workspace"),
		},
		{
			"name":        "get_run",
			"description": "Get full step-by-step execution trace for one workflow run (ports, outputs, errors, agent run IDs, models, and internal provider attribution). Optionally wait up to 120s for a running run to finish, and optionally pass compare_run_id for a side-by-side A/B comparison against a prior baseline run.",
			"inputSchema": schema(map[string]any{
				"workspace":      strProp("Workspace name (owner/repo)"),
				"run_id":         intProp("Workflow run ID"),
				"wait_seconds":   intProp("Optional seconds to wait (0..120) for a running/queued run to complete before returning"),
				"compare_run_id": intProp("Optional prior baseline workflow run ID for side-by-side A/B step comparison"),
			}, "workspace", "run_id"),
		},
		{
			"name":        "get_agent_run",
			"description": "Inspect one agent run: model, internal provider attribution, status, plan, summary, report, sub-agent summaries, scratchpad notes, and paginated research/writer transcript turns.",
			"inputSchema": schema(map[string]any{
				"workspace":                 strProp("Workspace name (owner/repo)"),
				"agent_run_id":              intProp("Agent run ID"),
				"include_scratchpad":        boolProp("Include full scratchpad note bodies instead of just the index (default false)"),
				"include_transcript":        boolProp("Include research conversation messages (default false)"),
				"include_writer_transcript": boolProp("Include closing report-writer conversation messages if present (default false)"),
				"from_turn":                 intProp("Starting message index when include_transcript=true (default 0)"),
				"limit":                     intProp("Max messages to return (default 20, max 100)"),
			}, "workspace", "agent_run_id"),
		},
		{
			"name":        "get_case",
			"description": "Read a PR/issue case file and saved output tags (or a dry-run case file via dry_run_id).",
			"inputSchema": schema(map[string]any{
				"workspace":  strProp("Workspace name (owner/repo)"),
				"item":       intProp("PR or issue number (omit if using dry_run_id)"),
				"dry_run_id": intProp("Dry-run workflow run ID to inspect its isolated case file"),
			}, "workspace"),
		},
		{
			"name":        "manage_drafts",
			"description": "List, create (cloned from current canvas), semantically diff vs current canvas, delete, or promote (live-scoped tokens only) draft workflow snapshots in the Workflow Library.",
			"inputSchema": schema(map[string]any{
				"workspace":   strProp("Workspace name (owner/repo)"),
				"kind":        strProp("Workflow kind (default: pr)"),
				"action":      strProp("One of: list, create, diff, delete, promote"),
				"snapshot_id": intProp("Snapshot ID (required for diff, delete, promote)"),
				"name":        strProp("Snapshot name (required for create, e.g. 'draft: tighten merge risk')"),
				"description": strProp("Optional description (for create)"),
			}, "workspace", "action"),
		},
		{
			"name":        "edit_workflow",
			"description": "Apply an atomic batch of validated edits (update_node, add_node, delete_node, add_link, remove_link, set_defaults) to a draft snapshot (snapshot_id) or to a non-live canvas. Live workflows require editing a draft snapshot unless using a live-scoped token. Set dry_check=true to preview the semantic diff and validation without saving.",
			"inputSchema": schema(map[string]any{
				"workspace":    strProp("Workspace name (owner/repo)"),
				"kind":         strProp("Workflow kind (default: pr)"),
				"snapshot_id":  intProp("Draft snapshot ID to edit (recommended whenever the workflow is live)"),
				"base_version": intProp("Current canvas version for optimistic concurrency when snapshot_id is omitted"),
				"dry_check":    boolProp("Validate and return semantic diff without saving (default false)"),
				"description":  strProp("Optional updated description for the draft snapshot"),
				"ops": map[string]any{
					"type":        "array",
					"description": "Ordered list of edit operations: update_node, add_node, delete_node, add_link, remove_link, set_defaults.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"op":       strProp("Operation: update_node | add_node | delete_node | add_link | remove_link | set_defaults"),
							"node_id":  strProp("Node ID (for update_node, delete_node, optional for add_node)"),
							"type":     strProp("Node type for add_node (agent, decision, classify, condition, junction, model_override, post, apply_labels, case_entry, approval, external_review, merge_queue, close_pr, ...)"),
							"name":     strProp("Node display name"),
							"x":        intProp("Optional X coordinate for add_node"),
							"y":        intProp("Optional Y coordinate for add_node"),
							"settings": map[string]any{"type": "object", "description": "Partial JSON settings to merge into the node's settings"},
							"from":     strProp("Source node ID for add_link/remove_link"),
							"out":      strProp("Source output port (default 'out')"),
							"to":       strProp("Target node ID for add_link/remove_link"),
							"in":       strProp("Target input port (default 'in')"),
							"agent":    strProp("Default Agent model ref for set_defaults ('0:<model>', '<provider>:<model>', or 'none' to clear)"),
							"super":    strProp("Super Agent model ref for set_defaults"),
							"decision": strProp("Decision model ref for set_defaults"),
						},
						"required": []string{"op"},
					},
				},
			}, "workspace", "ops"),
		},
		{
			"name":        "update_charter",
			"description": "Update the workspace project charter (creates a new charter revision; requires draft or live token scope).",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Workspace name (owner/repo)"),
				"body":      strProp("Full markdown body of the project charter"),
			}, "workspace", "body"),
		},
		{
			"name":        "test_step",
			"description": "Test a single Decision, Classify, Case Entry, Post (preview only), or Apply Labels (preview only) node with zero external writes. Pass from_run_id (or from_run_ids for a batch trial of up to 10 historical runs!) to automatically hydrate {input.report} and upstream step tags from real prior runs, and set compare_with_live=true with snapshot_id for instant side-by-side live vs draft A/B comparison!",
			"inputSchema": schema(map[string]any{
				"workspace":         strProp("Workspace name (owner/repo)"),
				"kind":              strProp("Workflow kind (default: pr)"),
				"node_id":           strProp("Node ID to test"),
				"snapshot_id":       intProp("Optional draft snapshot ID"),
				"item":              intProp("PR or issue number to load real context from (optional when from_run_id/from_run_ids is set)"),
				"from_run_id":       intProp("Optional prior workflow run ID to hydrate upstream outputs ({input.report}, {<tag>}) from"),
				"from_run_ids":      map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Optional list of up to 10 prior workflow run IDs for a batch step trial"},
				"compare_with_live": boolProp("When snapshot_id is set, also run the current active canvas's node on the same inputs for instant A/B comparison (default false)"),
				"tags":              map[string]any{"type": "object", "description": "Optional extra tag values overriding hydrated values"},
			}, "workspace", "node_id"),
		},
		{
			"name":        "start_dry_run",
			"description": "Start an isolated workflow dry run on a real PR or issue (never posts to GitHub/Discord or modifies labels/case files). Pass snapshot_id to dry-run a draft snapshot, source_run_id to replay an existing prior run's exact item/kind/event for A/B comparison, and optional wait_seconds (0..120) to wait for completion.",
			"inputSchema": schema(map[string]any{
				"workspace":     strProp("Workspace name (owner/repo)"),
				"kind":          strProp("Workflow kind: pr or issue (default: pr; inherited from source_run_id when set)"),
				"event_node":    strProp("Event node ID to start from (defaults to source_run_id's event node or the first matching event block)"),
				"item":          intProp("PR or issue number (optional if source_run_id is provided)"),
				"source_run_id": intProp("Optional prior workflow run ID to replay with the same item, kind, and event node for A/B comparison"),
				"snapshot_id":   intProp("Optional draft snapshot ID to dry-run instead of the active canvas"),
				"wait_seconds":  intProp("Optional seconds to wait (0..120) for the dry run to finish before returning"),
			}, "workspace"),
		},
		{
			"name":        "list_review_jobs",
			"description": "List queued, claimed, or completed external review jobs for a workspace.",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Workspace name (owner/repo)"),
				"status":    strProp("Status filter: open (default), active, claimed, completed, timed_out, cancelled, or all"),
				"limit":     intProp("Max jobs to return (default 50, max 100)"),
			}, "workspace"),
		},
		{
			"name":        "stop_run",
			"description": "Stop a queued or running workflow run in a workspace (requires a live-scoped token). Cancels active steps, open approvals, and open/claimed review jobs cleanly and releases the concurrency slot.",
			"inputSchema": schema(map[string]any{
				"workspace": strProp("Workspace name (owner/repo)"),
				"run_id":    intProp("Workflow run ID to stop"),
			}, "workspace", "run_id"),
		},
	}
}

func (s *Server) callMCPTool(ctx context.Context, auth *mcpAuth, name string, rawArgs json.RawMessage) (any, error) {
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	if auth.tok.IsReviewer() {
		switch name {
		case "list_review_jobs":
			return s.mcpListReviewJobs(auth, rawArgs)
		case "claim_review_job":
			return s.mcpClaimReviewJob(ctx, auth, rawArgs)
		case "heartbeat_review_job":
			return s.mcpHeartbeatReviewJob(auth, rawArgs)
		case "submit_review_job":
			return s.mcpSubmitReviewJob(auth, rawArgs)
		case "release_review_job":
			return s.mcpReleaseReviewJob(auth, rawArgs)
		case "report_worker_status":
			return s.mcpReportWorkerStatus(auth, rawArgs)
		case "read_review_file":
			return s.mcpReadReviewFile(ctx, auth, rawArgs)
		case "search_review_code":
			return s.mcpSearchReviewCode(ctx, auth, rawArgs)
		case "list_review_files":
			return s.mcpListReviewFiles(ctx, auth, rawArgs)
		default:
			return nil, fmt.Errorf("reviewer-scoped tokens may only call review-worker tools (list_review_jobs, claim_review_job, heartbeat_review_job, submit_review_job, release_review_job, report_worker_status, read_review_file, search_review_code, list_review_files); %q is not permitted", name)
		}
	}
	switch name {
	case "list_workspaces":
		return s.mcpListWorkspaces(auth)
	case "get_workspace":
		return s.mcpGetWorkspace(auth, rawArgs)
	case "get_workflow":
		return s.mcpGetWorkflow(auth, rawArgs)
	case "get_node":
		return s.mcpGetNode(auth, rawArgs)
	case "list_runs":
		return s.mcpListRuns(auth, rawArgs)
	case "get_run":
		return s.mcpGetRun(ctx, auth, rawArgs)
	case "get_agent_run":
		return s.mcpGetAgentRun(auth, rawArgs)
	case "get_case":
		return s.mcpGetCase(auth, rawArgs)
	case "list_review_jobs":
		return s.mcpListReviewJobs(auth, rawArgs)
	case "claim_review_job", "heartbeat_review_job", "submit_review_job", "release_review_job", "report_worker_status":
		return nil, errors.New("claiming, submitting, and reporting external review worker status requires a reviewer-scoped MCP token bound to a Discord username and agreed model")
	case "manage_drafts":
		return s.mcpManageDrafts(auth, rawArgs)
	case "edit_workflow":
		return s.mcpEditWorkflow(auth, rawArgs)
	case "update_charter":
		return s.mcpUpdateCharter(auth, rawArgs)
	case "test_step":
		return s.mcpTestStep(ctx, auth, rawArgs)
	case "start_dry_run":
		return s.mcpStartDryRun(ctx, auth, rawArgs)
	case "stop_run":
		return s.mcpStopRun(auth, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func defaultKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return workflow.PR
	}
	return kind
}

func (s *Server) mcpLoadGraph(ws *store.Workspace, kind string, snapshotID int64) (*store.StoredWorkflow, *store.WorkflowSnapshot, workflow.Graph, error) {
	stored, g, err := s.loadWorkflow(ws, kind)
	if err != nil {
		return nil, nil, workflow.Graph{}, err
	}
	if snapshotID <= 0 {
		return stored, nil, g, nil
	}
	sn, err := s.st.WorkflowSnapshotByID(ws.ID, snapshotID)
	if err != nil {
		return nil, nil, workflow.Graph{}, fmt.Errorf("snapshot #%d not found in %s", snapshotID, ws.Name)
	}
	if sn.Kind != workflow.BaseKind(kind) {
		return nil, nil, workflow.Graph{}, fmt.Errorf("snapshot #%d is for kind %q, not %q", snapshotID, sn.Kind, workflow.BaseKind(kind))
	}
	var sg workflow.Graph
	if err := json.Unmarshal([]byte(sn.Graph), &sg); err != nil {
		return nil, nil, workflow.Graph{}, fmt.Errorf("snapshot #%d has unreadable graph: %w", snapshotID, err)
	}
	return stored, sn, sg, nil
}

func (s *Server) mcpListWorkspaces(auth *mcpAuth) (any, error) {
	wss, err := s.st.Workspaces(auth.user)
	if err != nil {
		return nil, err
	}
	type wfInfo struct {
		Kind    string `json:"kind"`
		Version int    `json:"version"`
		Live    bool   `json:"live"`
	}
	type wsItem struct {
		ID              int64    `json:"id"`
		Name            string   `json:"name"`
		MaintenanceMode bool     `json:"maintenance_mode"`
		MaxRuns         int      `json:"max_runs"`
		Workflows       []wfInfo `json:"workflows"`
	}
	var out []wsItem
	for _, ws := range wss {
		if !auth.tok.AllowsWorkspace(ws.ID) {
			continue
		}
		item := wsItem{
			ID:              ws.ID,
			Name:            ws.Name,
			MaintenanceMode: s.st.MaintenanceMode(ws.ID),
			MaxRuns:         s.st.MaxRuns(ws.ID),
		}
		for _, k := range []string{workflow.PR, workflow.Issue, workflow.Testing, workflow.Discord} {
			if w, err := s.st.Workflow(ws.ID, k); err == nil {
				item.Workflows = append(item.Workflows, wfInfo{Kind: k, Version: w.Version, Live: w.Live})
			}
		}
		out = append(out, item)
	}
	return map[string]any{
		"user":       auth.user.Username,
		"token_name": auth.tok.Name,
		"scope":      auth.tok.Scope,
		"workspaces": out,
	}, nil
}

func (s *Server) mcpGetWorkspace(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace string `json:"workspace"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	charterBody := ""
	charterRev := 0
	if c, err := s.st.Charter(ws.ID, 0); err == nil {
		charterBody, charterRev = c.Body, c.Rev
	}
	avail, _ := s.st.AvailableModels(ws.ID)
	type modelInfo struct {
		Ref           string  `json:"ref"`
		Model         string  `json:"model"`
		ProviderID    int64   `json:"provider_id"`
		ProviderName  string  `json:"provider_name"`
		Owner         string  `json:"owner"`
		Use           string  `json:"use"`
		MaxConcurrent int     `json:"max_concurrent,omitempty"`
		HealthScore   int     `json:"health_score"`
		TokPerSec     float64 `json:"tok_per_sec,omitempty"`
		Degraded      bool    `json:"degraded,omitempty"`
	}
	var models []modelInfo
	pooledText := map[string]int{}
	pooledDec := map[string]int{}
	for _, a := range avail {
		if a.Text {
			pooledText[a.Model]++
		}
		if a.DecisionAPI != "" {
			pooledDec[a.Model]++
		}
		snap := s.pool.snapshot(a.ProviderID)
		hScore := 100
		var tps float64
		degraded := false
		if mh, ok := snap.ModelHealth[a.Model]; ok {
			hScore = mh.Score
			tps = mh.TokPerSec
			degraded = mh.Degraded
		}
		models = append(models, modelInfo{
			Ref:           modelValue(workflow.ModelRef{Provider: a.ProviderID, Model: a.Model}),
			Model:         a.Model,
			ProviderID:    a.ProviderID,
			ProviderName:  a.ProviderName,
			Owner:         a.Owner,
			Use:           a.Use(),
			MaxConcurrent: a.MaxConcurrent,
			HealthScore:   hScore,
			TokPerSec:     tps,
			Degraded:      degraded,
		})
	}
	type pooledInfo struct {
		Ref       string `json:"ref"`
		Model     string `json:"model"`
		TextCount int    `json:"text_providers"`
		DecCount  int    `json:"decision_providers"`
	}
	allNames := map[string]bool{}
	for m := range pooledText {
		allNames[m] = true
	}
	for m := range pooledDec {
		allNames[m] = true
	}
	var pooledOrder []string
	for m := range allNames {
		pooledOrder = append(pooledOrder, m)
	}
	slices.Sort(pooledOrder)
	var pooled []pooledInfo
	for _, m := range pooledOrder {
		pooled = append(pooled, pooledInfo{
			Ref:       "0:" + m,
			Model:     m,
			TextCount: pooledText[m],
			DecCount:  pooledDec[m],
		})
	}

	machines, _ := s.st.Machines(ws.ID)
	type machInfo struct {
		ID      int64  `json:"id"`
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
		State   string `json:"state"`
		Notes   string `json:"notes,omitempty"`
	}
	var machList []machInfo
	for _, m := range machines {
		v, _ := s.machineView(ws, m)
		machList = append(machList, machInfo{ID: m.ID, Name: m.Name, Enabled: m.Enabled, State: v.State(), Notes: m.Notes})
	}

	wfs := map[string]any{}
	for _, k := range []string{workflow.PR, workflow.Issue, workflow.Discord} {
		if w, g, err := s.loadWorkflow(ws, k); err == nil {
			snaps, _ := s.st.WorkflowSnapshots(ws.ID, k)
			wfs[k] = map[string]any{
				"version":   w.Version,
				"live":      w.Live,
				"nodes":     len(g.Nodes),
				"links":     len(g.Links),
				"snapshots": len(snaps),
			}
		}
	}
	discordInfo := map[string]any{"attached": false}
	if botRec, err := s.st.WorkspaceDiscordBotRecord(ws.ID); err == nil && botRec != nil {
		discordInfo["attached"] = true
		discordInfo["bot_id"] = botRec.ID
		discordInfo["bot_name"] = botRec.Name
		if chs := s.discordChannelsForWorkspace(auth.r.Context(), ws); len(chs) > 0 {
			discordInfo["channels"] = chs
		}
	} else if b, _ := s.bot(ws); b != nil {
		discordInfo["attached"] = true
		if chs := s.discordChannelsForWorkspace(auth.r.Context(), ws); len(chs) > 0 {
			discordInfo["channels"] = chs
		}
	}

	return map[string]any{
		"id":               ws.ID,
		"name":             ws.Name,
		"opt_out_tag":      s.optOut(ws),
		"max_runs":         s.st.MaxRuns(ws.ID),
		"maintenance_mode": s.st.MaintenanceMode(ws.ID),
		"charter_rev":      charterRev,
		"charter":          charterBody,
		"pooled_models":    pooled,
		"models":           models,
		"machines":         machList,
		"discord":          discordInfo,
		"workflows":        wfs,
	}, nil
}

func (s *Server) mcpGetWorkflow(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace  string `json:"workspace"`
		Kind       string `json:"kind"`
		SnapshotID int64  `json:"snapshot_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := defaultKind(args.Kind)
	stored, sn, g, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
	if err != nil {
		return nil, err
	}
	outNames := g.OutputNames(kind)
	type nodeItem struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Name    string `json:"name"`
		Tag     string `json:"tag,omitempty"`
		Summary string `json:"summary,omitempty"`
		Trial   *bool  `json:"trial,omitempty"`
		Model   string `json:"model,omitempty"`
	}
	var nodes []nodeItem
	for _, n := range g.Nodes {
		it := nodeItem{
			ID:      n.ID,
			Type:    n.Type,
			Name:    g.NameOf(n),
			Tag:     outNames[n.ID],
			Summary: workflow.SummaryWithDefaults(n, kind, outNames[n.ID], s.optOut(ws), g.Defaults, s.modelLabel),
		}
		switch n.Type {
		case workflow.Post:
			if ps, err := workflow.SettingsOf(n, workflow.DefaultPostFor(kind)); err == nil {
				t := ps.Trial
				it.Trial = &t
			}
		case workflow.ApplyLabels:
			if al, err := workflow.SettingsOf(n, workflow.DefaultApplyLabels()); err == nil {
				t := al.Trial
				it.Trial = &t
			}
		case workflow.MergeQueue:
			if mq, err := workflow.SettingsOf(n, workflow.DefaultMergeQueue()); err == nil {
				t := mq.Trial
				it.Trial = &t
			}
		case workflow.ClosePR:
			if cp, err := workflow.SettingsOf(n, workflow.DefaultClosePR()); err == nil {
				t := cp.Trial
				it.Trial = &t
			}
		case workflow.OpenPR:
			if op, err := workflow.SettingsOf(n, workflow.DefaultOpenPR(kind)); err == nil {
				t := op.Trial
				it.Trial = &t
			}
		case workflow.Agent:
			if a, err := s.agentSettings(n, kind); err == nil {
				it.Model = s.modelLabel(a.WithDefaults(g.Defaults).Model)
			}
		case workflow.Decision:
			if d, err := workflow.DecisionSettingsOf(n, kind); err == nil {
				it.Model = s.modelLabel(d.WithDefaults(g.Defaults).Model)
			}
		case workflow.Classify:
			if c, err := workflow.SettingsOf(n, workflow.DefaultClassify(kind)); err == nil {
				it.Model = s.modelLabel(c.WithDefaults(g.Defaults).Model)
			}
		}
		nodes = append(nodes, it)
	}
	var problems []string
	if err := g.Check(kind); err != nil {
		problems = append(problems, err.Error())
	}
	if err := s.checkGraphModels(ws, g, kind); err != nil {
		problems = append(problems, err.Error())
	}

	out := map[string]any{
		"workspace": ws.Name,
		"kind":      kind,
		"version":   stored.Version,
		"live":      stored.Live,
		"defaults": map[string]string{
			"agent":    modelValueIfSet(g.Defaults.Agent),
			"super":    modelValueIfSet(g.Defaults.Super),
			"decision": modelValueIfSet(g.Defaults.Decision),
		},
		"nodes":    nodes,
		"links":    g.Links,
		"problems": problems,
	}
	if sn != nil {
		out["snapshot"] = map[string]any{
			"id":             sn.ID,
			"name":           sn.Name,
			"description":    sn.Description,
			"source_version": sn.SourceVersion,
			"review_url":     s.mcpSiteBase(auth.r) + ws.Path() + "/workflows/" + kind + "/library/" + strconv.FormatInt(sn.ID, 10),
		}
	}
	return out, nil
}

func modelValueIfSet(m workflow.ModelRef) string {
	if !m.Set() {
		return ""
	}
	return modelValue(m)
}

func (s *Server) mcpGetNode(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace  string `json:"workspace"`
		Kind       string `json:"kind"`
		NodeID     string `json:"node_id"`
		SnapshotID int64  `json:"snapshot_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := defaultKind(args.Kind)
	stored, sn, g, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
	if err != nil {
		return nil, err
	}
	var found *workflow.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == args.NodeID {
			found = &g.Nodes[i]
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("node %q not found in %s/%s", args.NodeID, ws.Name, kind)
	}
	var settings any
	if len(found.Settings) > 0 {
		_ = json.Unmarshal(found.Settings, &settings)
	}
	var incoming, outgoing []workflow.Link
	for _, lk := range g.Links {
		if lk.To == found.ID {
			incoming = append(incoming, lk)
		}
		if lk.From == found.ID {
			outgoing = append(outgoing, lk)
		}
	}
	var validTags []string
	for _, t := range workflow.Tags(kind) {
		validTags = append(validTags, t.Name)
	}
	for _, t := range workflow.OutputTagList(g.OutputTags(kind, found.ID)) {
		validTags = append(validTags, t.Name)
	}
	res := map[string]any{
		"workspace":  ws.Name,
		"kind":       kind,
		"version":    stored.Version,
		"id":         found.ID,
		"type":       found.Type,
		"name":       g.NameOf(*found),
		"tag":        g.OutputNames(kind)[found.ID],
		"x":          found.X,
		"y":          found.Y,
		"settings":   settings,
		"incoming":   incoming,
		"outgoing":   outgoing,
		"valid_tags": validTags,
	}
	if sn != nil {
		res["snapshot_id"] = sn.ID
	}
	return res, nil
}

func (s *Server) mcpListRuns(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace string `json:"workspace"`
		Kind      string `json:"kind"`
		Item      int    `json:"item"`
		DryRun    *bool  `json:"dry_run"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	fetchLimit := limit
	if args.Kind != "" || args.DryRun != nil {
		fetchLimit = 100
	}
	var runs []store.WorkflowRun
	if args.Item > 0 {
		runs, err = s.st.WorkflowRunsOfItem(ws.ID, args.Item, fetchLimit)
	} else {
		runs, err = s.st.WorkflowRuns(ws.ID, fetchLimit)
	}
	if err != nil {
		return nil, err
	}
	type runSummary struct {
		ID         int64  `json:"id"`
		Kind       string `json:"kind"`
		EventNode  string `json:"event_node"`
		Item       int    `json:"item"`
		Status     string `json:"status"`
		DryRun     bool   `json:"dry_run"`
		SnapshotID int64  `json:"snapshot_id,omitempty"`
		StartedBy  string `json:"started_by,omitempty"`
		StartedAt  string `json:"started_at"`
		Took       string `json:"took,omitempty"`
		URL        string `json:"url"`
	}
	base := s.mcpSiteBase(auth.r)
	out := make([]runSummary, 0, min(len(runs), limit))
	for _, r := range runs {
		if args.Kind != "" && r.Kind != args.Kind {
			continue
		}
		if args.DryRun != nil && r.DryRun != *args.DryRun {
			continue
		}
		it := runSummary{
			ID:         r.ID,
			Kind:       r.Kind,
			EventNode:  r.EventNode,
			Item:       r.Item,
			Status:     r.Status,
			DryRun:     r.DryRun,
			SnapshotID: parseSnapshotID(r.TriggerData),
			StartedBy:  r.StartedBy,
			StartedAt:  r.StartedAt.UTC().Format(time.RFC3339),
			URL:        base + ws.Path() + "/workflow-runs/" + strconv.FormatInt(r.ID, 10),
		}
		if !r.FinishedAt.IsZero() && !r.StartedAt.IsZero() {
			it.Took = r.FinishedAt.Sub(r.StartedAt).Round(time.Second).String()
		}
		out = append(out, it)
		if len(out) >= limit {
			break
		}
	}
	return map[string]any{"workspace": ws.Name, "runs": out}, nil
}

func parseSnapshotID(triggerData string) int64 {
	if strings.TrimSpace(triggerData) == "" {
		return 0
	}
	var m struct {
		SnapshotID int64 `json:"snapshot_id"`
	}
	_ = json.Unmarshal([]byte(triggerData), &m)
	return m.SnapshotID
}

// waitWorkflowRun polls runID until it leaves running/queued or waitSeconds elapses (capped at 120s).
func (s *Server) waitWorkflowRun(ctx context.Context, runID int64, waitSeconds int) (*store.WorkflowRun, error) {
	if waitSeconds > 120 {
		waitSeconds = 120
	}
	run, err := s.st.WorkflowRun(runID)
	if err != nil || waitSeconds <= 0 || (run.Status != "running" && run.Status != "queued") {
		return run, err
	}
	deadline := time.NewTimer(time.Duration(waitSeconds) * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return s.st.WorkflowRun(runID)
		case <-deadline.C:
			return s.st.WorkflowRun(runID)
		case <-tick.C:
			r, err := s.st.WorkflowRun(runID)
			if err != nil {
				return nil, err
			}
			if r.Status != "running" && r.Status != "queued" {
				return r, nil
			}
		}
	}
}

type mcpStepOut struct {
	NodeID        string `json:"node_id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Status        string `json:"status"`
	Port          string `json:"port,omitempty"`
	Took          string `json:"took,omitempty"`
	AgentRunID    int64  `json:"agent_run_id,omitempty"`
	Model         string `json:"model,omitempty"`
	ProviderID    int64  `json:"provider_id,omitempty"`
	ProviderName  string `json:"provider_name,omitempty"`
	ProviderOwner string `json:"provider_owner,omitempty"`
	Error         string `json:"error,omitempty"`
	Output        string `json:"output,omitempty"`
}

func (s *Server) buildMCPSteps(run *store.WorkflowRun) ([]mcpStepOut, error) {
	var g workflow.Graph
	_ = json.Unmarshal([]byte(run.Graph), &g)
	stepsMap, err := s.st.WorkflowSteps(run.ID)
	if err != nil {
		return nil, err
	}
	var steps []mcpStepOut
	for _, n := range g.Nodes {
		st := stepsMap[n.ID]
		out := st.Output
		if len(out) > 2000 {
			out = out[:2000] + "\n…(truncated; use get_agent_run or get_case for full text)"
		}
		so := mcpStepOut{
			NodeID:     n.ID,
			Name:       g.NameOf(n),
			Type:       n.Type,
			Status:     st.Status,
			Port:       st.Port,
			AgentRunID: st.AgentRun,
			Error:      st.Error,
			Output:     out,
		}
		if !st.FinishedAt.IsZero() && !st.StartedAt.IsZero() && st.Status != "skipped" {
			so.Took = st.FinishedAt.Sub(st.StartedAt).Round(time.Second).String()
		}
		if st.AgentRun != 0 {
			if ar, err := s.st.AgentRun(st.AgentRun); err == nil {
				so.Model = ar.Model
				so.ProviderID = ar.ProviderID
				so.ProviderName = ar.ProviderName
				so.ProviderOwner = ar.ProviderOwner
			}
		}
		steps = append(steps, so)
	}
	return steps, nil
}

func (s *Server) mcpGetRun(ctx context.Context, auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace    string `json:"workspace"`
		RunID        int64  `json:"run_id"`
		WaitSeconds  int    `json:"wait_seconds"`
		CompareRunID int64  `json:"compare_run_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	run, err := s.waitWorkflowRun(ctx, args.RunID, args.WaitSeconds)
	if err != nil || run.WorkspaceID != ws.ID {
		return nil, fmt.Errorf("workflow run #%d not found in %s", args.RunID, ws.Name)
	}
	steps, err := s.buildMCPSteps(run)
	if err != nil {
		return nil, err
	}
	base := s.mcpSiteBase(auth.r)
	out := map[string]any{
		"id":          run.ID,
		"workspace":   ws.Name,
		"kind":        run.Kind,
		"item":        run.Item,
		"status":      run.Status,
		"dry_run":     run.DryRun,
		"snapshot_id": parseSnapshotID(run.TriggerData),
		"event_node":  run.EventNode,
		"note":        run.Note,
		"started_at":  run.StartedAt.UTC().Format(time.RFC3339),
		"url":         base + ws.Path() + "/workflow-runs/" + strconv.FormatInt(run.ID, 10),
		"steps":       steps,
	}
	if args.CompareRunID > 0 {
		baseRun, berr := s.st.WorkflowRun(args.CompareRunID)
		if berr != nil || baseRun.WorkspaceID != ws.ID {
			return nil, fmt.Errorf("compare_run_id #%d not found in %s", args.CompareRunID, ws.Name)
		}
		baseSteps, berr := s.buildMCPSteps(baseRun)
		if berr != nil {
			return nil, berr
		}
		baseByID := map[string]mcpStepOut{}
		for _, bs := range baseSteps {
			baseByID[bs.NodeID] = bs
		}
		type stepCmp struct {
			NodeID         string `json:"node_id"`
			Name           string `json:"name"`
			Type           string `json:"type"`
			BaselineStatus string `json:"baseline_status,omitempty"`
			NewStatus      string `json:"new_status,omitempty"`
			BaselinePort   string `json:"baseline_port,omitempty"`
			NewPort        string `json:"new_port,omitempty"`
			BaselineModel  string `json:"baseline_model,omitempty"`
			NewModel       string `json:"new_model,omitempty"`
			BaselineAgent  int64  `json:"baseline_agent_run_id,omitempty"`
			NewAgent       int64  `json:"new_agent_run_id,omitempty"`
			OutputChanged  bool   `json:"output_changed"`
			BaselineOutput string `json:"baseline_output,omitempty"`
			NewOutput      string `json:"new_output,omitempty"`
		}
		seen := map[string]bool{}
		var cmpSteps []stepCmp
		for _, ns := range steps {
			seen[ns.NodeID] = true
			bs, had := baseByID[ns.NodeID]
			sc := stepCmp{
				NodeID:        ns.NodeID,
				Name:          ns.Name,
				Type:          ns.Type,
				NewStatus:     ns.Status,
				NewPort:       ns.Port,
				NewModel:      ns.Model,
				NewAgent:      ns.AgentRunID,
				OutputChanged: !had || bs.Output != ns.Output || bs.Port != ns.Port || bs.Status != ns.Status,
			}
			if had {
				sc.BaselineStatus = bs.Status
				sc.BaselinePort = bs.Port
				sc.BaselineModel = bs.Model
				sc.BaselineAgent = bs.AgentRunID
			}
			if sc.OutputChanged && (ns.Output != "" || bs.Output != "") {
				sc.BaselineOutput = bs.Output
				sc.NewOutput = ns.Output
			}
			cmpSteps = append(cmpSteps, sc)
		}
		for _, bs := range baseSteps {
			if !seen[bs.NodeID] {
				cmpSteps = append(cmpSteps, stepCmp{
					NodeID:         bs.NodeID,
					Name:           bs.Name,
					Type:           bs.Type,
					BaselineStatus: bs.Status,
					BaselinePort:   bs.Port,
					BaselineModel:  bs.Model,
					BaselineAgent:  bs.AgentRunID,
					OutputChanged:  true,
					BaselineOutput: bs.Output,
				})
			}
		}
		out["comparison"] = map[string]any{
			"baseline_run_id": baseRun.ID,
			"baseline_status": baseRun.Status,
			"baseline_item":   baseRun.Item,
			"baseline_url":    base + ws.Path() + "/workflow-runs/" + strconv.FormatInt(baseRun.ID, 10),
			"steps":           cmpSteps,
		}
	}
	return out, nil
}

func (s *Server) mcpGetAgentRun(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace               string `json:"workspace"`
		AgentRunID              int64  `json:"agent_run_id"`
		IncludeScratchpad       bool   `json:"include_scratchpad"`
		IncludeTranscript       bool   `json:"include_transcript"`
		IncludeWriterTranscript bool   `json:"include_writer_transcript"`
		FromTurn                int    `json:"from_turn"`
		Limit                   int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	run, err := s.st.AgentRun(args.AgentRunID)
	if err != nil || run.WorkspaceID != ws.ID {
		return nil, fmt.Errorf("agent run #%d not found in %s", args.AgentRunID, ws.Name)
	}
	var tr agent.Transcript
	_ = json.Unmarshal([]byte(run.Summary), &tr)
	res := map[string]any{
		"id":             run.ID,
		"workspace":      ws.Name,
		"node_id":        run.NodeID,
		"node_name":      run.NodeName,
		"item":           run.Item,
		"status":         run.Status,
		"model":          run.Model,
		"provider_id":    run.ProviderID,
		"provider_name":  run.ProviderName,
		"provider_owner": run.ProviderOwner,
		"turns":          tr.Turns,
		"tokens_in":      tr.In,
		"tokens_cached":  tr.Cached,
		"tokens_out":     tr.Out,
		"error":          tr.Error,
		"summary":        tr.Summary,
		"report":         tr.Report,
		"plan":           tr.Plan,
		"url":            s.mcpSiteBase(auth.r) + ws.Path() + "/agent-runs/" + strconv.FormatInt(run.ID, 10),
	}
	if run.Thread != 0 {
		if notes, err := s.st.Pad(run.Thread).List(); err == nil {
			type padItem struct {
				N          int    `json:"n"`
				Importance string `json:"importance"`
				Author     string `json:"author"`
				Title      string `json:"title"`
				Desc       string `json:"description,omitempty"`
				Body       string `json:"body,omitempty"`
			}
			var idx []padItem
			for _, e := range notes {
				pi := padItem{N: e.N, Importance: e.Importance, Author: e.Author, Title: e.Title, Desc: e.Description}
				if args.IncludeScratchpad {
					pi.Body = e.Body
				}
				idx = append(idx, pi)
			}
			res["scratchpad"] = idx
		}
	}
	if subRows, err := s.st.Subs(run.ID); err == nil && len(subRows) > 0 {
		type subOut struct {
			Name    string `json:"name"`
			Title   string `json:"title"`
			Status  string `json:"status"`
			Turns   int    `json:"turns"`
			In      int    `json:"tokens_in"`
			Out     int    `json:"tokens_out"`
			Error   string `json:"error,omitempty"`
			Report  string `json:"report,omitempty"`
			Summary string `json:"summary,omitempty"`
		}
		var subs []subOut
		for _, sr := range subRows {
			var st agent.Transcript
			_ = json.Unmarshal([]byte(sr.Summary), &st)
			subs = append(subs, subOut{
				Name: sr.Name, Title: sr.Title, Status: sr.Status,
				Turns: st.Turns, In: st.In, Out: st.Out, Error: st.Error,
				Report: st.Report, Summary: st.Summary,
			})
		}
		res["sub_agents"] = subs
	}
	if args.IncludeTranscript {
		evs, err := s.st.ReadConv(run.Conversation)
		if err == nil {
			entries := transcript(evs, run.MsgsFrom, run.MsgsTo, run.Status == "running")
			from := max(0, args.FromTurn)
			lim := args.Limit
			if lim <= 0 {
				lim = 20
			}
			if lim > 100 {
				lim = 100
			}
			end := min(len(entries), from+lim)
			if from > len(entries) {
				from = len(entries)
			}
			res["transcript_total"] = len(entries)
			res["transcript_from"] = from
			res["transcript"] = entries[from:end]
		}
	}
	if args.IncludeWriterTranscript && run.WriterConversation != 0 {
		if wevs, err := s.st.ReadConv(run.WriterConversation); err == nil {
			res["writer_transcript"] = transcript(wevs, 0, 1<<30, true)
		}
	}
	return res, nil
}

func (s *Server) mcpGetCase(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace string `json:"workspace"`
		Item      int    `json:"item"`
		DryRunID  int64  `json:"dry_run_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	var c *store.Case
	if args.DryRunID > 0 {
		run, rerr := s.st.WorkflowRun(args.DryRunID)
		if rerr != nil || run.WorkspaceID != ws.ID {
			return nil, fmt.Errorf("dry run #%d not found in %s", args.DryRunID, ws.Name)
		}
		c, err = s.st.DryCase(args.DryRunID)
	} else if args.Item > 0 {
		c, err = s.st.CaseByNumber(ws.ID, args.Item)
	} else {
		return nil, errors.New("provide either item (PR/issue number) or dry_run_id")
	}
	if err != nil {
		return nil, err
	}
	vals, _ := s.st.CaseValues(c.UUID)
	// Truncate huge values in the summary map; full contents are in c.Contents.
	tags := map[string]string{}
	for k, v := range vals {
		if len(v) > 2000 {
			tags[k] = v[:2000] + "…(truncated)"
		} else {
			tags[k] = v
		}
	}
	return map[string]any{
		"workspace": ws.Name,
		"item":      c.Number,
		"uuid":      c.UUID,
		"contents":  c.Contents,
		"tags":      tags,
	}, nil
}

func (s *Server) mcpManageDrafts(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace   string `json:"workspace"`
		Kind        string `json:"kind"`
		Action      string `json:"action"`
		SnapshotID  int64  `json:"snapshot_id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := defaultKind(args.Kind)
	baseKind := workflow.BaseKind(kind)
	reviewURL := func(id int64) string {
		return s.mcpSiteBase(auth.r) + ws.Path() + "/workflows/" + kind + "/library/" + strconv.FormatInt(id, 10)
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "list":
		snaps, err := s.st.WorkflowSnapshots(ws.ID, baseKind)
		if err != nil {
			return nil, err
		}
		type item struct {
			ID            int64  `json:"id"`
			Name          string `json:"name"`
			Description   string `json:"description,omitempty"`
			SourceVersion int    `json:"source_version"`
			CreatedBy     string `json:"created_by,omitempty"`
			CreatedAt     string `json:"created_at"`
			ReviewURL     string `json:"review_url"`
		}
		out := make([]item, 0, len(snaps))
		for _, sn := range snaps {
			out = append(out, item{
				ID:            sn.ID,
				Name:          sn.Name,
				Description:   sn.Description,
				SourceVersion: sn.SourceVersion,
				CreatedBy:     sn.CreatedBy,
				CreatedAt:     sn.CreatedAt.UTC().Format(time.RFC3339),
				ReviewURL:     reviewURL(sn.ID),
			})
		}
		return map[string]any{"workspace": ws.Name, "kind": kind, "snapshots": out}, nil

	case "create":
		if !auth.tok.CanDraft() {
			return nil, errors.New("creating a draft requires a draft- or live-scoped token")
		}
		stored, err := s.st.Workflow(ws.ID, kind)
		if err != nil {
			return nil, err
		}
		sn, err := s.st.SaveWorkflowSnapshot(ws.ID, baseKind, args.Name, args.Description, stored.Graph, stored.Version, auth.user)
		if err != nil {
			return nil, err
		}
		_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("created draft snapshot %q (%s) via MCP token %q", sn.Name, kind, auth.tok.Name))
		return map[string]any{
			"snapshot_id":    sn.ID,
			"name":           sn.Name,
			"source_version": sn.SourceVersion,
			"review_url":     reviewURL(sn.ID),
		}, nil

	case "diff":
		if args.SnapshotID <= 0 {
			return nil, errors.New("snapshot_id is required for diff")
		}
		stored, cur, err := s.loadWorkflow(ws, kind)
		if err != nil {
			return nil, err
		}
		_, sn, draft, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
		if err != nil {
			return nil, err
		}
		diff := workflow.DiffGraphs(cur, draft, kind)
		return map[string]any{
			"workspace":       ws.Name,
			"kind":            kind,
			"current_version": stored.Version,
			"current_live":    stored.Live,
			"snapshot_id":     sn.ID,
			"snapshot_name":   sn.Name,
			"empty":           diff.Empty(),
			"diff_markdown":   diff.Markdown(),
			"diff":            diff,
			"review_url":      reviewURL(sn.ID),
		}, nil

	case "delete":
		if !auth.tok.CanDraft() {
			return nil, errors.New("deleting a draft requires a draft- or live-scoped token")
		}
		if args.SnapshotID <= 0 {
			return nil, errors.New("snapshot_id is required for delete")
		}
		if err := s.st.DeleteWorkflowSnapshot(ws.ID, args.SnapshotID, auth.user); err != nil {
			return nil, err
		}
		_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("deleted draft snapshot #%d (%s) via MCP token %q", args.SnapshotID, kind, auth.tok.Name))
		return map[string]any{"deleted": args.SnapshotID}, nil

	case "promote":
		if !auth.tok.CanLive() {
			return nil, fmt.Errorf("promoting a draft to live requires a live-scoped API token (this token has scope %q); share %s for a human to review and promote in the UI", auth.tok.Scope, reviewURL(args.SnapshotID))
		}
		if args.SnapshotID <= 0 {
			return nil, errors.New("snapshot_id is required for promote")
		}
		newVer, backup, err := s.promoteLibrarySnapshotCore(ws, kind, args.SnapshotID, auth.user)
		if err != nil {
			return nil, err
		}
		_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("promoted draft snapshot #%d to %s v%d via MCP token %q", args.SnapshotID, kind, newVer, auth.tok.Name))
		res := map[string]any{
			"promoted_snapshot_id": args.SnapshotID,
			"new_version":          newVer,
		}
		if backup != nil {
			res["auto_backup_snapshot_id"] = backup.ID
			res["auto_backup_name"] = backup.Name
		}
		return res, nil

	default:
		return nil, fmt.Errorf("unknown manage_drafts action %q (use list, create, diff, delete, or promote)", args.Action)
	}
}

type mcpEditOp struct {
	Op       string          `json:"op"`
	NodeID   string          `json:"node_id"`
	Type     string          `json:"type"`
	Name     string          `json:"name"`
	X        *float64        `json:"x"`
	Y        *float64        `json:"y"`
	Settings json.RawMessage `json:"settings"`
	From     string          `json:"from"`
	Out      string          `json:"out"`
	To       string          `json:"to"`
	In       string          `json:"in"`
	Agent    string          `json:"agent"`
	Super    string          `json:"super"`
	Decision string          `json:"decision"`
}

func (s *Server) mcpEditWorkflow(auth *mcpAuth, raw json.RawMessage) (any, error) {
	var args struct {
		Workspace   string      `json:"workspace"`
		Kind        string      `json:"kind"`
		SnapshotID  int64       `json:"snapshot_id"`
		BaseVersion int         `json:"base_version"`
		DryCheck    bool        `json:"dry_check"`
		Description string      `json:"description"`
		Ops         []mcpEditOp `json:"ops"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if !args.DryCheck && !auth.tok.CanDraft() {
		return nil, errors.New("editing workflows requires a draft- or live-scoped token (use dry_check=true to preview)")
	}
	if len(args.Ops) == 0 {
		return nil, errors.New("ops must contain at least one edit operation")
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := defaultKind(args.Kind)
	stored, sn, baseGraph, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
	if err != nil {
		return nil, err
	}
	// Safety rule (Option 2): a draft token cannot directly edit a live canvas!
	if sn == nil && stored.Live && !auth.tok.CanLive() && !args.DryCheck {
		return nil, fmt.Errorf("workflow %s/%s is currently LIVE; draft-scoped tokens cannot edit a live workflow directly. Call manage_drafts(action=\"create\") to clone a draft snapshot, edit and dry-run it with snapshot_id, then share its review link for a human to promote", ws.Name, kind)
	}
	if sn == nil && !args.DryCheck && args.BaseVersion > 0 && args.BaseVersion != stored.Version {
		return nil, fmt.Errorf("version mismatch: current canvas is v%d, you passed base_version=%d", stored.Version, args.BaseVersion)
	}

	// Clone graph cleanly via JSON round-trip.
	gb, _ := json.Marshal(baseGraph)
	var next workflow.Graph
	_ = json.Unmarshal(gb, &next)

	for idx, op := range args.Ops {
		if err := applyMCPEditOp(&next, kind, op); err != nil {
			return nil, fmt.Errorf("ops[%d] (%s): %w", idx, op.Op, err)
		}
	}

	// Enforce server-side trial lock for draft tokens: cannot clear trial on existing or new write blocks.
	if !auth.tok.CanLive() {
		if err := checkTrialNotWeakened(baseGraph, next, kind); err != nil {
			return nil, err
		}
	}

	// Full Autobot validation: structure, templates, tags, models.
	if err := next.Check(kind); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if err := s.checkGraphModels(ws, next, kind); err != nil {
		return nil, fmt.Errorf("model validation failed: %w", err)
	}

	diff := workflow.DiffGraphs(baseGraph, next, kind)
	if args.DryCheck {
		return map[string]any{
			"dry_check":     true,
			"valid":         true,
			"empty":         diff.Empty(),
			"diff_markdown": diff.Markdown(),
			"diff":          diff,
		}, nil
	}

	nextRaw, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}

	if sn != nil {
		updated, err := s.st.UpdateWorkflowSnapshot(ws.ID, sn.ID, string(nextRaw), args.Description, auth.user)
		if err != nil {
			return nil, err
		}
		_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("edited draft snapshot %q (#%d, %s) via MCP token %q", updated.Name, updated.ID, kind, auth.tok.Name))
		return map[string]any{
			"saved":         true,
			"snapshot_id":   updated.ID,
			"snapshot_name": updated.Name,
			"diff_markdown": diff.Markdown(),
			"review_url":    s.mcpSiteBase(auth.r) + ws.Path() + "/workflows/" + kind + "/library/" + strconv.FormatInt(updated.ID, 10),
		}, nil
	}

	// Direct canvas edit (non-live canvas, or live-scoped token): auto-snapshot before first agent edit!
	autoBackupID := int64(0)
	if snaps, err := s.st.WorkflowSnapshots(ws.ID, workflow.BaseKind(kind)); err == nil {
		hasBackup := false
		for _, existing := range snaps {
			if existing.SourceVersion == stored.Version {
				hasBackup = true
				break
			}
		}
		if !hasBackup {
			if bk, berr := s.st.SaveWorkflowSnapshot(ws.ID, workflow.BaseKind(kind),
				fmt.Sprintf("auto-backup-v%d", stored.Version),
				fmt.Sprintf("Automatic backup before MCP edit by %s (%s)", auth.user.Username, auth.tok.Name),
				stored.Graph, stored.Version, auth.user); berr == nil {
				autoBackupID = bk.ID
			}
		}
	}

	newVer, err := s.st.SaveWorkflow(ws.ID, kind, stored.Version, string(nextRaw), auth.user)
	if err != nil {
		return nil, err
	}
	s.backlog.clearWorkspace(ws.ID, kind)
	_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("edited %s workflow v%d via MCP token %q", kind, newVer, auth.tok.Name))
	out := map[string]any{
		"saved":         true,
		"new_version":   newVer,
		"live":          stored.Live,
		"diff_markdown": diff.Markdown(),
	}
	if autoBackupID > 0 {
		out["auto_backup_snapshot_id"] = autoBackupID
	}
	return out, nil
}

func randomNodeID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func mergeJSONSettings(base, patch json.RawMessage) (json.RawMessage, error) {
	m := map[string]any{}
	if len(base) > 0 {
		if err := json.Unmarshal(base, &m); err != nil {
			return nil, fmt.Errorf("existing settings unreadable: %w", err)
		}
	}
	var p map[string]any
	if err := json.Unmarshal(patch, &p); err != nil {
		return nil, fmt.Errorf("settings patch must be a JSON object: %w", err)
	}
	for k, v := range p {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

func applyMCPEditOp(g *workflow.Graph, kind string, op mcpEditOp) error {
	switch strings.ToLower(strings.TrimSpace(op.Op)) {
	case "update_node":
		idx := -1
		for i := range g.Nodes {
			if g.Nodes[i].ID == op.NodeID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("node %q not found", op.NodeID)
		}
		n := g.Nodes[idx]
		if strings.TrimSpace(op.Name) != "" && op.Name != n.Name {
			if err := g.CheckName(kind, n, op.Name); err != nil {
				return err
			}
			oldTag := g.OutputNames(kind)[n.ID]
			n.Name = strings.TrimSpace(op.Name)
			g.Nodes[idx] = n
			newTag := g.OutputNames(kind)[n.ID]
			if oldTag != "" && newTag != "" && oldTag != newTag {
				if updated, err := workflow.WithOutputTo(n, kind, newTag); err == nil {
					n = updated
					g.Nodes[idx] = n
				}
				for j := range g.Nodes {
					if rn, changed := workflow.Retag(g.Nodes[j], kind, oldTag, newTag); changed {
						g.Nodes[j] = rn
					}
				}
			}
		}
		if op.X != nil {
			g.Nodes[idx].X = *op.X
		}
		if op.Y != nil {
			g.Nodes[idx].Y = *op.Y
		}
		if len(op.Settings) > 0 && string(op.Settings) != "null" {
			merged, err := mergeJSONSettings(g.Nodes[idx].Settings, op.Settings)
			if err != nil {
				return err
			}
			// When a Condition node explicitly updates tag_rules, clear legacy tag/tag_has so
			// setting tag_rules to [] does not silently resurrect stale legacy single-tag rules.
			if g.Nodes[idx].Type == workflow.Condition {
				var patchObj map[string]json.RawMessage
				if json.Unmarshal(op.Settings, &patchObj) == nil {
					if _, hasRules := patchObj["tag_rules"]; hasRules {
						var full map[string]any
						if json.Unmarshal(merged, &full) == nil {
							delete(full, "tag")
							delete(full, "tag_has")
							if cleaned, cerr := json.Marshal(full); cerr == nil {
								merged = cleaned
							}
						}
					}
				}
			}
			g.Nodes[idx].Settings = merged
		}
		return nil

	case "add_node":
		t, ok := workflow.TypeOf(op.Type)
		if !ok {
			return fmt.Errorf("unknown node type %q", op.Type)
		}
		id := strings.TrimSpace(op.NodeID)
		if id == "" {
			id = randomNodeID()
		}
		for _, ex := range g.Nodes {
			if ex.ID == id {
				return fmt.Errorf("node id %q already exists", id)
			}
		}
		name := strings.TrimSpace(op.Name)
		if name == "" {
			name = g.DefaultName(t.Type, "")
		}
		var x, y float64
		if op.X != nil {
			x = *op.X
		} else {
			var maxX float64
			for _, ex := range g.Nodes {
				if ex.X > maxX {
					maxX = ex.X
				}
			}
			x = maxX + 300
		}
		if op.Y != nil {
			y = *op.Y
		}
		n := workflow.Node{ID: id, Type: t.Type, Name: name, X: x, Y: y}
		if err := g.CheckName(kind, n, name); err != nil {
			return err
		}
		// Seed sensible defaults for the node type before applying settings patch.
		if seed := defaultSettingsForMCP(t.Type, kind); seed != nil {
			n.Settings, _ = json.Marshal(seed)
		}
		if len(op.Settings) > 0 && string(op.Settings) != "null" {
			merged, err := mergeJSONSettings(n.Settings, op.Settings)
			if err != nil {
				return err
			}
			n.Settings = merged
		}
		g.Nodes = append(g.Nodes, n)
		tag := g.OutputNames(kind)[n.ID]
		if tag != "" {
			if updated, err := workflow.WithOutputTo(g.Nodes[len(g.Nodes)-1], kind, tag); err == nil {
				g.Nodes[len(g.Nodes)-1] = updated
			}
		}
		return nil

	case "delete_node":
		idx := -1
		for i := range g.Nodes {
			if g.Nodes[i].ID == op.NodeID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("node %q not found", op.NodeID)
		}
		g.Nodes = slices.Delete(g.Nodes, idx, idx+1)
		g.Links = slices.DeleteFunc(g.Links, func(lk workflow.Link) bool {
			return lk.From == op.NodeID || lk.To == op.NodeID
		})
		return nil

	case "add_link":
		lk := workflow.Link{From: op.From, Out: cmp.Or(op.Out, "out"), To: op.To, In: cmp.Or(op.In, "in")}
		if lk.From == "" || lk.To == "" {
			return errors.New("from and to are required")
		}
		if !slices.Contains(g.Links, lk) {
			g.Links = append(g.Links, lk)
		}
		return nil

	case "remove_link":
		lk := workflow.Link{From: op.From, Out: cmp.Or(op.Out, "out"), To: op.To, In: cmp.Or(op.In, "in")}
		g.Links = slices.DeleteFunc(g.Links, func(cur workflow.Link) bool { return cur == lk })
		return nil

	case "set_defaults":
		applyRef := func(raw string, dst *workflow.ModelRef) error {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return nil
			}
			if raw == "none" {
				*dst = workflow.ModelRef{}
				return nil
			}
			ref := parseModel(raw)
			if !ref.Set() {
				return fmt.Errorf("invalid model ref %q (use '0:<model>' for pooled or '<provider_id>:<model>')", raw)
			}
			*dst = ref
			return nil
		}
		if err := applyRef(op.Agent, &g.Defaults.Agent); err != nil {
			return err
		}
		if err := applyRef(op.Super, &g.Defaults.Super); err != nil {
			return err
		}
		if err := applyRef(op.Decision, &g.Defaults.Decision); err != nil {
			return err
		}
		return nil

	default:
		return fmt.Errorf("unknown op %q", op.Op)
	}
}

func defaultSettingsForMCP(typ, kind string) any {
	switch typ {
	case workflow.Agent:
		return workflow.DefaultAgent(kind)
	case workflow.Decision:
		return workflow.DefaultDecision(kind)
	case workflow.Classify:
		return workflow.DefaultClassify(kind)
	case workflow.CaseEntry:
		return workflow.DefaultCaseEntry()
	case workflow.Post:
		p := workflow.DefaultPostFor(kind)
		p.Trial = true // new write nodes always start in trial mode
		return p
	case workflow.ApplyLabels:
		a := workflow.DefaultApplyLabels()
		a.Trial = true
		return a
	case workflow.Condition:
		return workflow.DefaultCondition()
	case workflow.Approval:
		return workflow.DefaultApproval(kind)
	case workflow.ExternalReview:
		return workflow.DefaultExternalReview(kind)
	case workflow.ModelOverride:
		return workflow.DefaultModelOverride()
	case workflow.TestRun:
		return workflow.DefaultTestRun()
	case workflow.Loop:
		return workflow.DefaultLoop()
	case workflow.OpenPR:
		op := workflow.DefaultOpenPR(kind)
		op.Trial = true
		return op
	case workflow.ClosePR:
		cp := workflow.DefaultClosePR()
		cp.Trial = true
		return cp
	case workflow.MergeQueue:
		mq := workflow.DefaultMergeQueue()
		mq.Trial = true
		return mq
	}
	if t, ok := workflow.TypeOf(typ); ok && t.Event {
		return workflow.DefaultEvent(typ)
	}
	return nil
}

// checkTrialNotWeakened ensures a draft-scoped token cannot disable Trial mode on existing external
// write blocks (Post, ApplyLabels, OpenPR, ClosePR, DiscordDM, MergeQueue) or introduce a new one
// with trial=false.
func checkTrialNotWeakened(before, after workflow.Graph, kind string) error {
	trialOf := func(n workflow.Node) (trial bool, guarded bool) {
		switch n.Type {
		case workflow.Post:
			if p, err := workflow.SettingsOf(n, workflow.DefaultPostFor(kind)); err == nil {
				return p.Trial, true
			}
		case workflow.ApplyLabels:
			if a, err := workflow.SettingsOf(n, workflow.DefaultApplyLabels()); err == nil {
				return a.Trial, true
			}
		case workflow.OpenPR:
			if op, err := workflow.SettingsOf(n, workflow.DefaultOpenPR(kind)); err == nil {
				return op.Trial, true
			}
		case workflow.ClosePR:
			if cp, err := workflow.SettingsOf(n, workflow.DefaultClosePR()); err == nil {
				return cp.Trial, true
			}
		case workflow.MergeQueue:
			if mq, err := workflow.SettingsOf(n, workflow.DefaultMergeQueue()); err == nil {
				return mq.Trial, true
			}
		}
		return false, false
	}
	wasTrial := map[string]bool{}
	wasGuarded := map[string]bool{}
	beforeType := map[string]string{}
	for _, n := range before.Nodes {
		beforeType[n.ID] = n.Type
		if t, ok := trialOf(n); ok {
			wasGuarded[n.ID] = true
			wasTrial[n.ID] = t
		}
	}
	for _, n := range after.Nodes {
		if t, ok := trialOf(n); ok && !t && (!wasGuarded[n.ID] || beforeType[n.ID] != n.Type || wasTrial[n.ID]) {
			typLabel := n.Type
			if nt, ok := workflow.TypeOf(n.Type); ok {
				typLabel = nt.Label
			}
			return fmt.Errorf("draft-scoped tokens cannot disable trial mode on %s block %q (%s); keep trial=true until a human promotes", typLabel, workflow.DisplayName(n), n.ID)
		}
	}
	return nil
}

// checkGraphModels validates every ModelRef configured on g against ws's available models.
func (s *Server) checkGraphModels(ws *store.Workspace, g workflow.Graph, kind string) error {
	if g.Defaults.Agent.Set() {
		if err := s.checkModel(ws, g.Defaults.Agent, false); err != nil {
			return fmt.Errorf("defaults.agent: %w", err)
		}
	}
	if g.Defaults.Super.Set() {
		if err := s.checkModel(ws, g.Defaults.Super, false); err != nil {
			return fmt.Errorf("defaults.super: %w", err)
		}
	}
	if g.Defaults.Decision.Set() {
		if err := s.checkModel(ws, g.Defaults.Decision, true); err != nil {
			return fmt.Errorf("defaults.decision: %w", err)
		}
	}
	for _, n := range g.Nodes {
		switch n.Type {
		case workflow.Agent:
			if a, err := s.agentSettings(n, kind); err == nil {
				if a.Model.Set() {
					if err := s.checkModel(ws, a.Model, false); err != nil {
						return fmt.Errorf("node %q (%s): %w", workflow.DisplayName(n), n.ID, err)
					}
				}
				if a.Verify.Set() {
					if err := s.checkModel(ws, a.Verify, true); err != nil {
						return fmt.Errorf("node %q (%s) verify: %w", workflow.DisplayName(n), n.ID, err)
					}
				}
			}
		case workflow.Decision:
			if d, err := workflow.DecisionSettingsOf(n, kind); err == nil && d.Model.Set() {
				if err := s.checkModel(ws, d.Model, true); err != nil {
					return fmt.Errorf("node %q (%s): %w", workflow.DisplayName(n), n.ID, err)
				}
			}
		case workflow.Classify:
			if c, err := workflow.SettingsOf(n, workflow.DefaultClassify(kind)); err == nil && c.Model.Set() {
				if err := s.checkModel(ws, c.Model, true); err != nil {
					return fmt.Errorf("node %q (%s): %w", workflow.DisplayName(n), n.ID, err)
				}
			}
		case workflow.ModelOverride:
			if mo, err := workflow.SettingsOf(n, workflow.DefaultModelOverride()); err == nil && mo.Model.Set() {
				if err := s.checkModel(ws, mo.Model, false); err != nil {
					return fmt.Errorf("node %q (%s): %w", workflow.DisplayName(n), n.ID, err)
				}
			}
		case workflow.PRSuperReview:
			if ev, err := workflow.EventSettingsOf(n); err == nil {
				if ev.SuperModel.Set() {
					if err := s.checkModel(ws, ev.SuperModel, false); err != nil {
						return fmt.Errorf("node %q (%s): %w", workflow.DisplayName(n), n.ID, err)
					}
				}
				for _, ref := range ev.AllowedModels {
					if ref.Set() {
						if err := s.checkModel(ws, ref, false); err != nil {
							return fmt.Errorf("node %q (%s) allowed model %s: %w", workflow.DisplayName(n), n.ID, ref.Model, err)
						}
					}
				}
			}
		}
	}
	return nil
}

func (s *Server) mcpUpdateCharter(auth *mcpAuth, raw json.RawMessage) (any, error) {
	if !auth.tok.CanDraft() {
		return nil, errors.New("updating the charter requires a draft- or live-scoped token")
	}
	var args struct {
		Workspace string `json:"workspace"`
		Body      string `json:"body"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	baseRev := 0
	if cur, err := s.st.Charter(ws.ID, 0); err == nil {
		baseRev = cur.Rev
	}
	rev, err := s.st.SaveCharter(ws.ID, baseRev, args.Body, auth.user)
	if err != nil {
		return nil, err
	}
	_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("updated charter to rev %d via MCP token %q", rev, auth.tok.Name))
	return map[string]any{"workspace": ws.Name, "charter_rev": rev}, nil
}

// hydrateStepValuesFromRun reconstructs upstream output tags ({<tag>}, {<tag>.report}, {<tag>.model},
// and {input} / {input.report} via incoming links / junctions) from a prior completed workflow run.
func (s *Server) hydrateStepValuesFromRun(ws *store.Workspace, runID int64, targetNodeID string) (int, map[string]string, error) {
	run, err := s.st.WorkflowRun(runID)
	if err != nil || run.WorkspaceID != ws.ID {
		return 0, nil, fmt.Errorf("from_run_id #%d not found in %s", runID, ws.Name)
	}
	var g workflow.Graph
	_ = json.Unmarshal([]byte(run.Graph), &g)
	steps, err := s.st.WorkflowSteps(run.ID)
	if err != nil {
		return 0, nil, err
	}
	rs := &runState{ws: ws, run: run, g: g}
	values := map[string]string{}
	outNames := g.OutputNames(run.Kind)
	byID := map[string]workflow.Node{}
	for _, n := range g.Nodes {
		byID[n.ID] = n
		st := steps[n.ID]
		if st.Status != "done" {
			continue
		}
		tag := outNames[n.ID]
		if tag == "" {
			continue
		}
		parts := s.stepParts(rs, source{node: n, step: st})
		for suffix, v := range parts {
			values[tag+suffix] = v
		}
	}
	// Resolve {input} / {input.report} / ... by walking backwards from targetNodeID through Junctions
	// and ModelOverrides along edges that actually fired in run.
	incoming := map[string][]workflow.Link{}
	for _, lk := range g.Links {
		incoming[lk.To] = append(incoming[lk.To], lk)
	}
	var firedSources []source
	seen := map[string]bool{targetNodeID: true}
	var walk func(id string)
	walk = func(id string) {
		for _, lk := range incoming[id] {
			st, ok := steps[lk.From]
			if !ok || st.Status != "done" || (lk.Out != "" && st.Port != "" && st.Port != lk.Out) {
				continue
			}
			if seen[lk.From] {
				continue
			}
			seen[lk.From] = true
			n, ok := byID[lk.From]
			if !ok {
				continue
			}
			if n.Type == workflow.Junction || n.Type == workflow.ModelOverride {
				walk(n.ID)
				continue
			}
			firedSources = append(firedSources, source{node: n, step: st})
		}
	}
	walk(targetNodeID)
	if len(firedSources) > 0 {
		for k, v := range s.inputValues(rs, firedSources) {
			values[k] = v
		}
	}
	return run.Item, values, nil
}

func (s *Server) execSingleStepTest(ctx context.Context, ws *store.Workspace, kind string, g workflow.Graph, nodeID string, item int, extraTags map[string]string, fromRunID int64) (map[string]any, error) {
	var node *workflow.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == nodeID {
			n := g.Named(g.Nodes[i])
			node = &n
			break
		}
	}
	if node == nil {
		return nil, fmt.Errorf("node %q not found", nodeID)
	}
	settings, _, err := s.stepTemplates(*node, kind, g.Defaults)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	if fromRunID > 0 {
		runItem, hydrated, err := s.hydrateStepValuesFromRun(ws, fromRunID, nodeID)
		if err != nil {
			return nil, err
		}
		maps.Copy(values, hydrated)
		if item <= 0 {
			item = runItem
		}
	}
	maps.Copy(values, extraTags)
	if item > 0 {
		if kind == workflow.Issue {
			values["issue"] = fmt.Sprintf("https://github.com/%s/issues/%d", ws.Name, item)
		} else {
			values["pr"] = fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, item)
		}
	}
	if err := s.fillFromItem(ctx, ws, values); err != nil {
		return nil, err
	}
	s.fillLinks(s.testLinks(ws, itemNumber(values)), s.nodeTemplates(*node, kind), values)

	switch st := settings.(type) {
	case workflow.DecisionSettings:
		ans, err := s.decide(ctx, ws, st, values)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "decision", "item": item, "choice": ans.Choice, "choices": ans.Choices}, nil
	case workflow.ClassifySettings:
		res, err := s.classify(ctx, ws, st, values)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "classify", "item": item, "selected": res.Selected, "remove": res.Remove, "summary": res.Summary, "report": res.Report}, nil
	case workflow.PostSettings:
		return map[string]any{"type": "post_preview", "item": item, "where": st.Where(), "discord_channel": st.DiscordChannel, "trial": st.Trial, "rendered": workflow.Render(st.Message, values)}, nil
	case workflow.CaseEntrySettings:
		return map[string]any{"type": "case_entry_preview", "item": item, "finalize": st.Finalize, "rendered": workflow.Render(st.Entry, values)}, nil
	case workflow.ApplyLabelsSettings:
		add := workflow.ParseLabelList(workflow.Render(st.Add, values))
		rem := workflow.ParseLabelList(workflow.Render(st.Remove, values))
		cur := workflow.ParseLabelList(values["pr:labels"] + "," + values["issue:labels"])
		toAdd, toRemove := workflow.ComputeLabelDiff(cur, add, rem, workflow.ParseLabelList(st.ReplacePrefixes))
		return map[string]any{"type": "apply_labels_preview", "item": item, "trial": st.Trial, "add": toAdd, "remove": toRemove}, nil
	case workflow.MergeQueueSettings:
		return map[string]any{
			"type":                "merge_queue_preview",
			"item":                item,
			"trial":               st.Trial,
			"review_report":       workflow.Render(st.ReviewReport, values),
			"review_summary":      workflow.Render(st.ReviewSummary, values),
			"value_prop":          workflow.Render(st.ValueProp, values),
			"merge_risk":          workflow.Render(st.MergeRisk, values),
			"author_context":      workflow.Render(st.AuthorContext, values),
			"test_recommendation": workflow.Render(st.TestRecommendation, values),
			"test_report":         workflow.Render(st.TestReport, values),
			"follow_up":           workflow.Render(st.FollowUp, values),
		}, nil
	case workflow.ClosePRSettings:
		return map[string]any{
			"type":    "close_pr_preview",
			"item":    item,
			"trial":   st.Trial,
			"comment": workflow.Render(st.Comment, values),
		}, nil
	case workflow.OpenPRSettings:
		return map[string]any{
			"type":  "open_pr_preview",
			"item":  item,
			"trial": st.Trial,
			"title": workflow.Render(st.Title, values),
			"body":  workflow.Render(st.Body, values),
		}, nil
	default:
		return nil, fmt.Errorf("test_step supports decision, classify, post, case_entry, apply_labels, merge_queue, close_pr, and open_pr blocks; use start_dry_run to test Agent or full workflows")
	}
}

func (s *Server) mcpTestStep(ctx context.Context, auth *mcpAuth, raw json.RawMessage) (any, error) {
	if !auth.tok.CanDraft() {
		return nil, errors.New("testing a step requires a draft- or live-scoped token")
	}
	var args struct {
		Workspace       string            `json:"workspace"`
		Kind            string            `json:"kind"`
		NodeID          string            `json:"node_id"`
		SnapshotID      int64             `json:"snapshot_id"`
		Item            int               `json:"item"`
		FromRunID       int64             `json:"from_run_id"`
		FromRunIDs      []int64           `json:"from_run_ids"`
		CompareWithLive bool              `json:"compare_with_live"`
		Tags            map[string]string `json:"tags"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := defaultKind(args.Kind)
	_, _, targetGraph, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
	if err != nil {
		return nil, err
	}
	var liveGraph workflow.Graph
	if args.CompareWithLive && args.SnapshotID > 0 {
		_, liveGraph, err = s.loadWorkflow(ws, kind)
		if err != nil {
			return nil, err
		}
	}

	// Batch mode when from_run_ids is provided (up to 10 historical runs in one MCP call!).
	if len(args.FromRunIDs) > 0 {
		if len(args.FromRunIDs) > 10 {
			return nil, errors.New("from_run_ids supports at most 10 runs per batch")
		}
		var results []map[string]any
		for _, rid := range args.FromRunIDs {
			entry := map[string]any{"from_run_id": rid}
			draftRes, derr := s.execSingleStepTest(ctx, ws, kind, targetGraph, args.NodeID, 0, args.Tags, rid)
			if derr != nil {
				entry["error"] = derr.Error()
			} else {
				entry["result"] = draftRes
			}
			if args.CompareWithLive && args.SnapshotID > 0 {
				liveRes, lerr := s.execSingleStepTest(ctx, ws, kind, liveGraph, args.NodeID, 0, args.Tags, rid)
				if lerr != nil {
					entry["live_error"] = lerr.Error()
				} else {
					entry["live_result"] = liveRes
				}
			}
			results = append(results, entry)
		}
		return map[string]any{
			"batch":             true,
			"node_id":           args.NodeID,
			"snapshot_id":       args.SnapshotID,
			"compare_with_live": args.CompareWithLive && args.SnapshotID > 0,
			"results":           results,
		}, nil
	}

	res, err := s.execSingleStepTest(ctx, ws, kind, targetGraph, args.NodeID, args.Item, args.Tags, args.FromRunID)
	if err != nil {
		return nil, err
	}
	if args.CompareWithLive && args.SnapshotID > 0 {
		liveRes, lerr := s.execSingleStepTest(ctx, ws, kind, liveGraph, args.NodeID, args.Item, args.Tags, args.FromRunID)
		if lerr != nil {
			res["live_error"] = lerr.Error()
		} else {
			res["live_result"] = liveRes
		}
	}
	return res, nil
}

func (s *Server) mcpStartDryRun(ctx context.Context, auth *mcpAuth, raw json.RawMessage) (any, error) {
	if !auth.tok.CanDraft() {
		return nil, errors.New("starting a dry run requires a draft- or live-scoped token")
	}
	var args struct {
		Workspace   string `json:"workspace"`
		Kind        string `json:"kind"`
		EventNode   string `json:"event_node"`
		Item        int    `json:"item"`
		SourceRunID int64  `json:"source_run_id"`
		SnapshotID  int64  `json:"snapshot_id"`
		WaitSeconds int    `json:"wait_seconds"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(args.Kind)
	evID := strings.TrimSpace(args.EventNode)
	port := "out"
	item := args.Item
	if args.SourceRunID > 0 {
		src, serr := s.st.WorkflowRun(args.SourceRunID)
		if serr != nil || src.WorkspaceID != ws.ID {
			return nil, fmt.Errorf("source_run_id #%d not found in %s", args.SourceRunID, ws.Name)
		}
		if kind == "" {
			kind = src.Kind
		}
		if item <= 0 {
			item = src.Item
		}
		if evID == "" {
			evID = src.EventNode
		}
		port = eventPort(src)
	}
	kind = defaultKind(kind)
	if item <= 0 {
		return nil, errors.New("provide either item (PR or issue number) or source_run_id")
	}
	if kind != workflow.PR && kind != workflow.Issue && kind != workflow.Testing {
		return nil, fmt.Errorf("start_dry_run supports pr, issue, and testing workflows (got %q)", kind)
	}
	_, sn, g, err := s.mcpLoadGraph(ws, kind, args.SnapshotID)
	if err != nil {
		return nil, err
	}
	// Verify evID exists in g; otherwise fall back to default event block.
	evExists := false
	for _, n := range g.Nodes {
		if n.ID == evID {
			evExists = true
			break
		}
	}
	if !evExists {
		evID = ""
		wantType := "pr_ready"
		if kind == workflow.Issue {
			wantType = "issue_new"
		} else if kind == workflow.Testing {
			wantType = workflow.TestRequested
		}
		for _, n := range g.Nodes {
			if n.Type == wantType {
				evID = n.ID
				break
			}
		}
		if evID == "" {
			for _, n := range g.Nodes {
				if t, _ := workflow.TypeOf(n.Type); t.Event && n.Type != workflow.PRSuperReview {
					evID = n.ID
					break
				}
			}
		}
	}
	if evID == "" {
		return nil, errors.New("no event node found in workflow")
	}
	var snapID int64
	snapName := ""
	if sn != nil {
		snapID, snapName = sn.ID, sn.Name
	}
	runID, err := s.startWorkflowGraph(ctx, ws, kind, g, evID, port, item, true, auth.user, snapID, snapName)
	if err != nil {
		return nil, err
	}
	_ = s.st.AddEvent(ws.ID, auth.user, fmt.Sprintf("started dry run #%d on %s #%d via MCP token %q", runID, kind, item, auth.tok.Name))

	res := map[string]any{
		"run_id":        runID,
		"dry_run":       true,
		"item":          item,
		"snapshot_id":   snapID,
		"source_run_id": args.SourceRunID,
		"event_node":    evID,
		"url":           s.mcpSiteBase(auth.r) + ws.Path() + "/workflow-runs/" + strconv.FormatInt(runID, 10),
	}
	if args.WaitSeconds > 0 {
		if run, werr := s.waitWorkflowRun(ctx, runID, args.WaitSeconds); werr == nil && run != nil {
			res["status"] = run.Status
			if steps, serr := s.buildMCPSteps(run); serr == nil {
				res["steps"] = steps
			}
		}
	}
	return res, nil
}

// snapshotDryRuns returns recent dry runs executed against snapshotID in workspaceID.
func (s *Server) snapshotDryRuns(wsID, snapshotID int64, limit int) []store.WorkflowRun {
	runs, err := s.st.WorkflowRuns(wsID, 100)
	if err != nil {
		return nil
	}
	var out []store.WorkflowRun
	for _, r := range runs {
		if r.DryRun && parseSnapshotID(r.TriggerData) == snapshotID {
			out = append(out, r)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// promoteLibrarySnapshotCore validates a saved snapshot, archives the current canvas to the
// Workflow Library as an automatic backup, and replaces the canvas with the snapshot's graph.
func (s *Server) promoteLibrarySnapshotCore(ws *store.Workspace, kind string, snapshotID int64, actor *store.User) (int, *store.WorkflowSnapshot, error) {
	sn, err := s.st.WorkflowSnapshotByID(ws.ID, snapshotID)
	if err != nil {
		return 0, nil, err
	}
	if sn.Kind != workflow.BaseKind(kind) {
		return 0, nil, errors.New("that saved snapshot is for a different workflow type")
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(sn.Graph), &g); err != nil {
		return 0, nil, fmt.Errorf("saved snapshot graph is unreadable: %w", err)
	}
	if err := g.Check(kind); err != nil {
		return 0, nil, fmt.Errorf("saved snapshot graph is invalid: %w", err)
	}
	if err := s.checkGraphModels(ws, g, kind); err != nil {
		return 0, nil, fmt.Errorf("saved snapshot models invalid: %w", err)
	}
	stored, err := s.st.Workflow(ws.ID, kind)
	if err != nil {
		return 0, nil, err
	}
	backupName := fmt.Sprintf("auto-backup-v%d-before-%s", stored.Version, sn.Name)
	if len(backupName) > 80 {
		backupName = backupName[:80]
	}
	backup, err := s.st.SaveWorkflowSnapshot(ws.ID, workflow.BaseKind(kind), backupName,
		fmt.Sprintf("Automatic backup of v%d before promoting %q", stored.Version, sn.Name),
		stored.Graph, stored.Version, actor)
	if err != nil {
		return 0, nil, err
	}
	newVer, err := s.st.SaveWorkflow(ws.ID, kind, stored.Version, sn.Graph, actor)
	if err != nil {
		return 0, backup, err
	}
	s.backlog.clearWorkspace(ws.ID, kind)
	return newVer, backup, nil
}

func (s *Server) mcpStopRun(auth *mcpAuth, rawArgs json.RawMessage) (any, error) {
	if !auth.tok.CanLive() {
		return nil, errors.New("stop_run requires a live-scoped MCP token")
	}
	var args struct {
		Workspace string `json:"workspace"`
		RunID     int64  `json:"run_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	ws, err := s.mcpWorkspace(auth, args.Workspace)
	if err != nil {
		return nil, err
	}
	if args.RunID <= 0 {
		return nil, errors.New("run_id is required")
	}
	run, err := s.st.WorkflowRun(args.RunID)
	if err != nil {
		return nil, err
	}
	if run.WorkspaceID != ws.ID {
		return nil, errors.New("run does not belong to that workspace")
	}
	if run.Status != "running" && run.Status != "queued" {
		return map[string]any{
			"run_id":  run.ID,
			"stopped": false,
			"status":  run.Status,
			"message": fmt.Sprintf("Run #%d is already %s.", run.ID, run.Status),
		}, nil
	}
	by := auth.user.Name()
	s.stopWorkflow(run.ID, by)
	return map[string]any{
		"run_id":  run.ID,
		"stopped": true,
		"status":  "stopped",
		"by":      by,
	}, nil
}
