package store

import (
	"slices"
	"strings"
	"time"
)

// ReviewedModel summarizes one distinct model that executed non-dry agent steps on a PR.
type ReviewedModel struct {
	Model string
	Roles []string // e.g. ["Re-review"] or ["Code correctness", "Gates and contracts"]
}

// MergeReadyItem holds all local database facts about an open non-draft PR with a case file, for
// the Merge Ready dashboard and low-noise Discord alerts.
type MergeReadyItem struct {
	WorkspaceID         int64
	WorkspaceName       string
	Number              int
	Title               string
	Author              string
	Association         string // GitHub author_association (FIRST_TIME_CONTRIBUTOR, CONTRIBUTOR, MEMBER, OWNER, ...)
	HeadSHA             string
	BaseRef             string
	Additions           int
	Deletions           int
	UpdatedAt           time.Time
	Labels              []string
	CaseUUID            string
	ReviewReport        string // re_review.report else final_review.report
	ReviewSummary       string // re_review_summary else post_summary
	ValueProp           string // value_proposition.summary else value_proposition.report
	MergeRisk           string // case_values['merge_risk']
	MergeRiskConfidence string // case_values['merge_risk.confidence']
	FinalModel          string // re_review.model else final_review.model
	ReviewedSHA         string // head_sha of the latest completed non-dry PR workflow run
	LatestRunID         int64
	ReviewedAt          time.Time
	Models              []ReviewedModel
}

// MarkItemMerged updates the local index row for a PR right after Autobot merges it on GitHub so
// dashboards reflect the merge immediately without waiting for the next GitHub poll.
func (s *Store) MarkItemMerged(workspaceID int64, number int) error {
	ts := now()
	_, err := s.db.Exec(`UPDATE items SET state = 'closed', merged = 1, closed_at = ?, merged_at = ?, updated_at = ?
		WHERE workspace_id = ? AND number = ? AND kind = 'pr'`, ts, ts, ts, workspaceID, number)
	return err
}

