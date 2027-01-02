package store

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReviewedModel summarizes one distinct model that executed non-dry agent or external review steps on a PR.
type ReviewedModel struct {
	Model    string
	Roles    []string // e.g. ["External Re-review"] or ["Code correctness", "Gates and contracts"]
	Frontier bool     // true when this model completed an ExternalReview frontier job on this PR
}

// MergeReadyItem holds local database facts about an open non-draft PR with a case file, for
// the Merge Ready dashboard and low-noise Discord alerts.
type MergeReadyItem struct {
	WorkspaceID         int64
	WorkspaceName       string
	Number              int
	Title               string
	Author              string
	AuthorDiscord       string // parsed from PR body (e.g. "Discord: jcartu") or author's recent PRs
	Association         string // GitHub author_association (FIRST_TIME_CONTRIBUTOR, CONTRIBUTOR, MEMBER, OWNER, ...)
	HeadSHA             string
	BaseRef             string
	Additions           int
	Deletions           int
	CreatedAt           time.Time
	UpdatedAt           time.Time
	Labels              []string
	Files               []ItemFile
	CaseUUID            string
	ExploreSummary      string // case_values['explore.summary'] (author context + motivation)
	ReviewReport        string // re_review.report else final_review.report
	ReviewSummary       string // re_review_summary else post_summary
	ValueProp           string // value_proposition.report else value_proposition.summary else value_proposition
	ValuePropPageUUID   string // published.uuid for value_proposition.report, if published
	MergeRisk           string // case_values['merge_risk']
	MergeRiskConfidence string // case_values['merge_risk.confidence']
	FinalModel          string // re_review.model else final_review.model
	ReviewedSHA         string // head_sha of the latest completed non-dry PR workflow run
	LatestRunID         int64
	RunCount            int // total completed non-dry PR workflow runs on this PR
	ReviewedAt          time.Time
	Models              []ReviewedModel
	TestRecommendation    string // durable risk-based test recommendation summary (Experimental · Testing)
	TestRecommendationSHA string // head_sha that TestRecommendation applies to
	TestEngineerReport    string // canonical test_report (from Testing canvas) else test_engineer.report
	TestReportSHA         string // head_sha that TestEngineerReport applies to
	TestOutcome           string // canonical parsed outcome from TestReport ("passed", "failed", or "")
	PostTestRisk          string // canonical post-test risk ("low", "medium", "medium_high", "high", "do_not_merge", or "")
	TestRunID             int64  // latest test_runs.id matching this PR's head_sha, if any
	TestRunState          string // passed, failed, running, queued, error
	TestRunSummary        string
	ActiveTestRunID       int64  // active Testing workflow run (kind='testing', status queued/running), if any
	ActiveTestRunStatus   string
	RebaseRequestedSHA    string // head_sha on which Autobot already asked the author to rebase
	FollowUpsRaw          string // JSON array in case_values['merge_ready:followups']
	OwnerDecisionSHA      string // head_sha on which a maintainer recorded an explicit owner decision
	OwnerBriefRaw         string // JSON cache in case_values['merge_ready:owner_brief']
	PatchOverviewRaw      string // JSON cache in case_values['merge_ready:patch_overview'] (Ready-to-Merge plain-English overview)
	MergeApprovedRaw      string // JSON in case_values['merge_ready:merge_approved'] (SHA-bound owner merge approval)
	CloseQueuedRaw        string // JSON in case_values['merge_ready:close_queued'] (SHA-bound owner close selection)
	TestingRequiredRaw    string // JSON in case_values['merge_ready:testing_required'] (SHA-bound maintainer testing request)
	NeedsOwnerDecision    bool   // true when the latest review report flags missing owner/maintainer sign-off
}

