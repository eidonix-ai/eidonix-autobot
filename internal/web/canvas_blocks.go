package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// discordChannelOpt is one Discord channel option shown in canvas modals and MCP get_workspace.
type discordChannelOpt struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // "text" or "forum"
}

// discordChannelsForWorkspace lists text and forum channels visible to ws's attached Discord bot.
// Returns nil cleanly when no bot is attached or the 3s probe fails.
func (s *Server) discordChannelsForWorkspace(ctx context.Context, ws *store.Workspace) []discordChannelOpt {
	b, _ := s.bot(ws)
	if b == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	texts, forums, err := b.Channels(pctx)
	if err != nil {
		return nil
	}
	out := make([]discordChannelOpt, 0, len(texts)+len(forums))
	for _, ch := range texts {
		out = append(out, discordChannelOpt{ID: ch.ID, Name: ch.Name, Kind: "text"})
	}
	for _, ch := range forums {
		out = append(out, discordChannelOpt{ID: ch.ID, Name: ch.Name, Kind: "forum"})
	}
	return out
}

// followUpTrigger is stored in workflow_runs.trigger_data for PR Follow-up runs started from the
// Merge Ready "Ask Frontier Follow-up" modal so {run:question} and {run:requested_by} survive queueing/retries.
type followUpTrigger struct {
	Question    string `json:"question,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
}

// frontierFollowUp is one additive follow-up Q&A entry stored in case_values['merge_ready:followups'].
type frontierFollowUp struct {
	RunID      int64     `json:"run_id"`
	Question   string    `json:"question"`
	AskedBy    string    `json:"asked_by,omitempty"`
	Model      string    `json:"model,omitempty"`
	Status     string    `json:"status"` // "running", "done", "failed", "stopped"
	Answer     string    `json:"answer,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

func parseFollowUps(raw string) []frontierFollowUp {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []frontierFollowUp
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

func (s *Server) upsertFollowUp(caseUUID, nodeID string, entry frontierFollowUp) error {
	vals, _ := s.st.CaseValues(caseUUID)
	list := parseFollowUps(vals["merge_ready:followups"])
	updated := false
	for i := range list {
		if list[i].RunID == entry.RunID && entry.RunID != 0 {
			if entry.Question != "" {
				list[i].Question = entry.Question
			}
			if entry.AskedBy != "" {
				list[i].AskedBy = entry.AskedBy
			}
			if entry.Model != "" {
				list[i].Model = entry.Model
			}
			if entry.Status != "" && !(list[i].Status == "done" && entry.Status == "running") {
				list[i].Status = entry.Status
			}
			if entry.Answer != "" {
				list[i].Answer = entry.Answer
			}
			if !entry.FinishedAt.IsZero() {
				list[i].FinishedAt = entry.FinishedAt
			}
			updated = true
			break
		}
	}
	if !updated {
		if entry.CreatedAt.IsZero() {
			entry.CreatedAt = s.clockNow().UTC()
		}
		list = append(list, entry)
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return s.st.SetCaseValue(caseUUID, "merge_ready:followups", string(b), nodeID)
}

// findFollowUpEventNode returns the node ID of a linked PR Follow-up event block on ws's live PR
// canvas, or "" when none is configured (canvas-first opt-in).
func (s *Server) findFollowUpEventNode(ws *store.Workspace) string {
	if ws == nil {
		return ""
	}
	wf, err := s.st.Workflow(ws.ID, workflow.PR)
	if err != nil || wf == nil || !wf.Live || wf.Graph == "" {
		return ""
	}
	var g workflow.Graph
	if json.Unmarshal([]byte(wf.Graph), &g) != nil {
		return ""
	}
	linked := map[string]bool{}
	for _, l := range g.Links {
		linked[l.From] = true
	}
	for _, n := range g.Nodes {
		if n.Type == workflow.PRFollowUp && linked[n.ID] {
			return n.ID
		}
	}
	return ""
}

// startPRFollowUpWorkflow starts a live PR workflow run from a canvas PR Follow-up event block,
// passing the maintainer's question via trigger_data ({run:question}, {run:requested_by}).
func (s *Server) startPRFollowUpWorkflow(ctx context.Context, ws *store.Workspace, eventNode string, number int, question, requestedBy string, by *store.User) (int64, error) {
	_, g, err := s.loadWorkflow(ws, workflow.PR)
	if err != nil {
		return 0, err
	}
	var ev *workflow.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == eventNode && g.Nodes[i].Type == workflow.PRFollowUp {
			ev = &g.Nodes[i]
			break
		}
	}
	if ev == nil {
		return 0, errors.New("no linked PR Follow-up block found on the Pull Request workflow canvas")
	}
	it, err := s.loadItem(ctx, ws, workflow.PR, number)
	if err != nil {
		return 0, err
	}
	s.refreshIndexedItem(ctx, ws, it)
	rs := &runState{ws: ws, g: g, it: it, builtIn: it.values(ws), tags: map[string]string{}, by: by}
	rs.builtIn["repo:opt_out"] = s.optOut(ws)
	rs.builtIn["run:question"] = question
	rs.builtIn["run:requested_by"] = requestedBy
	if c, cerr := s.st.CaseByNumber(ws.ID, number); cerr == nil {
		if rs.tags, err = s.st.CaseValues(c.UUID); err != nil {
			return 0, err
		}
		restoreRunPatch(rs)
	}
	if c, cerr := s.st.Charter(ws.ID, 0); cerr == nil {
		rs.builtIn["charter"] = c.Body
	}
	rs.builtIn["machines"] = s.machinesSummary(ws)
	graphBytes, _ := json.Marshal(g)
	ids := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		ids = append(ids, n.ID)
	}
	trigBytes, _ := json.Marshal(followUpTrigger{Question: question, RequestedBy: requestedBy})
	excerpt := strings.Join(strings.Fields(question), " ")
	if len(excerpt) > 120 {
		excerpt = excerpt[:117] + "…"
	}
	r := store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.PR,
		EventNode:   eventNode,
		Item:        number,
		HeadSHA:     "", // follow-up investigations never alter ReviewedSHA or review round count
		TriggerData: string(trigBytes),
		Graph:       string(graphBytes),
		Note:        fmt.Sprintf("Frontier follow-up requested by %s: %s", requestedBy, excerpt),
	}
	id, queued, err := s.admit(r, ids, by)
	if err != nil {
		return 0, err
	}
	if queued {
		return id, nil
	}
	run, err := s.st.WorkflowRun(id)
	if err != nil {
		s.st.FinishWorkflowRun(id, "failed")
		s.releaseSlot(id)
		return 0, err
	}
	rs.run = run
	s.launch(rs)
	return id, nil
}