// MergeReadyPRs loads all open, non-draft pull requests with a real case file across workspaceIDs,
// ordered newest-updated first, enriched with labels, review outputs, merge risk, and models used.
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
	rows, err := s.db.Query(`SELECT i.workspace_id, w.name, i.number, i.title, i.author, i.association, i.head_sha, i.base_ref,
		i.additions, i.deletions, i.updated_at, c.uuid
		FROM items i
		JOIN workspaces w ON w.id = i.workspace_id
		JOIN cases c ON c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
		WHERE i.workspace_id IN (`+placeholders+`) AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		ORDER BY i.updated_at DESC, i.number DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MergeReadyItem
	for rows.Next() {
		var it MergeReadyItem
		var updated int64
		if err := rows.Scan(&it.WorkspaceID, &it.WorkspaceName, &it.Number, &it.Title, &it.Author, &it.Association,
			&it.HeadSHA, &it.BaseRef, &it.Additions, &it.Deletions, &updated, &it.CaseUUID); err != nil {
			return nil, err
		}
		if updated != 0 {
			it.UpdatedAt = time.Unix(updated, 0)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		if err := s.enrichMergeReadyItem(&items[i]); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// MergeReadyPR loads one open PR's merge-ready record by (workspaceID, number), or ErrNotFound.
func (s *Store) MergeReadyPR(workspaceID int64, number int) (*MergeReadyItem, error) {
	var it MergeReadyItem
	var updated int64
	err := s.db.QueryRow(`SELECT i.workspace_id, w.name, i.number, i.title, i.author, i.association, i.head_sha, i.base_ref,
		i.additions, i.deletions, i.updated_at, c.uuid
		FROM items i
		JOIN workspaces w ON w.id = i.workspace_id
		JOIN cases c ON c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
		WHERE i.workspace_id = ? AND i.number = ? AND i.kind = 'pr'`, workspaceID, number).
		Scan(&it.WorkspaceID, &it.WorkspaceName, &it.Number, &it.Title, &it.Author, &it.Association,
			&it.HeadSHA, &it.BaseRef, &it.Additions, &it.Deletions, &updated, &it.CaseUUID)
	if err != nil {
		return nil, err
	}
	if updated != 0 {
		it.UpdatedAt = time.Unix(updated, 0)
	}
	if err := s.enrichMergeReadyItem(&it); err != nil {
		return nil, err
	}
	return &it, nil
}

func (s *Store) enrichMergeReadyItem(it *MergeReadyItem) error {
	// 1. Labels.
	lrows, err := s.db.Query(`SELECT label FROM item_labels WHERE workspace_id = ? AND number = ? ORDER BY label`, it.WorkspaceID, it.Number)
	if err == nil {
		for lrows.Next() {
			var lbl string
			if lrows.Scan(&lbl) == nil {
				it.Labels = append(it.Labels, lbl)
			}
		}
		lrows.Close()
	}

	// 2. Case values (review reports, summaries, merge risk, value proposition, model).
	vals, err := s.CaseValues(it.CaseUUID)
	if err == nil {
		it.ReviewReport = firstNonEmpty(vals["re_review.report"], vals["final_review.report"], vals["re_review"], vals["final_review"])
		it.ReviewSummary = firstNonEmpty(vals["re_review_summary"], vals["post_summary"], vals["re_review.summary"], vals["final_review.summary"])
		it.ValueProp = firstNonEmpty(vals["value_proposition.summary"], vals["value_proposition.report"], vals["value_proposition"])
		it.MergeRisk = strings.TrimSpace(vals["merge_risk"])
		it.MergeRiskConfidence = strings.TrimSpace(vals["merge_risk.confidence"])
		it.FinalModel = firstNonEmpty(vals["re_review.model"], vals["final_review.model"])
	}

	// 3. Latest completed non-dry PR workflow run that actually ran an agent review (or any completed non-dry PR run).
	var fin int64
	_ = s.db.QueryRow(`SELECT id, head_sha, finished_at FROM workflow_runs
		WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND dry_run = 0 AND status = 'done'
		AND EXISTS (SELECT 1 FROM workflow_steps s WHERE s.run_id = workflow_runs.id AND s.agent_run != 0 AND s.status = 'done')
		ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.Number).Scan(&it.LatestRunID, &it.ReviewedSHA, &fin)
	if it.LatestRunID == 0 {
		_ = s.db.QueryRow(`SELECT id, head_sha, finished_at FROM workflow_runs
			WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND dry_run = 0 AND status = 'done'
			ORDER BY id DESC LIMIT 1`, it.WorkspaceID, it.Number).Scan(&it.LatestRunID, &it.ReviewedSHA, &fin)
	}
	if fin != 0 {
		it.ReviewedAt = time.Unix(fin, 0)
	}

	// 4. All distinct models that ran non-dry completed agent steps on this PR (newest first, so final/re-review model leads).
	arows, err := s.db.Query(`SELECT model, node_name FROM agent_runs
		WHERE workspace_id = ? AND kind = 'pr' AND item = ? AND test = 0 AND status IN ('met', 'done') AND model != ''
		ORDER BY id DESC`, it.WorkspaceID, it.Number)
	if err == nil {
		byModel := map[string]*ReviewedModel{}
		var order []string
		for arows.Next() {
			var m, node string
			if arows.Scan(&m, &node) != nil {
				continue
			}
			rm := byModel[m]
			if rm == nil {
				rm = &ReviewedModel{Model: m}
				byModel[m] = rm
				order = append(order, m)
			}
			if node != "" && !slices.Contains(rm.Roles, node) {
				rm.Roles = append(rm.Roles, node)
			}
		}
		arows.Close()
		for _, m := range order {
			it.Models = append(it.Models, *byModel[m])
		}
		if it.FinalModel == "" && len(it.Models) > 0 {
			it.FinalModel = it.Models[0].Model
		}
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
