package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

// graphHasLinkedMergeQueue reports whether g contains at least one MergeQueue node with an incoming link.
func graphHasLinkedMergeQueue(g workflow.Graph) bool {
	hasIncoming := map[string]bool{}
	for _, l := range g.Links {
		hasIncoming[l.To] = true
	}
	for _, n := range g.Nodes {
		if n.Type == workflow.MergeQueue && hasIncoming[n.ID] {
			return true
		}
	}
	return false
}

// mergeQueueConfig returns the active Discord merge-queue channel, maintainer role ID, and non-bot
// chat purge window (hours; 0 = disabled) for wsID. It reads the workspace's PR canvas linked
// MergeQueue block first (canvas-first), falling back to legacy Workspace Settings only when no
// linked MergeQueue block exists on the PR canvas.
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
				if err != nil {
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

// mergeQueueStep writes canonical merge_queue:* case values from explicit canvas bindings so
// /merge-ready and Discord cards never rely on hardcoded upstream block names, and flags the run
// so drive() runs a single post-FinishWorkflowRun Discord merge-channel synchronization.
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
	// Overwrite every configured binding (clearing stale values from prior rounds if empty),
	// while leaving unconfigured optional bindings untouched (except review_summary which clears
	// any stale full-report override when unset or identical to reviewReport).
	type binding struct {
		key        string
		configured bool
		val        string
	}
	bindings := []binding{
		{"merge_queue:review_report", strings.TrimSpace(mq.ReviewReport) != "", reviewReport},
		{"merge_queue:review_summary", true, reviewSummary},
		{"merge_queue:value_prop", strings.TrimSpace(mq.ValueProp) != "", render(mq.ValueProp)},
		{"merge_queue:merge_risk", strings.TrimSpace(mq.MergeRisk) != "", render(mq.MergeRisk)},
		{"merge_queue:author_context", strings.TrimSpace(mq.AuthorContext) != "", render(mq.AuthorContext)},
		{"merge_queue:test_report", strings.TrimSpace(mq.TestReport) != "", render(mq.TestReport)},
		{"merge_queue:model", true, firstCleanModel(values["input.model"])},
	}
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
	for _, b := range bindings {
		if !b.configured {
			continue
		}
		if err := s.st.SetCaseValue(c.UUID, b.key, b.val, n.ID); err != nil {
			return stepOutcome{err: err}
		}
	}
	if mq.Trial {
		return stepOutcome{port: "out", output: "Published to Merge Ready (trial: Discord skipped)", note: "trial mode: web Merge Ready updated, Discord skipped"}
	}
	if strings.TrimSpace(mq.DiscordChannel) != "" && !s.facts(ctx, rs.ws).private {
		rs.syncMergeReady.Store(true)
		return stepOutcome{port: "out", output: "Published to Merge Ready + Discord channel " + mq.DiscordChannel, note: "web Merge Ready updated; Discord sync queued on run completion"}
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
