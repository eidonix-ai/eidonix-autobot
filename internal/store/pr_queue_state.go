package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// schemaPRQueueState adds a single canonical per-PR projection updated atomically by Merge Queue
// blocks (main review, additive test recommendation, and additive test report from the Testing
// canvas). /merge-ready, Discord, and Backlog read from this projection instead of reconstructing
// review freshness and verdict state by stitching together workflow_runs and loose case_values.
const schemaPRQueueState = `
CREATE TABLE pr_queue_state (
	workspace_id            INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	number                  INTEGER NOT NULL,
	case_uuid               TEXT    NOT NULL DEFAULT '',
	reviewed_sha            TEXT    NOT NULL DEFAULT '',
	run_id                  INTEGER NOT NULL DEFAULT 0,
	reviewed_at             INTEGER NOT NULL DEFAULT 0,
	review_summary          TEXT    NOT NULL DEFAULT '',
	review_report           TEXT    NOT NULL DEFAULT '',
	value_prop              TEXT    NOT NULL DEFAULT '',
	merge_risk              TEXT    NOT NULL DEFAULT '',
	author_context          TEXT    NOT NULL DEFAULT '',
	model                   TEXT    NOT NULL DEFAULT '',
	test_recommendation     TEXT    NOT NULL DEFAULT '',
	test_recommendation_sha TEXT    NOT NULL DEFAULT '',
	test_report             TEXT    NOT NULL DEFAULT '',
	test_report_sha         TEXT    NOT NULL DEFAULT '',
	test_outcome            TEXT    NOT NULL DEFAULT '',
	updated_at              INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (workspace_id, number)
);
CREATE INDEX pr_queue_state_ws_idx ON pr_queue_state (workspace_id, updated_at DESC);
`

// schemaPRQueuePostTestRisk adds post_test_risk to pr_queue_state so hardware testing outcomes
// explicitly record how merge risk moved (e.g. Pre-Test High -> Post-Test Low, or Failed — Do Not Merge).
const schemaPRQueuePostTestRisk = `
ALTER TABLE pr_queue_state ADD COLUMN post_test_risk TEXT NOT NULL DEFAULT '';
`

// ParsePostTestRisk extracts the normalized post-test merge risk ("low", "medium", "medium_high",
// "high", "do_not_merge", or "") from a Test Engineer report. If the report's verdict is "failed",
// it always returns "do_not_merge".
func ParsePostTestRisk(report string) string {
	if ParseTestReportOutcome(report) == "failed" {
		return "do_not_merge"
	}
	raw := strings.TrimSpace(report)
	if raw == "" {
		return ""
	}
	for _, line := range strings.Split(raw, "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		if l == "" {
			continue
		}
		l = strings.TrimLeft(l, "#*-•> ")
		l = strings.ReplaceAll(l, "**", "")
		l = strings.ReplaceAll(l, "`", "")
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "post-test risk") && !strings.HasPrefix(l, "post test risk") && !strings.HasPrefix(l, "residual risk") {
			continue
		}
		switch {
		case strings.Contains(l, "do not merge") || strings.Contains(l, "fail"):
			return "do_not_merge"
		case strings.Contains(l, "medium-high") || strings.Contains(l, "medium_high"):
			return "medium_high"
		case strings.Contains(l, "high"):
			return "high"
		case strings.Contains(l, "medium"):
			return "medium"
		case strings.Contains(l, "low"):
			return "low"
		}
	}
	return ""
}