// findTestingEventNode returns the node ID and graph of a linked Testing canvas event block
// (workflow.TestRequested or workflow.TestRecommended) on ws's live Testing workflow, or "" when
// none is configured (canvas-first opt-in).
func (s *Server) findTestingEventNode(ws *store.Workspace, eventType string) (string, workflow.Graph) {
	if ws == nil {
		return "", workflow.Graph{}
	}
	wf, err := s.st.Workflow(ws.ID, workflow.Testing)
	if err != nil || wf == nil || !wf.Live || wf.Graph == "" {
		return "", workflow.Graph{}
	}
	var g workflow.Graph
	if json.Unmarshal([]byte(wf.Graph), &g) != nil {
		return "", workflow.Graph{}
	}
	linked := map[string]bool{}
	for _, l := range g.Links {
		linked[l.From] = true
	}
	for _, n := range g.Nodes {
		if n.Type == eventType && linked[n.ID] {
			return n.ID, g
		}
	}
	return "", g
}

// startTestingWorkflow starts a decoupled live workflow run on the workspace's dedicated Testing
// canvas (kind="testing") for PR number. It loads the PR's durable case file and canonical
// test recommendation into {test:recommendation}, passes optional steering note & requester via
// {run:question} and {run:requested_by}, and never blocks or alters the PR's review run state.
func (s *Server) startTestingWorkflow(ctx context.Context, ws *store.Workspace, eventNode string, number int, note, requestedBy string, by *store.User) (int64, error) {
	_, g, err := s.loadWorkflow(ws, workflow.Testing)
	if err != nil {
		return 0, err
	}
	var ev *workflow.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == eventNode && (g.Nodes[i].Type == workflow.TestRequested || g.Nodes[i].Type == workflow.TestRecommended) {
			ev = &g.Nodes[i]
			break
		}
	}
	if ev == nil {
		return 0, errors.New("no linked Testing event block found on the Testing workflow canvas")
	}
	it, err := s.loadItem(ctx, ws, workflow.Testing, number)
	if err != nil {
		return 0, err
	}
	s.refreshIndexedItem(ctx, ws, it)
	rs := &runState{ws: ws, g: g, it: it, builtIn: it.values(ws), tags: map[string]string{}, by: by}
	rs.builtIn["repo:opt_out"] = s.optOut(ws)
	rs.builtIn["run:question"] = note
	rs.builtIn["run:requested_by"] = requestedBy
	if c, cerr := s.st.CaseByNumber(ws.ID, number); cerr == nil {
		if rs.tags, err = s.st.CaseValues(c.UUID); err != nil {
			return 0, err
		}
		restoreRunPatch(rs)
	}
	if qs, qerr := s.st.GetPRQueueState(ws.ID, number); qerr == nil && qs != nil && strings.TrimSpace(qs.TestRecommendation) != "" {
		rs.builtIn["test:recommendation"] = strings.TrimSpace(qs.TestRecommendation)
	} else if rec := strings.TrimSpace(rs.tags["merge_queue:test_recommendation"]); rec != "" {
		rs.builtIn["test:recommendation"] = rec
	} else if rec := strings.TrimSpace(rs.tags["pre_test_report.report"]); rec != "" {
		rs.builtIn["test:recommendation"] = rec
	}
	if c, cerr := s.st.Charter(ws.ID, 0); cerr == nil {
		rs.builtIn["charter"] = c.Body
	}
	rs.builtIn["machines"] = s.machinesSummary(ws)
	graphBytes, _ := json.Marshal(g)
	ids := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		ids = append(ids, n.ID)
	}
	trigBytes, _ := json.Marshal(followUpTrigger{Question: note, RequestedBy: requestedBy})
	headSHA := ""
	if it.pr != nil {
		headSHA = it.pr.HeadSHA
	}
	runNote := "Testing recommended by PR review"
	if ev.Type == workflow.TestRequested {
		runNote = fmt.Sprintf("Sent to Testing by %s", requestedBy)
		if excerpt := strings.Join(strings.Fields(note), " "); excerpt != "" {
			if len(excerpt) > 120 {
				excerpt = excerpt[:117] + "…"
			}
			runNote += ": " + excerpt
		}
	}
	r := store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.Testing,
		EventNode:   eventNode,
		Item:        number,
		HeadSHA:     headSHA,
		TriggerData: string(trigBytes),
		Graph:       string(graphBytes),
		Note:        runNote,
	}
	id, queued, err := s.admit(r, ids, by)
	if err != nil {
		return 0, err
	}
	if queued {
		return id, nil
	}
	run, err := s.st.WorkflowRun(id)
	if err != nil {
		s.st.FinishWorkflowRun(id, "failed")
		s.releaseSlot(id)
		return 0, err
	}
	rs.run = run
	s.launch(rs)
	return id, nil
}