// applyPRQueueState reconciles the canonical pr_queue_state projection onto it. Shared by both
// MergeReadyPRs (full=false, 320-char review snippets) and EnrichMergeReadyItem (full=true) so
// batch and single-PR views never diverge on freshness, verdict, or testing state.
func applyPRQueueState(it *MergeReadyItem, qs PRQueueState, maxDoneRunID int64, countPendingRun, full bool) {
	if qs.ReviewReport != "" {
		it.ReviewReport = qs.ReviewReport
		// Clear any stale legacy post_summary/re_review_summary when canonical pr_queue_state has
		// an explicit review report with an empty review_summary.
		it.ReviewSummary = qs.ReviewSummary
	} else if qs.ReviewSummary != "" {
		it.ReviewSummary = qs.ReviewSummary
	}
	if qs.ReviewedSHA != "" {
		// pr_queue_state.reviewed_sha is authoritative: a later non-publishing done run (e.g. a
		// branch that never reached Merge Queue) must NEVER certify an older review as fresh.
		it.ReviewedSHA = qs.ReviewedSHA
		if qs.RunID > 0 {
			it.LatestRunID = qs.RunID
			if countPendingRun && qs.RunID > maxDoneRunID {
				it.RunCount++
			}
		}
		if !qs.ReviewedAt.IsZero() {
			it.ReviewedAt = qs.ReviewedAt
		}
	}
	// pr_queue_state is authoritative for testing artifacts whenever a row exists, so clearing
	// test_recommendation / test_report on a new commit can never be resurrected by stale case_values.
	it.TestRecommendation = qs.TestRecommendation
	it.TestRecommendationSHA = qs.TestRecommendationSHA
	it.TestEngineerReport = qs.TestReport
	it.TestReportSHA = qs.TestReportSHA
	it.TestOutcome = qs.TestOutcome
	it.PostTestRisk = qs.PostTestRisk
	if !full {
		return
	}
	if qs.ValueProp != "" {
		it.ValueProp = qs.ValueProp
	}
	if qs.MergeRisk != "" {
		it.MergeRisk = strings.TrimSpace(qs.MergeRisk)
	}
	if qs.AuthorContext != "" {
		it.ExploreSummary = qs.AuthorContext
	}
	if qs.Model != "" {
		it.FinalModel = qs.Model
	}
}

// MarkItemMerged updates the local index row for a PR right after Autobot merges it on GitHub so
// dashboards reflect the merge immediately without waiting for the next GitHub poll.
func (s *Store) MarkItemMerged(workspaceID int64, number int) error {
	ts := now()
	_, err := s.db.Exec(`UPDATE items SET state = 'closed', merged = 1, closed_at = ?, merged_at = ?, updated_at = ?
		WHERE workspace_id = ? AND number = ? AND kind = 'pr'`, ts, ts, ts, workspaceID, number)
	return err
}

// MarkItemClosed updates the local index row for a PR right after Autobot closes it on GitHub.
func (s *Store) MarkItemClosed(workspaceID int64, number int) error {
	ts := now()
	_, err := s.db.Exec(`UPDATE items SET state = 'closed', merged = 0, closed_at = ?, updated_at = ?
		WHERE workspace_id = ? AND number = ? AND kind = 'pr'`, ts, ts, workspaceID, number)
	return err
}

// UpdateItemHeadSHA refreshes an open PR's local head_sha immediately when the poller or GitHub
// check sees new commits, so /merge-ready marks it stale without waiting for the full index sync.
func (s *Store) UpdateItemHeadSHA(workspaceID int64, number int, headSHA string) error {
	if headSHA == "" {
		return nil
	}
	ts := now()
	_, err := s.db.Exec(`UPDATE items SET head_sha = ?, updated_at = ?
		WHERE workspace_id = ? AND number = ? AND kind = 'pr' AND state = 'open' AND head_sha != ?`,
		headSHA, ts, workspaceID, number, headSHA)
	return err
}

