package store

import "time"

// BacklogCandidate is an open PR or issue with no case file and no prior non-dry workflow run.
type BacklogCandidate struct {
	Number      int
	Title       string
	Draft       bool
	Author      string
	Association string
	BaseRef     string
	Additions   int
	Deletions   int
	Body        string
	UpdatedAt   time.Time
}

// BacklogCandidates returns open, non-slim items of kind that have no real review case file
// (draft-labeling-only cases containing solely classify_draft/apply_draft_labels tags remain
// eligible once the PR is ready), no active or queued run, and no prior non-dry run from eventNode.
// order is "newest", "oldest", or "priority" (P0->P1->P2->P3->unlabeled, then
// bug->performance->enhancement->docs, skipping deferred/non-actionable labels).
func (s *Store) BacklogCandidates(wsID int64, kind, eventNode, order string, limit int) ([]BacklogCandidate, error) {
	if limit <= 0 {
		limit = 50
	}
	extraFilter := ""
	orderBy := "i.number DESC"
	switch order {
	case "oldest":
		orderBy = "i.number ASC"
	case "priority":
		extraFilter = `
		  AND NOT EXISTS (
			SELECT 1 FROM item_labels l
			WHERE l.workspace_id = i.workspace_id AND l.number = i.number
			  AND LOWER(l.label) IN ('duplicate', 'wontfix', 'invalid', 'triage:superseded', 'triage:verify-for-closure', 'triage:design-review', 'triage:needs-info')
		  )`
		orderBy = `
			COALESCE((
				SELECT MIN(CASE LOWER(l.label)
					WHEN 'priority:p0' THEN 0 WHEN 'p0' THEN 0
					WHEN 'priority:p1' THEN 1 WHEN 'p1' THEN 1
					WHEN 'priority:p2' THEN 2 WHEN 'p2' THEN 2
					WHEN 'priority:p3' THEN 3 WHEN 'p3' THEN 3
					ELSE 4 END)
				FROM item_labels l WHERE l.workspace_id = i.workspace_id AND l.number = i.number
			), 4) ASC,
			COALESCE((
				SELECT MIN(CASE LOWER(l.label)
					WHEN 'bug' THEN 0 WHEN 'kind:bug' THEN 0
					WHEN 'performance' THEN 1
					WHEN 'enhancement' THEN 2 WHEN 'feature' THEN 2 WHEN 'kind:feature' THEN 2
					WHEN 'documentation' THEN 3 WHEN 'docs' THEN 3
					ELSE 4 END)
				FROM item_labels l WHERE l.workspace_id = i.workspace_id AND l.number = i.number
			), 4) ASC,
			i.number DESC`
	}
	rows, err := s.db.Query(`SELECT i.number, i.title, i.draft, i.author, i.association, i.base_ref, i.additions, i.deletions, i.body, i.updated_at
		FROM items i
		WHERE i.workspace_id = ? AND i.kind = ? AND i.state = 'open' AND i.slim = 0
		  AND NOT EXISTS (
			SELECT 1 FROM cases c
			WHERE c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
			  AND NOT (
				EXISTS (SELECT 1 FROM case_values cv WHERE cv.case_uuid = c.uuid)
				AND NOT EXISTS (
					SELECT 1 FROM case_values cv
					WHERE cv.case_uuid = c.uuid
					  AND cv.name NOT IN ('classify_draft', 'apply_draft_labels')
					  AND cv.name NOT LIKE 'classify_draft.%'
				)
			  )
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM workflow_runs r
			WHERE r.workspace_id = i.workspace_id AND r.kind = i.kind AND r.item = i.number AND r.dry_run = 0
			  AND (r.status IN ('running', 'queued') OR (? != '' AND r.event_node = ?))
		  )`+extraFilter+`
		ORDER BY `+orderBy+` LIMIT ?`, wsID, kind, eventNode, eventNode, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BacklogCandidate
	for rows.Next() {
		var c BacklogCandidate
		var updated int64
		if err := rows.Scan(&c.Number, &c.Title, &c.Draft, &c.Author, &c.Association, &c.BaseRef, &c.Additions, &c.Deletions, &c.Body, &updated); err != nil {
			return nil, err
		}
		if updated != 0 {
			c.UpdatedAt = time.Unix(updated, 0)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// BacklogCount returns how many open items of kind have no real review case file (excluding
// draft-labeling-only cases) and no prior non-dry review run.
// draftFilter: -1 any, 0 ready only, 1 drafts only.
func (s *Store) BacklogCount(wsID int64, kind string, draftFilter int) (int, error) {
	extra := ""
	switch draftFilter {
	case 0:
		extra = " AND i.draft = 0"
	case 1:
		extra = " AND i.draft = 1"
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM items i
		WHERE i.workspace_id = ? AND i.kind = ? AND i.state = 'open' AND i.slim = 0`+extra+`
		  AND NOT EXISTS (
			SELECT 1 FROM cases c
			WHERE c.workspace_id = i.workspace_id AND c.number = i.number AND c.dry_run_of = 0
			  AND NOT (
				EXISTS (SELECT 1 FROM case_values cv WHERE cv.case_uuid = c.uuid)
				AND NOT EXISTS (
					SELECT 1 FROM case_values cv
					WHERE cv.case_uuid = c.uuid
					  AND cv.name NOT IN ('classify_draft', 'apply_draft_labels')
					  AND cv.name NOT LIKE 'classify_draft.%'
				)
			  )
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM workflow_runs r
			WHERE r.workspace_id = i.workspace_id AND r.kind = i.kind AND r.item = i.number AND r.dry_run = 0
			  AND r.event_node != 'opt2prdrft01'
		  )`,
		wsID, kind).Scan(&n)
	return n, err
}