// classifyTestVerdictValue parses the value text AFTER a verdict/status/result header (or the
// line immediately following a "## Verdict" heading) into "failed", "passed", or "".
// Handles zero-failure counts ("0 failed", "no regressions", "no blocking") and negated passes
// ("not passed", "did not pass", "inconclusive", "blocked", "partial pass") accurately.
func classifyTestVerdictValue(val string) string {
	v := strings.ToLower(strings.TrimSpace(val))
	v = strings.TrimLeft(v, ":#*-•>—– ")
	v = strings.ReplaceAll(v, "**", "")
	v = strings.ReplaceAll(v, "`", "")
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	// Strip benign negations ("0 failed", "0 failures", "no failures", "no regressions", "no blocking")
	// before checking for failure keywords so "12 passed, 0 failed" never triggers a false FAIL.
	cleaned := v
	for _, benign := range []string{
		"0 failed", "0 failures", "0 fail", "zero failures", "zero failed",
		"no failures", "no failure", "no failed", "no regressions", "no regression",
		"no blocking", "no blockers", "without regressions", "without failures",
	} {
		cleaned = strings.ReplaceAll(cleaned, benign, "")
	}
	// Explicit inconclusive / blocked / error states never count as PASS.
	for _, inc := range []string{"inconclusive", "unable to", "could not run", "skipped", "partial pass", "partially passed", "not run"} {
		if strings.Contains(cleaned, inc) {
			return ""
		}
	}
	// Explicit failure or negated pass always returns "failed".
	for _, negPass := range []string{"not pass", "did not pass", "didn't pass", "not ready"} {
		if strings.Contains(cleaned, negPass) {
			return "failed"
		}
	}
	for _, bad := range []string{"fail", "regress", "changes requested", "do not merge", "block"} {
		if strings.Contains(cleaned, bad) {
			return "failed"
		}
	}
	for _, good := range []string{"pass", "ready to merge", "succeed"} {
		if strings.Contains(cleaned, good) {
			return "passed"
		}
	}
	return ""
}

// ParseTestReportOutcome inspects a Test Engineer report and returns "failed", "passed", or ""
// when inconclusive. Only the verdict value (after the header colon or on the line immediately
// following a "## Verdict" heading) is evaluated so headers like "Pass/Fail: PASS" never match
// "fail" in the label.
func ParseTestReportOutcome(report string) string {
	raw := strings.TrimSpace(report)
	if raw == "" {
		return ""
	}
	verdictHeaders := []string{
		"pass / fail", "pass/fail", "verdict", "result", "status", "overall", "assessment", "outcome", "recommendation",
	}
	lines := strings.Split(raw, "\n")
	sawPass := false
	for i, line := range lines {
		l := strings.ToLower(strings.TrimSpace(line))
		if l == "" {
			continue
		}
		l = strings.TrimLeft(l, "#*-•> ")
		l = strings.ReplaceAll(l, "**", "")
		l = strings.ReplaceAll(l, "`", "")
		l = strings.TrimSpace(l)
		matchedHdr := ""
		for _, h := range verdictHeaders {
			if strings.HasPrefix(l, h) {
				rest := l[len(h):]
				if rest == "" || rest[0] == ':' || rest[0] == ' ' || rest[0] == '-' || rest[0] == '\t' {
					matchedHdr = h
					break
				}
			}
		}
		if matchedHdr == "" {
			continue
		}
		after := strings.TrimSpace(l[len(matchedHdr):])
		out := ""
		if after == "" || after == ":" || after == "-" || after == "—" {
			// Heading-only line (e.g. "## Verdict"): inspect the next non-empty line.
			for j := i + 1; j < len(lines); j++ {
				if next := strings.TrimSpace(lines[j]); next != "" {
					out = classifyTestVerdictValue(next)
					break
				}
			}
		} else {
			out = classifyTestVerdictValue(after)
		}
		if out == "failed" {
			return "failed"
		}
		if out == "passed" {
			sawPass = true
		}
	}
	if sawPass {
		return "passed"
	}
	return ""
}