// MergeReadyPRs loads a fast lightweight summary of all open, non-draft pull requests with a real
// case file across workspaceIDs using 4 batch queries (no N+1, no large scratchpad reads):
// base PR fields, labels, opening 300-char verdict header, and latest reviewed head_sha.
// Call EnrichMergeReadyItem only on the subset of PRs actually rendered or alerted.
func (s *Store) MergeReadyPRs(workspaceIDs []int64) ([]MergeReadyItem, error) {
	if len(workspaceIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(workspaceIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(workspaceIDs))
	for i, id := range workspaceIDs {
		args[i] = id
	}

	// 1. Base open non-draft PR rows with real case files.
	rows, err := s.ro().Query(`SELECT i.workspace_id, w.name, i.number, i.title, i.author, i.association, i.head_sha, i.base_ref,
		i.additions, i.deletions, i.created_at, i.updated_at, c.uuid
		FROM items i
		JOIN workspaces w ON w.id = i.workspace_id
		JOIN cases c ON c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
		WHERE i.workspace_id IN (`+placeholders+`) AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		ORDER BY i.updated_at DESC, i.number DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type prKey struct {
		ws  int64
		num int
	}
	var items []MergeReadyItem
	byPR := map[prKey]int{}
	byUUID := map[string]int{}
	for rows.Next() {
		var it MergeReadyItem
		var created, updated int64
		if err := rows.Scan(&it.WorkspaceID, &it.WorkspaceName, &it.Number, &it.Title, &it.Author, &it.Association,
			&it.HeadSHA, &it.BaseRef, &it.Additions, &it.Deletions, &created, &updated, &it.CaseUUID); err != nil {
			return nil, err
		}
		if created != 0 {
			it.CreatedAt = time.Unix(created, 0)
		}
		if updated != 0 {
			it.UpdatedAt = time.Unix(updated, 0)
		}
		idx := len(items)
		items = append(items, it)
		byPR[prKey{it.WorkspaceID, it.Number}] = idx
		byUUID[it.CaseUUID] = idx
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	// 2. Batch-load labels for open PRs across workspaceIDs.
	lrows, err := s.ro().Query(`SELECT l.workspace_id, l.number, l.label
		FROM item_labels l
		JOIN items i ON i.workspace_id = l.workspace_id AND i.number = l.number
		WHERE l.workspace_id IN (`+placeholders+`) AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		ORDER BY l.label`, args...)
	if err == nil {
		for lrows.Next() {
			var wsID int64
			var num int
			var lbl string
			if lrows.Scan(&wsID, &num, &lbl) == nil {
				if idx, ok := byPR[prKey{wsID, num}]; ok {
					items[idx].Labels = append(items[idx].Labels, lbl)
				}
			}
		}
		lrows.Close()
	}

	// 3. Batch-load ONLY the opening 320 chars of verdict keys (never reading megabytes of scratchpads)
	// plus canonical Merge Queue freshness metadata (reviewed_sha, run_id, reviewed_at) so PRs whose
	// Merge Queue step already published show as Fresh immediately even while optional downstream steps
	// (like Approve Test Run or Test Engineer) are still waiting or running.
	type mqFreshness struct {
		sha        string
		runID      int64
		reviewedAt int64
	}
	mqFresh := map[int]mqFreshness{}
	vrows, err := s.ro().Query(`SELECT cv.case_uuid, cv.name,
			CASE WHEN cv.name IN ('merge_ready:merge_approved','merge_ready:close_queued','merge_ready:testing_required') THEN cv.value ELSE SUBSTR(cv.value, 1, 320) END
		FROM case_values cv
		JOIN cases c ON c.uuid = cv.case_uuid AND c.dry_run_of = 0
		JOIN items i ON i.workspace_id = c.workspace_id AND i.number = c.number
		WHERE c.workspace_id IN (`+placeholders+`) AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		  AND cv.name IN ('merge_queue:review_summary','merge_queue:review_report','merge_queue:reviewed_sha','merge_queue:run_id','merge_queue:reviewed_at','merge_ready:owner_decision_sha','merge_ready:owner_brief','merge_ready:merge_approved','merge_ready:close_queued','merge_ready:testing_required','re_review_summary','post_summary','re_review.summary','final_review.summary','re_review.report','final_review.report','re_review','final_review')`, args...)
	if err == nil {
		verdictMap := map[int]map[string]string{}
		for vrows.Next() {
			var uuid, name, snippet string
			if vrows.Scan(&uuid, &name, &snippet) == nil {
				if idx, ok := byUUID[uuid]; ok {
					m := verdictMap[idx]
					if m == nil {
						m = map[string]string{}
						verdictMap[idx] = m
					}
					m[name] = snippet
				}
			}
		}
		vrows.Close()
		for idx, vals := range verdictMap {
			items[idx].ReviewSummary = firstNonEmpty(vals["merge_queue:review_summary"], vals["re_review_summary"], vals["post_summary"], vals["re_review.summary"], vals["final_review.summary"])
			items[idx].ReviewReport = firstNonEmpty(vals["merge_queue:review_report"], vals["re_review.report"], vals["final_review.report"], vals["re_review"], vals["final_review"])
			items[idx].OwnerDecisionSHA = strings.TrimSpace(vals["merge_ready:owner_decision_sha"])
			items[idx].OwnerBriefRaw = strings.TrimSpace(vals["merge_ready:owner_brief"])
			items[idx].MergeApprovedRaw = strings.TrimSpace(vals["merge_ready:merge_approved"])
			items[idx].CloseQueuedRaw = strings.TrimSpace(vals["merge_ready:close_queued"])
			items[idx].TestingRequiredRaw = strings.TrimSpace(vals["merge_ready:testing_required"])
			if sha := strings.TrimSpace(vals["merge_queue:reviewed_sha"]); sha != "" {
				var f mqFreshness
				f.sha = sha
				f.runID, _ = strconv.ParseInt(strings.TrimSpace(vals["merge_queue:run_id"]), 10, 64)
				f.reviewedAt, _ = strconv.ParseInt(strings.TrimSpace(vals["merge_queue:reviewed_at"]), 10, 64)
				mqFresh[idx] = f
			}
		}
	}

	// 4. Batch-load latest completed non-dry PR workflow run head_sha (preferring runs that ran an agent step
	// and excluding head_sha='' auxiliary runs like PR Follow-up / PR Conflict) so freshness is accurate.
	maxDoneRun := map[int]int64{}
	rrows, err := s.ro().Query(`SELECT r.workspace_id, r.item, r.id, r.head_sha, r.finished_at,
		EXISTS (SELECT 1 FROM workflow_steps s WHERE s.run_id = r.id AND s.agent_run != 0 AND s.status = 'done') AS has_agent
		FROM workflow_runs r
		JOIN items i ON i.workspace_id = r.workspace_id AND i.number = r.item
		WHERE r.workspace_id IN (`+placeholders+`) AND r.kind = 'pr' AND r.dry_run = 0 AND r.status = 'done'
		  AND r.head_sha != ''
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		ORDER BY r.id DESC`, args...)
	if err == nil {
		hasAgentSeen := map[int]bool{}
		for rrows.Next() {
			var wsID, runID, fin int64
			var num int
			var sha string
			var hasAgent bool
			if rrows.Scan(&wsID, &num, &runID, &sha, &fin, &hasAgent) != nil {
				continue
			}
			idx, ok := byPR[prKey{wsID, num}]
			if !ok {
				continue
			}
			if runID > maxDoneRun[idx] {
				maxDoneRun[idx] = runID
			}
			items[idx].RunCount++
			if hasAgent && !hasAgentSeen[idx] {
				hasAgentSeen[idx] = true
				items[idx].LatestRunID = runID
				items[idx].ReviewedSHA = sha
				if fin != 0 {
					items[idx].ReviewedAt = time.Unix(fin, 0)
				}
			} else if items[idx].LatestRunID == 0 {
				items[idx].LatestRunID = runID
				items[idx].ReviewedSHA = sha
				if fin != 0 {
					items[idx].ReviewedAt = time.Unix(fin, 0)
				}
			}
		}
		rrows.Close()
	}

	// 4b. Reconcile canonical pr_queue_state projection first (falling back to legacy case_values
	// merge_queue:reviewed_sha for pre-migration rows).
	qrows, err := s.ro().Query(`SELECT q.workspace_id, q.number, q.reviewed_sha, q.run_id, q.reviewed_at,
		SUBSTR(q.review_summary, 1, 320), SUBSTR(q.review_report, 1, 320),
		SUBSTR(q.test_recommendation, 1, 320), q.test_recommendation_sha,
		SUBSTR(q.test_report, 1, 320), q.test_report_sha, q.test_outcome, q.post_test_risk,
		(lower(q.review_report) LIKE '%maintainer sign-off%' OR lower(q.review_report) LIKE '%owner sign-off%'
		 OR lower(q.review_report) LIKE '%maintainer decision%' OR lower(q.review_report) LIKE '%owner decision%'
		 OR lower(q.review_report) LIKE '%maintainer design decision%' OR lower(q.review_report) LIKE '%charter exception%')
		FROM pr_queue_state q
		JOIN items i ON i.workspace_id = q.workspace_id AND i.number = q.number
		WHERE q.workspace_id IN (`+placeholders+`) AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0`, args...)
	hasQueueState := map[int]bool{}
	if err == nil {
		for qrows.Next() {
			var qs PRQueueState
			var revAt int64
			var needsOwner bool
			if qrows.Scan(&qs.WorkspaceID, &qs.Number, &qs.ReviewedSHA, &qs.RunID, &revAt,
				&qs.ReviewSummary, &qs.ReviewReport,
				&qs.TestRecommendation, &qs.TestRecommendationSHA,
				&qs.TestReport, &qs.TestReportSHA, &qs.TestOutcome, &qs.PostTestRisk, &needsOwner) != nil {
				continue
			}
			if revAt != 0 {
				qs.ReviewedAt = time.Unix(revAt, 0)
			}
			if idx, ok := byPR[prKey{qs.WorkspaceID, qs.Number}]; ok {
				hasQueueState[idx] = true
				applyPRQueueState(&items[idx], qs, maxDoneRun[idx], true, false)
				items[idx].NeedsOwnerDecision = needsOwner
			}
		}
		qrows.Close()
	}
	// 4c. Batch-load latest completed non-session test_runs state matching each open PR's current
	// head_sha (excluding session=1 agent sandboxes and queued/running retries so queueing a retest
	// never lifts a prior hardware failure before the retry passes).
	trows, err := s.ro().Query(`SELECT t.workspace_id, i.number, t.id, t.state
		FROM test_runs t
		JOIN items i ON i.workspace_id = t.workspace_id AND i.head_sha = t.commit_sha
		WHERE t.workspace_id IN (`+placeholders+`) AND t.session = 0 AND t.state IN ('passed','failed','error')
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0 AND i.head_sha != ''
		ORDER BY t.id DESC`, args...)
	if err == nil {
		seenTest := map[int]bool{}
		for trows.Next() {
			var wsID, tid int64
			var num int
			var state string
			if trows.Scan(&wsID, &num, &tid, &state) != nil {
				continue
			}
			if idx, ok := byPR[prKey{wsID, num}]; ok && !seenTest[idx] {
				seenTest[idx] = true
				items[idx].TestRunID = tid
				items[idx].TestRunState = state
			}
		}
		trows.Close()
	}
	// 4d. Batch-load active queued/running Testing workflow runs matching each open PR's current
	// head_sha so Phase 1 tab badges and Pending Decisions immediately reflect accepted/running tests.
	arows, err := s.ro().Query(`SELECT w.workspace_id, w.item, w.id, w.status
		FROM workflow_runs w
		JOIN items i ON i.workspace_id = w.workspace_id AND i.number = w.item
		WHERE w.workspace_id IN (`+placeholders+`) AND w.kind = 'testing' AND w.dry_run = 0
		  AND w.status IN ('queued','running')
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		  AND (w.head_sha = '' OR w.head_sha = i.head_sha)
		ORDER BY w.id DESC`, args...)
	if err == nil {
		seenActive := map[int]bool{}
		for arows.Next() {
			var wsID, aid int64
			var num int
			var st string
			if arows.Scan(&wsID, &num, &aid, &st) != nil {
				continue
			}
			if idx, ok := byPR[prKey{wsID, num}]; ok && !seenActive[idx] {
				seenActive[idx] = true
				items[idx].ActiveTestRunID = aid
				items[idx].ActiveTestRunStatus = st
			}
		}
		arows.Close()
	}
	for idx, f := range mqFresh {
		if hasQueueState[idx] {
			continue
		}
		if f.runID > items[idx].LatestRunID || items[idx].ReviewedSHA == "" {
			items[idx].ReviewedSHA = f.sha
			if f.runID > 0 {
				items[idx].LatestRunID = f.runID
				if f.runID > maxDoneRun[idx] {
					items[idx].RunCount++
				}
			}
			if f.reviewedAt > 0 {
				items[idx].ReviewedAt = time.Unix(f.reviewedAt, 0)
			}
		}
	}

	return items, nil
}

// MergeReadyPR loads one PR's full enriched merge-ready record by (workspaceID, number), or ErrNotFound.
func (s *Store) MergeReadyPR(workspaceID int64, number int) (*MergeReadyItem, error) {
	var it MergeReadyItem
	var created, updated int64
	err := s.ro().QueryRow(`SELECT i.workspace_id, w.name, i.number, i.title, i.author, i.association, i.head_sha, i.base_ref,
		i.additions, i.deletions, i.created_at, i.updated_at, c.uuid
		FROM items i
		JOIN workspaces w ON w.id = i.workspace_id
		JOIN cases c ON c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
		WHERE i.workspace_id = ? AND i.number = ? AND i.kind = 'pr'`, workspaceID, number).
		Scan(&it.WorkspaceID, &it.WorkspaceName, &it.Number, &it.Title, &it.Author, &it.Association,
			&it.HeadSHA, &it.BaseRef, &it.Additions, &it.Deletions, &created, &updated, &it.CaseUUID)
	if err != nil {
		return nil, err
	}
	if created != 0 {
		it.CreatedAt = time.Unix(created, 0)
	}
	if updated != 0 {
		it.UpdatedAt = time.Unix(updated, 0)
	}
	// Load labels for single-PR lookups.
	lrows, err := s.ro().Query(`SELECT label FROM item_labels WHERE workspace_id = ? AND number = ? ORDER BY label`, it.WorkspaceID, it.Number)
	if err == nil {
		for lrows.Next() {
			var lbl string
			if lrows.Scan(&lbl) == nil {
				it.Labels = append(it.Labels, lbl)
			}
		}
		lrows.Close()
	}
	if err := s.EnrichMergeReadyItem(&it); err != nil {
		return nil, err
	}
	return &it, nil
}

// EnrichMergeReadyItem loads the detailed fields (touched files, targeted case_values without giant
// scratchpads, published Value Proposition link, reviewed models, and test results) for one PR.
// Called ONLY on PRs that will actually be displayed or alerted.
func (s *Store) EnrichMergeReadyItem(it *MergeReadyItem) error {
	// 1. Touched files (ordered by largest diff first); reset first so repeated calls stay idempotent.
	it.Files = nil
	frows, err := s.ro().Query(`SELECT path, status, additions, deletions FROM item_files
		WHERE workspace_id = ? AND number = ? ORDER BY (additions + deletions) DESC, path ASC`, it.WorkspaceID, it.Number)
	if err == nil {
		for frows.Next() {
			var f ItemFile
			if frows.Scan(&f.Path, &f.Status, &f.Additions, &f.Deletions) == nil {
				it.Files = append(it.Files, f)
			}
		}
		frows.Close()
	}

	// 2. Targeted case_values ONLY (skips giant 40KB scratchpads and unrelated lens logs).
	// Canonical merge_queue:* keys written by the Merge Queue canvas block take precedence over
	// legacy tag names so renaming upstream blocks on the canvas never breaks Merge Ready.
	vals := map[string]string{}
	cvrows, err := s.ro().Query(`SELECT name, value FROM case_values
		WHERE case_uuid = ? AND name IN (
			'merge_queue:author_context','merge_queue:review_report','merge_queue:review_summary',
			'merge_queue:value_prop','merge_queue:merge_risk','merge_queue:model','merge_queue:test_report',
			'merge_queue:test_recommendation','merge_queue:reviewed_sha','merge_queue:run_id','merge_queue:reviewed_at',
			'explore.summary','explore',
			're_review.report','final_review.report','re_review','final_review',
			're_review_summary','post_summary','re_review.summary','final_review.summary',
			'value_proposition.report','value_proposition.summary','value_proposition',
			'merge_risk','merge_risk.confidence',
			're_review.model','final_review.model',
			'test_engineer.report','test_engineer.summary','test_engineer',
			'rebase_requested_sha','merge_ready:followups','merge_ready:owner_decision_sha','merge_ready:owner_brief','merge_ready:patch_overview','merge_ready:merge_approved','merge_ready:close_queued','merge_ready:testing_required'
		)`, it.CaseUUID)
	if err == nil {
		for cvrows.Next() {
			var k, v string
			if cvrows.Scan(&k, &v) == nil {
				vals[k] = v
			}
		}
		cvrows.Close()
	}
	it.ExploreSummary = firstNonEmpty(vals["merge_queue:author_context"], vals["explore.summary"], vals["explore"])
	it.ReviewReport = firstNonEmpty(vals["merge_queue:review_report"], vals["re_review.report"], vals["final_review.report"], vals["re_review"], vals["final_review"])
	it.ReviewSummary = firstNonEmpty(vals["merge_queue:review_summary"], vals["re_review_summary"], vals["post_summary"], vals["re_review.summary"], vals["final_review.summary"])
	it.ValueProp = firstNonEmpty(vals["merge_queue:value_prop"], vals["value_proposition.report"], vals["value_proposition.summary"], vals["value_proposition"])
	it.MergeRisk = strings.TrimSpace(firstNonEmpty(vals["merge_queue:merge_risk"], vals["merge_risk"]))
	it.MergeRiskConfidence = strings.TrimSpace(vals["merge_risk.confidence"])
	it.FinalModel = firstNonEmpty(vals["merge_queue:model"], vals["re_review.model"], vals["final_review.model"])
	it.TestRecommendation = strings.TrimSpace(vals["merge_queue:test_recommendation"])
	it.TestEngineerReport = firstNonEmpty(vals["merge_queue:test_report"], vals["test_engineer.report"], vals["test_engineer.summary"], vals["test_engineer"])
	it.RebaseRequestedSHA = strings.TrimSpace(vals["rebase_requested_sha"])
	it.FollowUpsRaw = strings.TrimSpace(vals["merge_ready:followups"])
	it.OwnerDecisionSHA = strings.TrimSpace(vals["merge_ready:owner_decision_sha"])
	it.OwnerBriefRaw = strings.TrimSpace(vals["merge_ready:owner_brief"])
	it.PatchOverviewRaw = strings.TrimSpace(vals["merge_ready:patch_overview"])
	it.MergeApprovedRaw = strings.TrimSpace(vals["merge_ready:merge_approved"])
	it.CloseQueuedRaw = strings.TrimSpace(vals["merge_ready:close_queued"])
	it.TestingRequiredRaw = strings.TrimSpace(vals["merge_ready:testing_required"])

	// 3. Matching completed non-session test_runs row on head_sha (excludes session=1 agent sandboxes
	// and in-flight retries so a queued retest never hides a prior failure) plus any active Testing
	// canvas run targeting this exact head_sha.
	if it.HeadSHA != "" {
		_ = s.ro().QueryRow(`SELECT id, state, summary FROM test_runs
			WHERE workspace_id = ? AND commit_sha = ? AND session = 0 AND state IN ('passed','failed','error')
			ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.HeadSHA).
			Scan(&it.TestRunID, &it.TestRunState, &it.TestRunSummary)
	}
	_ = s.ro().QueryRow(`SELECT id, status FROM workflow_runs
		WHERE workspace_id = ? AND kind = 'testing' AND item = ? AND dry_run = 0 AND status IN ('queued','running')
		  AND (head_sha = '' OR head_sha = ?)
		ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.Number, it.HeadSHA).
		Scan(&it.ActiveTestRunID, &it.ActiveTestRunStatus)

	// 4. Published Value Proposition page UUID (uses published_case_tag index).
	_ = s.ro().QueryRow(`SELECT uuid FROM published
		WHERE case_uuid = ? AND tag IN ('merge_queue:value_prop', 'value_proposition.report', 'value_proposition.summary', 'value_proposition')
		ORDER BY created_at DESC LIMIT 1`, it.CaseUUID).Scan(&it.ValuePropPageUUID)

	// 5. Latest completed non-dry PR workflow run (when not already populated by batch MergeReadyPRs)
	// plus canonical pr_queue_state projection (always applied for full rich fields).
	needRunStats := it.LatestRunID == 0
	var maxDoneID int64
	if needRunStats {
		_ = s.ro().QueryRow(`SELECT count(*), coalesce(max(id), 0) FROM workflow_runs
			WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND dry_run = 0 AND status = 'done' AND head_sha != ''`,
			it.WorkspaceID, it.Number).Scan(&it.RunCount, &maxDoneID)
		var fin int64
		_ = s.ro().QueryRow(`SELECT id, head_sha, finished_at FROM workflow_runs
			WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND dry_run = 0 AND status = 'done' AND head_sha != ''
			AND EXISTS (SELECT 1 FROM workflow_steps s WHERE s.run_id = workflow_runs.id AND s.agent_run != 0 AND s.status = 'done')
			ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.Number).Scan(&it.LatestRunID, &it.ReviewedSHA, &fin)
		if it.LatestRunID == 0 {
			_ = s.ro().QueryRow(`SELECT id, head_sha, finished_at FROM workflow_runs
				WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND dry_run = 0 AND status = 'done' AND head_sha != ''
				ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.Number).Scan(&it.LatestRunID, &it.ReviewedSHA, &fin)
		}
		if fin != 0 {
			it.ReviewedAt = time.Unix(fin, 0)
		}
	}
	if qs, qerr := s.GetPRQueueState(it.WorkspaceID, it.Number); qerr == nil && qs != nil {
		applyPRQueueState(it, *qs, maxDoneID, needRunStats, true)
	} else if needRunStats {
		if mqSHA := strings.TrimSpace(vals["merge_queue:reviewed_sha"]); mqSHA != "" {
			mqRunID, _ := strconv.ParseInt(strings.TrimSpace(vals["merge_queue:run_id"]), 10, 64)
			mqRevAt, _ := strconv.ParseInt(strings.TrimSpace(vals["merge_queue:reviewed_at"]), 10, 64)
			if mqRunID > it.LatestRunID || it.ReviewedSHA == "" {
				it.ReviewedSHA = mqSHA
				if mqRunID > 0 {
					it.LatestRunID = mqRunID
					if mqRunID > maxDoneID {
						it.RunCount++
					}
				}
				if mqRevAt > 0 {
					it.ReviewedAt = time.Unix(mqRevAt, 0)
				}
			}
		}
	}

	// 6. All distinct models that ran non-dry completed external frontier reviews and local agent steps.
	// Group case/v-prefix variants of the same checkpoint (e.g. "deepseek-4.1-flash-1214" and
	// "DeepSeek-V4.1-Flash-1214") into one chip while keeping distinct checkpoints separate.
	byModel := map[string]*ReviewedModel{}
	var order []string
	addModel := func(m, node string, frontier bool) {
		m = strings.TrimSpace(m)
		if m == "" {
			return
		}
		key := canonicalModelChipKey(m)
		rm := byModel[key]
		if rm == nil {
			rm = &ReviewedModel{Model: m}
			byModel[key] = rm
			order = append(order, key)
		}
		if frontier {
			rm.Frontier = true
		}
		if node != "" && !slices.Contains(rm.Roles, node) {
			rm.Roles = append(rm.Roles, node)
		}
	}
	if jrows, jerr := s.ro().Query(`SELECT submitted_model, node_name, run_id FROM review_jobs
		WHERE workspace_id = ? AND item_number = ? AND status = 'completed' AND submitted_model != ''
		ORDER BY id DESC`, it.WorkspaceID, it.Number); jerr == nil {
		first := true
		for jrows.Next() {
			var m, node string
			var rID int64
			if jrows.Scan(&m, &node, &rID) != nil {
				continue
			}
			if node == "" {
				node = "Frontier review"
			}
			addModel(m, node, true)
			if first && (it.FinalModel == "" || (it.LatestRunID > 0 && rID == it.LatestRunID)) {
				it.FinalModel = strings.TrimSpace(m)
			}
			first = false
		}
		jrows.Close()
	}
	arows, err := s.ro().Query(`SELECT model, node_name FROM agent_runs
		WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND test = 0 AND status IN ('met', 'done') AND model != ''
		ORDER BY id DESC`, it.WorkspaceID, it.Number)
	if err == nil {
		for arows.Next() {
			var m, node string
			if arows.Scan(&m, &node) != nil {
				continue
			}
			addModel(m, node, false)
		}
		arows.Close()
	}
	for _, m := range order {
		it.Models = append(it.Models, *byModel[m])
	}
	if it.FinalModel == "" && len(it.Models) > 0 {
		it.FinalModel = it.Models[0].Model
	}

	// 7. Parse contributor's Discord handle from this PR's description, falling back to their most
	// recent PRs if they included it earlier.
	var body string
	if s.ro().QueryRow(`SELECT body FROM items WHERE workspace_id = ? AND number = ? AND kind = 'pr'`,
		it.WorkspaceID, it.Number).Scan(&body) == nil {
		it.AuthorDiscord = ParseDiscordHandle(body)
	}
	if it.AuthorDiscord == "" && it.Author != "" {
		it.AuthorDiscord = s.AuthorDiscordHandle(it.Author)
	}
	return nil
}

// AuthorDiscordHandle searches an author's recent PR descriptions across all workspaces for the
// most recent valid Discord handle (e.g. "Discord: @handle").
func (s *Store) AuthorDiscordHandle(author string) string {
	if handles := s.AuthorDiscordHandles(author); len(handles) > 0 {
		return handles[0]
	}
	return ""
}

// AuthorDiscordHandles returns all unique, non-placeholder Discord handles extracted from an
// author's recent PR descriptions across all workspaces in recency order. Returning multiple
// candidates lets Discord member lookup fall back to an earlier working handle (e.g. "festr")
// when a newer PR accidentally listed the author's GitHub username (e.g. "voipmonitor").
func (s *Store) AuthorDiscordHandles(author string) []string {
	author = strings.TrimSpace(author)
	if author == "" {
		return nil
	}
	brows, err := s.ro().Query(`SELECT body FROM items
		WHERE kind = 'pr' AND LOWER(author) = LOWER(?) AND lower(body) LIKE '%discord%'
		ORDER BY updated_at DESC LIMIT 30`, author)
	if err != nil {
		return nil
	}
	defer brows.Close()
	var out []string
	seen := map[string]bool{}
	for brows.Next() {
		var b string
		if brows.Scan(&b) == nil {
			if h := ParseDiscordHandle(b); h != "" {
				key := strings.ToLower(h)
				if !seen[key] {
					seen[key] = true
					out = append(out, h)
				}
			}
		}
	}
	return out
}

var discordHandleLineRE = regexp.MustCompile(`(?i)^discord(?:\s+(?:handle|user(?:name)?|id|name))?\s*[:\-–—]\s*(.+)$`)

// ParseDiscordHandle extracts a contributor's Discord handle or display name from a PR description
// line such as "Discord: jcartu", "**Discord:** @Brandonmusic", or "Discord: Repne Scasb".
// Returns "" for missing values, URLs, or template placeholders (N/A, none, <handle>).
func ParseDiscordHandle(body string) string {
	if !strings.Contains(strings.ToLower(body), "discord") {
		return ""
	}
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		line = strings.TrimLeft(line, "-*># \t")
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.TrimSpace(line)
		m := discordHandleLineRE.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		val := strings.TrimSpace(m[1])
		for _, sep := range []string{"<!--", " | ", " · ", " (", " — ", " -- "} {
			if i := strings.Index(val, sep); i >= 0 {
				val = strings.TrimSpace(val[:i])
			}
		}
		val = strings.Trim(val, "`\"'.,; ")
		val = strings.TrimPrefix(val, "@")
		val = strings.TrimSpace(val)
		if val == "" || len([]rune(val)) > 40 {
			continue
		}
		low := strings.ToLower(val)
		if low == "n/a" || low == "na" || low == "none" || low == "null" || low == "-" ||
			low == "todo" || low == "tbd" || low == "same" || low == "optional" ||
			low == "unknown" || low == "unspecified" || low == "not set" || low == "not available" ||
			low == "not applicable" || low == "none provided" ||
			strings.HasPrefix(low, "no username") || strings.HasPrefix(low, "no handle") ||
			strings.HasPrefix(low, "no discord") || strings.HasPrefix(low, "not provided") ||
			strings.Contains(low, "http://") || strings.Contains(low, "https://") ||
			strings.Contains(low, "discord.gg") || strings.Contains(low, "discord.com") ||
			strings.HasPrefix(val, "<") || strings.HasPrefix(val, "[") || strings.HasPrefix(val, "(") {
			continue
		}
		return val
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// canonicalModelChipKey folds minor casing / "v"-prefix variants of the same checkpoint
// (e.g. "deepseek-4.1-flash-1214" vs "DeepSeek-V4.1-Flash-1214") into one key for /merge-ready
// chips while keeping different checkpoints (e.g. "-1017" vs "-1214") distinct.
func canonicalModelChipKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 'v' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' &&
			(i == 0 || s[i-1] == '-' || s[i-1] == '_' || s[i-1] == '/' || s[i-1] == ' ') {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