// graphHasLinkedMergeQueue reports whether g contains at least one main review MergeQueue node
// (ReviewReport != "") with an incoming link.
func graphHasLinkedMergeQueue(g workflow.Graph) bool {
	hasIncoming := map[string]bool{}
	for _, l := range g.Links {
		hasIncoming[l.To] = true
	}
	for _, n := range g.Nodes {
		if n.Type != workflow.MergeQueue || !hasIncoming[n.ID] {
			continue
		}
		if mq, err := workflow.SettingsOf(n, workflow.DefaultMergeQueue()); err == nil && strings.TrimSpace(mq.ReviewReport) != "" {
			return true
		}
	}
	return false
}

// mergeQueueConfig returns the active Discord merge-queue channel, maintainer role ID, and non-bot
// chat purge window (hours; 0 = disabled) for wsID. It reads the workspace's PR canvas linked
// review MergeQueue block first (canvas-first), ignoring follow-up-only MergeQueue blocks and
// falling back to legacy Workspace Settings only when no linked review MergeQueue block exists.
func (s *Server) mergeQueueConfig(wsID int64) (channelID, roleID string, purgeHours int, fromCanvas bool) {
	if wf, err := s.st.Workflow(wsID, workflow.PR); err == nil && wf != nil && wf.Graph != "" {
		var g workflow.Graph
		if json.Unmarshal([]byte(wf.Graph), &g) == nil {
			hasIncoming := map[string]bool{}
			for _, l := range g.Links {
				hasIncoming[l.To] = true
			}
			for _, n := range g.Nodes {
				if n.Type != workflow.MergeQueue || !hasIncoming[n.ID] {
					continue
				}
				mq, err := workflow.SettingsOf(n, workflow.DefaultMergeQueue())
				if err != nil || strings.TrimSpace(mq.ReviewReport) == "" {
					continue
				}
				if !wf.Live || mq.Trial {
					return "", strings.TrimSpace(mq.MaintainerRoleID), 0, true
				}
				return strings.TrimSpace(mq.DiscordChannel), strings.TrimSpace(mq.MaintainerRoleID), mq.ChatPurgeHours, true
			}
		}
	}
	ch, _, role := s.st.DiscordMergeChannel(wsID)
	if ch == "" {
		return "", role, 0, false
	}
	return ch, role, 24, false
}