// PRQueueState is the canonical materialized state for one PR on the Merge Ready dashboard and
// Discord merge queue, maintained atomically by Merge Queue canvas blocks.
type PRQueueState struct {
	WorkspaceID           int64
	Number                int
	CaseUUID              string
	ReviewedSHA           string
	RunID                 int64
	ReviewedAt            time.Time
	ReviewSummary         string
	ReviewReport          string
	ValueProp             string
	MergeRisk             string
	AuthorContext         string
	Model                 string
	TestRecommendation    string
	TestRecommendationSHA string
	TestReport            string
	TestReportSHA         string
	TestOutcome           string // "", "passed", "failed"
	PostTestRisk          string // "", "low", "medium", "medium_high", "high", "do_not_merge"
	UpdatedAt             time.Time
}

// PRQueueReviewUpdate carries the fields written atomically by a main review Merge Queue block.
// Optional fields (HasValueProp, HasMergeRisk, HasAuthorContext, HasTestRecommendation, HasTestReport)
// only overwrite existing columns when configured on the canvas block.
type PRQueueReviewUpdate struct {
	CaseUUID              string
	ReviewedSHA           string
	RunID                 int64
	ReviewedAt            time.Time
	ReviewSummary         string
	ReviewReport          string
	HasValueProp          bool
	ValueProp             string
	HasMergeRisk          bool
	MergeRisk             string
	HasAuthorContext      bool
	AuthorContext         string
	Model                 string
	HasTestRecommendation bool
	TestRecommendation    string
	HasTestReport         bool
	TestReport            string
}

// UpsertPRQueueReview atomically writes the main review state for (workspaceID, number).
// When reviewed_sha advances to a new commit and no new TestRecommendation/TestReport is supplied in
// the same call, any prior commit's test recommendation or test report is cleared automatically so
// stale testing artifacts never masquerade as valid for the new commit.
func (s *Store) UpsertPRQueueReview(workspaceID int64, number int, u PRQueueReviewUpdate) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var cur PRQueueState
	var revAt, updAt int64
	err = tx.QueryRow(`SELECT case_uuid, reviewed_sha, run_id, reviewed_at, review_summary, review_report,
		value_prop, merge_risk, author_context, model, test_recommendation, test_recommendation_sha,
		test_report, test_report_sha, test_outcome, post_test_risk, updated_at
		FROM pr_queue_state WHERE workspace_id = ? AND number = ?`, workspaceID, number).
		Scan(&cur.CaseUUID, &cur.ReviewedSHA, &cur.RunID, &revAt, &cur.ReviewSummary, &cur.ReviewReport,
			&cur.ValueProp, &cur.MergeRisk, &cur.AuthorContext, &cur.Model,
			&cur.TestRecommendation, &cur.TestRecommendationSHA, &cur.TestReport, &cur.TestReportSHA, &cur.TestOutcome, &cur.PostTestRisk, &updAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur.WorkspaceID, cur.Number = workspaceID, number
	// Reject out-of-order older runs so a slow earlier review can never regress a newer run's state.
	if cur.RunID > 0 && u.RunID > 0 && u.RunID < cur.RunID {
		return tx.Commit()
	}
	if u.CaseUUID != "" {
		cur.CaseUUID = u.CaseUUID
	}
	shaChanged := u.ReviewedSHA != "" && cur.ReviewedSHA != "" && u.ReviewedSHA != cur.ReviewedSHA
	if u.ReviewedSHA != "" {
		cur.ReviewedSHA = u.ReviewedSHA
	}
	if u.RunID > 0 {
		cur.RunID = u.RunID
	}
	if !u.ReviewedAt.IsZero() {
		revAt = u.ReviewedAt.UTC().Unix()
	} else if revAt == 0 {
		revAt = now()
	}
	cur.ReviewSummary = u.ReviewSummary
	cur.ReviewReport = u.ReviewReport
	cur.Model = u.Model
	if u.HasValueProp {
		cur.ValueProp = u.ValueProp
	}
	if u.HasMergeRisk {
		cur.MergeRisk = u.MergeRisk
	}
	if u.HasAuthorContext {
		cur.AuthorContext = u.AuthorContext
	}
	if u.HasTestRecommendation {
		cur.TestRecommendation = u.TestRecommendation
		if u.TestRecommendation != "" {
			cur.TestRecommendationSHA = cur.ReviewedSHA
		} else {
			cur.TestRecommendationSHA = ""
		}
	} else if shaChanged && cur.TestRecommendationSHA != "" && cur.TestRecommendationSHA != cur.ReviewedSHA {
		cur.TestRecommendation = ""
		cur.TestRecommendationSHA = ""
	}
	if u.HasTestReport {
		cur.TestReport = u.TestReport
		if u.TestReport != "" {
			cur.TestReportSHA = cur.ReviewedSHA
			cur.TestOutcome = ParseTestReportOutcome(u.TestReport)
			cur.PostTestRisk = ParsePostTestRisk(u.TestReport)
		} else {
			cur.TestReportSHA = ""
			cur.TestOutcome = ""
			cur.PostTestRisk = ""
		}
	} else if shaChanged && cur.TestReportSHA != "" && cur.TestReportSHA != cur.ReviewedSHA {
		cur.TestReport = ""
		cur.TestReportSHA = ""
		cur.TestOutcome = ""
		cur.PostTestRisk = ""
	}
	ts := now()
	_, err = tx.Exec(`INSERT INTO pr_queue_state (
		workspace_id, number, case_uuid, reviewed_sha, run_id, reviewed_at,
		review_summary, review_report, value_prop, merge_risk, author_context, model,
		test_recommendation, test_recommendation_sha, test_report, test_report_sha, test_outcome, post_test_risk, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (workspace_id, number) DO UPDATE SET
		case_uuid = excluded.case_uuid,
		reviewed_sha = excluded.reviewed_sha,
		run_id = excluded.run_id,
		reviewed_at = excluded.reviewed_at,
		review_summary = excluded.review_summary,
		review_report = excluded.review_report,
		value_prop = excluded.value_prop,
		merge_risk = excluded.merge_risk,
		author_context = excluded.author_context,
		model = excluded.model,
		test_recommendation = excluded.test_recommendation,
		test_recommendation_sha = excluded.test_recommendation_sha,
		test_report = excluded.test_report,
		test_report_sha = excluded.test_report_sha,
		test_outcome = excluded.test_outcome,
		post_test_risk = excluded.post_test_risk,
		updated_at = excluded.updated_at`,
		workspaceID, number, cur.CaseUUID, cur.ReviewedSHA, cur.RunID, revAt,
		cur.ReviewSummary, cur.ReviewReport, cur.ValueProp, cur.MergeRisk, cur.AuthorContext, cur.Model,
		cur.TestRecommendation, cur.TestRecommendationSHA, cur.TestReport, cur.TestReportSHA, cur.TestOutcome, cur.PostTestRisk, ts)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// SetPRQueueTestRecommendation additively attaches (or clears) the durable risk-based test
// recommendation summary for (workspaceID, number) without altering the PR's review verdict,
// reviewed_sha, or run_id.
func (s *Store) SetPRQueueTestRecommendation(workspaceID int64, number int, caseUUID, sha, recommendation string) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	recommendation = strings.TrimSpace(recommendation)
	recSHA := strings.TrimSpace(sha)
	if recommendation == "" {
		recSHA = ""
	}
	// Never let a stale run on an older commit overwrite test_recommendation for a newer PR head_sha.
	if recSHA != "" {
		var curHead string
		if s.db.QueryRow(`SELECT head_sha FROM items WHERE workspace_id = ? AND number = ? AND kind = 'pr'`, workspaceID, number).Scan(&curHead) == nil && curHead != "" && curHead != recSHA {
			return nil
		}
	}
	ts := now()
	_, err := s.db.Exec(`INSERT INTO pr_queue_state (
		workspace_id, number, case_uuid, test_recommendation, test_recommendation_sha, updated_at
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT (workspace_id, number) DO UPDATE SET
		case_uuid = CASE WHEN excluded.case_uuid != '' THEN excluded.case_uuid ELSE pr_queue_state.case_uuid END,
		test_recommendation = excluded.test_recommendation,
		test_recommendation_sha = excluded.test_recommendation_sha,
		updated_at = excluded.updated_at`,
		workspaceID, number, caseUUID, recommendation, recSHA, ts)
	return err
}