// firstCleanModel extracts a single model string from input.model even when a multi-source Junction
// formatted it with "## Block Name\n\nmodel" sections.
func firstCleanModel(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "(did not run") {
			continue
		}
		return line
	}
	return ""
}

// mergeQueueStep writes canonical pr_queue_state + merge_queue:* case values from explicit canvas
// bindings so /merge-ready and Discord cards never rely on hardcoded upstream block names or
// workflow_runs.status guessing. Supports main review publishing as well as three non-destructive
// additive modes (when ReviewReport is blank):
//   - FollowUp: appends a collapsible Frontier Follow-up drawer (PR Follow-up)
//   - TestRecommendation: attaches the durable risk-based test recommendation (Experimental · Testing)
//   - TestReport: attaches a completed hardware/regression test report (Testing canvas)
func (s *Server) mergeQueueStep(ctx context.Context, rs *runState, n workflow.Node, mq workflow.MergeQueueSettings, values map[string]string) stepOutcome {
	if rs.stopped() {
		return stepOutcome{err: rs.errStopped()}
	}
	render := func(tmpl string) string {
		if strings.TrimSpace(tmpl) == "" {
			return ""
		}
		return strings.TrimSpace(workflow.Render(tmpl, values))
	}
	reviewReport := render(mq.ReviewReport)
	reviewSummary := render(mq.ReviewSummary)
	// Never let a raw full review report shadow the concise Post summary / Re-review summary
	// (e.g. when Final review has ClosingNone so {input.summary} == {input.report}).
	if reviewSummary != "" && reviewSummary == reviewReport {
		reviewSummary = ""
	}
	hasReviewReport := strings.TrimSpace(mq.ReviewReport) != ""
	hasValueProp := strings.TrimSpace(mq.ValueProp) != ""
	hasMergeRisk := strings.TrimSpace(mq.MergeRisk) != ""
	hasAuthorContext := strings.TrimSpace(mq.AuthorContext) != ""
	hasTestRec := strings.TrimSpace(mq.TestRecommendation) != ""
	hasTestReport := strings.TrimSpace(mq.TestReport) != ""
	hasFollowUp := strings.TrimSpace(mq.FollowUp) != ""

	valueProp := render(mq.ValueProp)
	mergeRisk := render(mq.MergeRisk)
	authorContext := render(mq.AuthorContext)
	testRec := render(mq.TestRecommendation)
	testReport := render(mq.TestReport)
	modelName := firstCleanModel(values["input.model"])
	headSHA := strings.TrimSpace(rs.run.HeadSHA)
	if headSHA == "" && rs.it != nil && rs.it.pr != nil {
		headSHA = strings.TrimSpace(rs.it.pr.HeadSHA)
	}
	nowUTC := s.clockNow().UTC()

	if rs.run.DryRun {
		return stepOutcome{port: "out", output: "Merge Queue updated (dry run: not persisted)", note: "dry run: no Discord sync"}
	}
	c, err := s.runCase(rs)
	if errors.Is(err, store.ErrNotFound) {
		c, err = s.caseForRun(rs)
	}
	if err != nil {
		return stepOutcome{err: err}
	}

	// Helper to fire an optional live Testing canvas TestRecommended trigger once a PR review
	// publishes a non-empty test recommendation (never re-triggered from a Testing run itself).
	maybeTriggerTestRecommended := func() {
		if testRec == "" || rs.run.Kind == workflow.Testing || rs.run.Item <= 0 {
			return
		}
		evID, _ := s.findTestingEventNode(rs.ws, workflow.TestRecommended)
		if evID == "" {
			return
		}
		go func(ws *store.Workspace, ev string, num int) {
			tctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			if _, terr := s.startTestingWorkflow(tctx, ws, ev, num, "", "Autobot", nil); terr != nil {
				log.Printf("testing trigger (%s #%d): %v", ws.Name, num, terr)
			}
		}(rs.ws, evID, rs.run.Item)
	}

	// 1. Additive Follow-up mode: append to merge_ready:followups without overwriting the main review.
	if hasFollowUp {
		ans := render(mq.FollowUp)
		if ans != "" {
			q := strings.TrimSpace(values["run:question"])
			if q == "" {
				q = workflow.DisplayName(n)
			}
			entry := frontierFollowUp{
				RunID:      rs.run.ID,
				Question:   q,
				AskedBy:    strings.TrimSpace(values["run:requested_by"]),
				Model:      modelName,
				Status:     "done",
				Answer:     ans,
				FinishedAt: nowUTC,
			}
			if err := s.upsertFollowUp(c.UUID, n.ID, entry); err != nil {
				return stepOutcome{err: err}
			}
		}
		if !hasReviewReport && !hasTestRec && !hasTestReport {
			return stepOutcome{port: "out", output: "Appended Frontier Follow-up to Merge Ready", note: "follow-up appended to scorecard; existing review preserved"}
		}
	}

	// 2. Additive Test Recommendation / Test Report mode (ReviewReport blank): update ONLY the
	// testing projection columns without touching review verdict, reviewed_sha, or run_id.
	if !hasReviewReport {
		var notes []string
		if hasTestRec {
			if err := s.st.SetPRQueueTestRecommendation(rs.ws.ID, rs.run.Item, c.UUID, headSHA, testRec); err != nil {
				return stepOutcome{err: err}
			}
			if err := s.st.SetCaseValue(c.UUID, "merge_queue:test_recommendation", testRec, n.ID); err != nil {
				return stepOutcome{err: err}
			}
			notes = append(notes, "test recommendation updated")
			maybeTriggerTestRecommended()
		}
		if hasTestReport {
			if err := s.st.SetPRQueueTestReport(rs.ws.ID, rs.run.Item, c.UUID, headSHA, testReport); err != nil {
				return stepOutcome{err: err}
			}
			if err := s.st.SetCaseValue(c.UUID, "merge_queue:test_report", testReport, n.ID); err != nil {
				return stepOutcome{err: err}
			}
			notes = append(notes, "test report updated")
			if !mq.Trial && !s.facts(ctx, rs.ws).private {
				if ch, _, _, _ := s.mergeQueueConfig(rs.ws.ID); ch != "" || strings.TrimSpace(mq.DiscordChannel) != "" {
					nctx, cancel := context.WithTimeout(ctx, 25*time.Second)
					defer cancel()
					s.notifyMergeReady(nctx, rs)
				}
			}
		}
		return stepOutcome{port: "out", output: "Published to Merge Ready (" + strings.Join(notes, ", ") + ")", note: "existing review preserved"}
	}

	// 3. Main review mode: atomically upsert pr_queue_state + mirror case_values for tags/compat.
	hasFreshCommit := headSHA != ""
	if err := s.st.UpsertPRQueueReview(rs.ws.ID, rs.run.Item, store.PRQueueReviewUpdate{
		CaseUUID:              c.UUID,
		ReviewedSHA:           headSHA,
		RunID:                 rs.run.ID,
		ReviewedAt:            nowUTC,
		ReviewSummary:         reviewSummary,
		ReviewReport:          reviewReport,
		HasValueProp:          hasValueProp,
		ValueProp:             valueProp,
		HasMergeRisk:          hasMergeRisk,
		MergeRisk:             mergeRisk,
		HasAuthorContext:      hasAuthorContext,
		AuthorContext:         authorContext,
		Model:                 modelName,
		HasTestRecommendation: hasTestRec,
		TestRecommendation:    testRec,
		HasTestReport:         hasTestReport,
		TestReport:            testReport,
	}); err != nil {
		return stepOutcome{err: err}
	}
	type binding struct {
		key        string
		configured bool
		val        string
	}
	bindings := []binding{
		{"merge_queue:review_report", true, reviewReport},
		{"merge_queue:review_summary", true, reviewSummary},
		{"merge_queue:value_prop", hasValueProp, valueProp},
		{"merge_queue:merge_risk", hasMergeRisk, mergeRisk},
		{"merge_queue:author_context", hasAuthorContext, authorContext},
		{"merge_queue:test_recommendation", hasTestRec, testRec},
		{"merge_queue:test_report", hasTestReport, testReport},
		{"merge_queue:model", true, modelName},
		{"merge_queue:reviewed_sha", hasFreshCommit, headSHA},
		{"merge_queue:run_id", hasFreshCommit && rs.run.ID > 0, strconv.FormatInt(rs.run.ID, 10)},
		{"merge_queue:reviewed_at", hasFreshCommit, strconv.FormatInt(nowUTC.Unix(), 10)},
	}
	for _, b := range bindings {
		if !b.configured {
			continue
		}
		if err := s.st.SetCaseValue(c.UUID, b.key, b.val, n.ID); err != nil {
			return stepOutcome{err: err}
		}
	}
	if hasTestRec {
		maybeTriggerTestRecommended()
	}
	if mq.Trial {
		return stepOutcome{port: "out", output: "Published to Merge Ready (trial: Discord skipped)", note: "trial mode: web Merge Ready updated, Discord skipped"}
	}
	if strings.TrimSpace(mq.DiscordChannel) != "" && !s.facts(ctx, rs.ws).private {
		nctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		s.notifyMergeReady(nctx, rs)
		rs.mergeQueueNotified.Store(true)
		return stepOutcome{port: "out", output: "Published to Merge Ready + Discord channel " + mq.DiscordChannel, note: "web Merge Ready and Discord channel updated"}
	}
	return stepOutcome{port: "out", output: "Published to Merge Ready", note: "web Merge Ready updated"}
}