// SetPRQueueTestReport additively attaches a completed test report (typically from the dedicated
// Testing canvas) without altering the PR's review verdict, reviewed_sha, or run_id. Its parsed
// test_outcome ("passed", "failed", or "") is stored atomically so a failed test outcome always
// demotes the PR out of Merge-Ready into Changes Requested.
func (s *Store) SetPRQueueTestReport(workspaceID int64, number int, caseUUID, sha, report string) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	report = strings.TrimSpace(report)
	repSHA := strings.TrimSpace(sha)
	outcome := ""
	postRisk := ""
	if report == "" {
		repSHA = ""
	} else {
		outcome = ParseTestReportOutcome(report)
		postRisk = ParsePostTestRisk(report)
	}
	// Never let a stale Testing run on an older commit overwrite test_report for a newer PR head_sha.
	if repSHA != "" {
		var curHead string
		if s.db.QueryRow(`SELECT head_sha FROM items WHERE workspace_id = ? AND number = ? AND kind = 'pr'`, workspaceID, number).Scan(&curHead) == nil && curHead != "" && curHead != repSHA {
			return nil
		}
	}
	ts := now()
	_, err := s.db.Exec(`INSERT INTO pr_queue_state (
		workspace_id, number, case_uuid, test_report, test_report_sha, test_outcome, post_test_risk, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (workspace_id, number) DO UPDATE SET
		case_uuid = CASE WHEN excluded.case_uuid != '' THEN excluded.case_uuid ELSE pr_queue_state.case_uuid END,
		test_report = excluded.test_report,
		test_report_sha = excluded.test_report_sha,
		test_outcome = excluded.test_outcome,
		post_test_risk = excluded.post_test_risk,
		updated_at = excluded.updated_at`,
		workspaceID, number, caseUUID, report, repSHA, outcome, postRisk, ts)
	return err
}

// DeclinePRQueueTest records that a maintainer explicitly declined optional hardware testing for
// (workspaceID, number) at commit sha. It leaves the code review verdict intact and clears the PR
// from pending test recommendations until a newer commit produces a fresh recommendation.
func (s *Store) DeclinePRQueueTest(workspaceID int64, number int, caseUUID, sha string) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	ts := now()
	_, err := s.db.Exec(`INSERT INTO pr_queue_state (
		workspace_id, number, case_uuid, test_report_sha, test_outcome, updated_at
	) VALUES (?, ?, ?, ?, 'declined', ?)
	ON CONFLICT (workspace_id, number) DO UPDATE SET
		case_uuid = CASE WHEN excluded.case_uuid != '' THEN excluded.case_uuid ELSE pr_queue_state.case_uuid END,
		test_report_sha = CASE WHEN excluded.test_report_sha != '' THEN excluded.test_report_sha ELSE pr_queue_state.test_report_sha END,
		test_outcome = 'declined',
		updated_at = excluded.updated_at`,
		workspaceID, number, caseUUID, strings.TrimSpace(sha), ts)
	return err
}