// discordDMStep sends a Discord direct message to the PR/issue author using their linked Discord
// handle via the workspace's attached Discord bot.
func (s *Server) discordDMStep(ctx context.Context, rs *runState, n workflow.Node, dm workflow.DiscordDMSettings, values map[string]string) stepOutcome {
	if rs.stopped() {
		return stepOutcome{err: rs.errStopped()}
	}
	text := strings.TrimSpace(workflow.Render(dm.Message, values))
	if text == "" {
		return stepOutcome{err: errors.New("the DM message came out empty")}
	}
	if dm.Trial || rs.run.DryRun {
		wroteCase := false
		if rs.run.DryRun {
			if err := s.writeEntry(rs, n, "**Would send Discord DM to @"+rs.it.author+":**\n\n"+text, true); err != nil {
				return stepOutcome{err: err}
			}
			wroteCase = true
		} else if _, cerr := s.runCase(rs); cerr == nil {
			if err := s.writeEntry(rs, n, "**Would send Discord DM to @"+rs.it.author+":**\n\n"+text, true); err != nil {
				return stepOutcome{err: err}
			}
			wroteCase = true
		}
		note := "trial run: DM not sent"
		if rs.run.DryRun {
			note = "dry run: written to dry case file, DM not sent"
		} else if wroteCase {
			note = "trial run: written to case file, DM not sent"
		}
		return stepOutcome{port: "out", output: text, note: note}
	}
	if s.facts(ctx, rs.ws).private {
		return stepOutcome{port: "out", output: text, note: "private repository: Discord DM skipped"}
	}
	sent := s.sendAuthorDiscordDM(ctx, rs.ws, rs.it.author, "", rs.it.body, text)
	if !sent {
		return stepOutcome{port: "out", output: text, note: "author has no linked Discord handle or DMs closed; skipped"}
	}
	return stepOutcome{port: "out", output: text, note: "sent Discord DM to @" + rs.it.author}
}

// closePRStep closes the PR on GitHub (first verifying permission/success), optionally posts a
// closing comment, marks the item closed in the local index, and removes its Merge Queue card.
func (s *Server) closePRStep(ctx context.Context, rs *runState, n workflow.Node, cp workflow.ClosePRSettings, values map[string]string) stepOutcome {
	if rs.stopped() {
		return stepOutcome{err: rs.errStopped()}
	}
	if rs.run.Kind != workflow.PR || rs.it == nil || rs.it.number <= 0 {
		return stepOutcome{err: errors.New("Close PR only works on pull request workflows")}
	}
	comment := ""
	if strings.TrimSpace(cp.Comment) != "" {
		comment = strings.TrimSpace(workflow.Render(cp.Comment, values))
	}
	if cp.Trial || rs.run.DryRun {
		preview := fmt.Sprintf("**Would close PR #%d**", rs.it.number)
		if comment != "" {
			preview += "\n\n" + comment
		}
		wroteCase := false
		if rs.run.DryRun {
			if err := s.writeEntry(rs, n, preview, true); err != nil {
				return stepOutcome{err: err}
			}
			wroteCase = true
		} else if _, cerr := s.runCase(rs); cerr == nil {
			if err := s.writeEntry(rs, n, preview, true); err != nil {
				return stepOutcome{err: err}
			}
			wroteCase = true
		}
		note := "trial run: PR not closed"
		if rs.run.DryRun {
			note = "dry run: written to dry case file, PR not closed"
		} else if wroteCase {
			note = "trial run: written to case file, PR not closed"
		}
		return stepOutcome{port: "out", output: preview, note: note}
	}
	token, err := s.token(rs.ws)
	if err != nil {
		return stepOutcome{err: err}
	}
	if token == "" {
		return stepOutcome{err: errors.New("closing a PR needs the workspace's GitHub identity: set it in Settings")}
	}
	if err := s.gh.ClosePullRequest(ctx, token, rs.ws.Name, rs.it.number); err != nil {
		return stepOutcome{err: err, transient: github.IsTransient(err)}
	}
	note := fmt.Sprintf("closed PR #%d on GitHub", rs.it.number)
	if comment != "" {
		if _, url, cerr := s.gh.Comment(ctx, token, rs.ws.Name, rs.it.number, comment); cerr != nil {
			log.Printf("close_pr comment (%s #%d): %v", rs.ws.Name, rs.it.number, cerr)
			note += " (closing comment failed: " + cerr.Error() + ")"
		} else {
			note += "; posted " + url
		}
	}
	_ = s.st.MarkItemClosed(rs.ws.ID, rs.it.number)
	_ = s.st.AddEvent(rs.ws.ID, nil, fmt.Sprintf("closed pull request #%d via workflow (%s)", rs.it.number, workflow.DisplayName(n)))
	s.removeMergeForumPost(ctx, rs.ws, rs.it.number, "", "Closed via workflow ("+workflow.DisplayName(n)+")")
	return stepOutcome{port: "out", output: note, note: note}
}