// AcceptPRQueueTest records that a maintainer accepted optional hardware testing and sent
// (workspaceID, number) at commit sha to testing. It clears the PR from pending test
// recommendations immediately without lifting any prior failed/passed outcome on the same commit.
func (s *Store) AcceptPRQueueTest(workspaceID int64, number int, caseUUID, sha string) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	ts := now()
	_, err := s.db.Exec(`INSERT INTO pr_queue_state (
		workspace_id, number, case_uuid, test_report_sha, test_outcome, updated_at
	) VALUES (?, ?, ?, ?, 'queued', ?)
	ON CONFLICT (workspace_id, number) DO UPDATE SET
		case_uuid = CASE WHEN excluded.case_uuid != '' THEN excluded.case_uuid ELSE pr_queue_state.case_uuid END,
		test_report_sha = CASE
			WHEN pr_queue_state.test_outcome IN ('', 'recommended', 'declined', 'queued') AND excluded.test_report_sha != '' THEN excluded.test_report_sha
			ELSE pr_queue_state.test_report_sha
		END,
		test_outcome = CASE
			WHEN pr_queue_state.test_outcome IN ('', 'recommended', 'declined', 'queued') THEN 'queued'
			ELSE pr_queue_state.test_outcome
		END,
		updated_at = excluded.updated_at`,
		workspaceID, number, caseUUID, strings.TrimSpace(sha), ts)
	return err
}