// conflictWatchState tracks merge-conflict detection and per-node fire timestamps for one PR in
// settings (`conflict_watch/<wsID>`) so scanning unreviewed conflicted PRs never opens bogus case files.
type conflictWatchEntry struct {
	SHA         string            `json:"sha"`
	FirstSeenAt string            `json:"first_seen_at"`
	FiredAt     map[string]string `json:"fired_at,omitempty"` // nodeID or tag -> RFC3339 timestamp for SHA
}

func (s *Server) loadConflictWatch(wsID int64) map[int]conflictWatchEntry {
	key := fmt.Sprintf("conflict_watch/%d", wsID)
	raw, err := s.st.Setting(key)
	if err != nil || strings.TrimSpace(raw) == "" {
		return map[int]conflictWatchEntry{}
	}
	var out map[int]conflictWatchEntry
	if json.Unmarshal([]byte(raw), &out) != nil || out == nil {
		return map[int]conflictWatchEntry{}
	}
	return out
}

func (s *Server) saveConflictWatch(wsID int64, m map[int]conflictWatchEntry) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = s.st.SetSetting(fmt.Sprintf("conflict_watch/%d", wsID), string(b))
}

// scanCanvasPRConflicts evaluates all linked PR Conflict event blocks on ws's live PR canvas using
// a single GraphQL OpenPRConflicts scan. No invisible mutations happen outside the canvas: if a
// workspace has no linked pr_conflict blocks, nothing is fired.
func (s *Server) scanCanvasPRConflicts(ctx context.Context, ws *store.Workspace) {
	if ws == nil || s.st.MaintenanceMode(ws.ID) {
		return
	}
	wf, err := s.st.Workflow(ws.ID, workflow.PR)
	if err != nil || wf == nil || !wf.Live || wf.Graph == "" {
		return
	}
	var g workflow.Graph
	if json.Unmarshal([]byte(wf.Graph), &g) != nil {
		return
	}
	linked := map[string]bool{}
	for _, l := range g.Links {
		linked[l.From] = true
	}
	var conflictNodes []workflow.Node
	for _, n := range g.Nodes {
		if n.Type == workflow.PRConflict && linked[n.ID] {
			conflictNodes = append(conflictNodes, n)
		}
	}
	if len(conflictNodes) == 0 {
		return
	}
	token, err := s.token(ws)
	if err != nil || token == "" {
		return
	}
	prs, err := s.gh.OpenPRConflicts(ctx, token, ws.Name)
	if err != nil {
		log.Printf("pr_conflict scan (%s): %v", ws.Name, err)
		return
	}
	now := s.clockNow()
	nowStr := now.UTC().Format(time.RFC3339)
	optOut := strings.TrimSpace(s.optOut(ws))
	watch := s.loadConflictWatch(ws.ID)
	openSet := map[int]bool{}
	for _, pr := range prs {
		if pr.Number > 0 {
			openSet[pr.Number] = true
		}
	}
	dirty := false

	// Track per-node sweep caps.
	firedCount := map[string]int{}
	outNames := g.OutputNames(workflow.PR)

	for _, pr := range prs {
		if ctx.Err() != nil {
			break
		}
		if pr.Number <= 0 || pr.HeadSHA == "" {
			continue
		}
		switch pr.Mergeable {
		case "MERGEABLE":
			if _, had := watch[pr.Number]; had {
				delete(watch, pr.Number)
				dirty = true
			}
			// Also clear legacy case_values conflict timers if a case exists.
			if c, cerr := s.st.CaseByNumber(ws.ID, pr.Number); cerr == nil && c != nil {
				vals, _ := s.st.CaseValues(c.UUID)
				for _, k := range []string{"conflict_first_seen_sha", "conflict_first_seen_at", "rebase_requested_sha", "rebase_requested_at", "auto_close_failed_sha"} {
					if vals[k] != "" {
						_ = s.st.SetCaseValue(c.UUID, k, "", "rebase")
					}
				}
			}
		case "CONFLICTING":
			ent := watch[pr.Number]
			if !strings.EqualFold(ent.SHA, pr.HeadSHA) {
				ent = conflictWatchEntry{SHA: pr.HeadSHA, FirstSeenAt: nowStr, FiredAt: map[string]string{}}
				watch[pr.Number] = ent
				dirty = true
			}
			if ent.FiredAt == nil {
				ent.FiredAt = map[string]string{}
			}
			firstSeen, perr := time.Parse(time.RFC3339, ent.FirstSeenAt)
			if perr != nil {
				firstSeen = now
			}
			for _, n := range conflictNodes {
				ev, eerr := workflow.EventSettingsOf(n)
				if eerr != nil {
					continue
				}
				if pr.Draft && !ev.IncludeDrafts {
					continue
				}
				if optOut != "" && workflow.Stops(pr.Body, optOut) {
					continue
				}
				maxCap := ev.ConflictMaxPerSweep
				if maxCap <= 0 {
					maxCap = maxHerdActionsSweep
				}
				if firedCount[n.ID] >= maxCap {
					continue
				}
				if ent.FiredAt[n.ID] != "" {
					continue
				}
				// Determine start clock: either first conflict detection or a prior conflict node/tag timestamp.
				baseTime := firstSeen
				if after := strings.TrimSpace(ev.ConflictAfterTag); after != "" {
					ts := ent.FiredAt[after]
					if ts == "" {
						// Also match by node name slug or legacy rebase_requested_at on the same SHA.
						for k, v := range ent.FiredAt {
							if strings.EqualFold(k, after) || strings.EqualFold(outNames[k], after) {
								ts = v
								break
							}
						}
					}
					if ts == "" {
						if c, cerr := s.st.CaseByNumber(ws.ID, pr.Number); cerr == nil && c != nil {
							vals, _ := s.st.CaseValues(c.UUID)
							if strings.EqualFold(vals["rebase_requested_sha"], pr.HeadSHA) && vals["rebase_requested_at"] != "" {
								ts = vals["rebase_requested_at"]
							}
						}
					}
					if ts == "" {
						continue
					}
					parsed, terr := time.Parse(time.RFC3339, ts)
					if terr != nil {
						continue
					}
					baseTime = parsed
				}
				delay := time.Duration(ev.ConflictAfterHours) * time.Hour
				if now.Sub(baseTime) < delay {
					continue
				}
				if active, _ := s.st.ItemHasActiveRun(ws.ID, workflow.PR, pr.Number); active {
					continue
				}
				// Respect comment-level opt-out tags (#autobot:ignore by author or maintainer) before firing.
				if optOut != "" {
					comments, cerr := s.gh.Comments(ctx, token, ws.Name, pr.Number)
					if cerr != nil {
						continue
					}
					checkItem := &item{kind: workflow.PR, number: pr.Number, body: pr.Body, author: pr.Author, comments: comments}
					if s.optedOutBy(ctx, ws, g, n.ID, checkItem) != "" {
						continue
					}
				}
				if _, serr := s.startWorkflow(ctx, ws, workflow.PR, n.ID, pr.Number, false, nil); serr != nil {
					log.Printf("pr_conflict start (%s #%d node %s): %v", ws.Name, pr.Number, n.ID, serr)
					continue
				}
				ent.FiredAt[n.ID] = nowStr
				if tag := workflow.Slug(workflow.DisplayName(n)); tag != "" {
					ent.FiredAt[tag] = nowStr
				}
				watch[pr.Number] = ent
				dirty = true
				firedCount[n.ID]++
			}
		}
	}
	// Prune closed PRs from conflict watch map only when the scan saw every open PR without timing out
	// (OpenPRConflicts fetches up to 100 PRs; repos with >=100 open PRs keep existing timers intact).
	if ctx.Err() == nil && len(prs) < 100 {
		for num := range watch {
			if !openSet[num] {
				delete(watch, num)
				dirty = true
			}
		}
	}
	if dirty {
		s.saveConflictWatch(ws.ID, watch)
	}
}