// ClearPRQueueTestQueued resets a queued test_outcome back to '' when a maintainer waives a
// Testing Required hold (never lifting a recorded passed or failed verdict).
func (s *Store) ClearPRQueueTestQueued(workspaceID int64, number int) error {
	if workspaceID <= 0 || number <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE pr_queue_state
		SET test_outcome = '', updated_at = ?
		WHERE workspace_id = ? AND number = ? AND test_outcome = 'queued'`,
		now(), workspaceID, number)
	return err
}

// GetPRQueueState loads the canonical queue projection for one PR, or ErrNotFound if none exists yet.
func (s *Store) GetPRQueueState(workspaceID int64, number int) (*PRQueueState, error) {
	var st PRQueueState
	var revAt, updAt int64
	err := s.ro().QueryRow(`SELECT workspace_id, number, case_uuid, reviewed_sha, run_id, reviewed_at,
		review_summary, review_report, value_prop, merge_risk, author_context, model,
		test_recommendation, test_recommendation_sha, test_report, test_report_sha, test_outcome, post_test_risk, updated_at
		FROM pr_queue_state WHERE workspace_id = ? AND number = ?`, workspaceID, number).
		Scan(&st.WorkspaceID, &st.Number, &st.CaseUUID, &st.ReviewedSHA, &st.RunID, &revAt,
			&st.ReviewSummary, &st.ReviewReport, &st.ValueProp, &st.MergeRisk, &st.AuthorContext, &st.Model,
			&st.TestRecommendation, &st.TestRecommendationSHA, &st.TestReport, &st.TestReportSHA, &st.TestOutcome, &st.PostTestRisk, &updAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if revAt != 0 {
		st.ReviewedAt = time.Unix(revAt, 0)
	}
	if updAt != 0 {
		st.UpdatedAt = time.Unix(updAt, 0)
	}
	return &st, nil
}

// StateInvariantIssue describes one detected contradiction in persisted workspace review state.
type StateInvariantIssue struct {
	Code    string
	Number  int
	Message string
}

// CheckStateInvariants audits live persisted state for workspaceID and returns any contradictions:
//   - batch_single_mismatch: MergeReadyPRs and MergeReadyPR disagree on ReviewedSHA, LatestRunID, or RunCount
//   - stale_with_fresh_state: pr_queue_state matches current head_sha, yet MergeReadyPRs reported stale ReviewedSHA
//   - orphan_running_mq: a running PR workflow already finished a Merge Queue step whose SHA is missing from pr_queue_state
//   - empty_case_file: an open PR has a non-dry case file with zero entries, zero queue state, and no active run
func (s *Store) CheckStateInvariants(workspaceID int64) ([]StateInvariantIssue, error) {
	var issues []StateInvariantIssue

	batch, err := s.MergeReadyPRs([]int64{workspaceID})
	if err != nil {
		return nil, err
	}
	for _, b := range batch {
		single, serr := s.MergeReadyPR(workspaceID, b.Number)
		if serr != nil {
			issues = append(issues, StateInvariantIssue{
				Code:    "batch_single_mismatch",
				Number:  b.Number,
				Message: fmt.Sprintf("PR #%d present in MergeReadyPRs but MergeReadyPR returned %v", b.Number, serr),
			})
			continue
		}
		if b.ReviewedSHA != single.ReviewedSHA || b.LatestRunID != single.LatestRunID || b.RunCount != single.RunCount {
			issues = append(issues, StateInvariantIssue{
				Code:   "batch_single_mismatch",
				Number: b.Number,
				Message: fmt.Sprintf("PR #%d batch(sha=%s run=%d count=%d) != single(sha=%s run=%d count=%d)",
					b.Number, b.ReviewedSHA, b.LatestRunID, b.RunCount, single.ReviewedSHA, single.LatestRunID, single.RunCount),
			})
		}
		if qs, qerr := s.GetPRQueueState(workspaceID, b.Number); qerr == nil && qs.ReviewedSHA != "" && qs.ReviewedSHA == b.HeadSHA {
			if b.ReviewedSHA != b.HeadSHA {
				issues = append(issues, StateInvariantIssue{
					Code:    "stale_with_fresh_state",
					Number:  b.Number,
					Message: fmt.Sprintf("PR #%d pr_queue_state matches head_sha %s but MergeReadyPRs reported %q", b.Number, b.HeadSHA, b.ReviewedSHA),
				})
			}
		}
	}

	// Check for running PR runs whose main review MergeQueue step completed without updating pr_queue_state.
	mrows, err := s.db.Query(`SELECT r.item, r.id, r.head_sha
		FROM workflow_runs r
		JOIN workflow_steps st ON st.run_id = r.id
		JOIN items i ON i.workspace_id = r.workspace_id AND i.number = r.item
		LEFT JOIN pr_queue_state q ON q.workspace_id = r.workspace_id AND q.number = r.item
		WHERE r.workspace_id = ? AND r.kind = 'pr' AND r.dry_run = 0 AND r.status = 'running' AND r.head_sha != ''
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		  AND st.status = 'done' AND (st.output = 'Published to Merge Ready' OR st.output LIKE 'Published to Merge Ready +%')
		  AND (q.reviewed_sha IS NULL OR q.reviewed_sha != r.head_sha)`, workspaceID)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var num int
		var runID int64
		var sha string
		if mrows.Scan(&num, &runID, &sha) == nil {
			issues = append(issues, StateInvariantIssue{
				Code:    "orphan_running_mq",
				Number:  num,
				Message: fmt.Sprintf("PR #%d run #%d finished Merge Queue for %s but pr_queue_state is not updated", num, runID, sha),
			})
		}
	}
	mrows.Close()

	// Check for empty case files on open PRs with zero non-system contributions, no queue state, and no active run.
	erows, err := s.db.Query(`SELECT c.number, c.uuid
		FROM cases c
		JOIN items i ON i.workspace_id = c.workspace_id AND i.number = c.number
		LEFT JOIN pr_queue_state q ON q.workspace_id = c.workspace_id AND q.number = c.number
		WHERE c.workspace_id = ? AND c.dry_run_of = 0 AND i.kind = 'pr' AND i.state = 'open'
		  AND q.number IS NULL
		  AND NOT EXISTS (SELECT 1 FROM case_contributions e WHERE e.case_uuid = c.uuid AND e.kind != 'system')
		  AND NOT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.workspace_id = c.workspace_id AND r.item = c.number AND r.dry_run = 0 AND r.status IN ('queued','running'))`, workspaceID)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var num int
		var uuid string
		if erows.Scan(&num, &uuid) == nil {
			issues = append(issues, StateInvariantIssue{
				Code:    "empty_case_file",
				Number:  num,
				Message: fmt.Sprintf("PR #%d has empty case file %s with zero entries and no active run", num, uuid),
			})
		}
	}
	erows.Close()

	return issues, nil
}
