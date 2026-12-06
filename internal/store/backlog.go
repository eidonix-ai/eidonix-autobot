package store

import (
	"strings"
	"time"
)

// BacklogOptions carries optional canvas-configured skip and priority label lists for BacklogCandidates.
type BacklogOptions struct {
	SkipLabels     []string
	PriorityLabels []string
}

var (
	defaultBacklogSkipLabels = []string{
		"duplicate", "wontfix", "invalid",
		"triage:superseded", "triage:verify-for-closure", "triage:design-review", "triage:needs-info",
	}
	defaultBacklogPriorityTiers = [][]string{
		{"priority:p0", "p0"},
		{"priority:p1", "p1"},
		{"priority:p2", "p2"},
		{"priority:p3", "p3"},
	}
	defaultBacklogKindTiers = [][]string{
		{"bug", "kind:bug"},
		{"performance"},
		{"enhancement", "feature", "kind:feature"},
		{"documentation", "docs"},
	}
)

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
func (s *Store) BacklogCandidates(wsID int64, kind, eventNode, order string, limit int, opts ...BacklogOptions) ([]BacklogCandidate, error) {
	if limit <= 0 {
		limit = 50
	}
	var opt BacklogOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	extraFilter := ""
	var extraArgs []any
	orderBy := "i.number DESC"
	var orderArgs []any
	switch order {
	case "oldest":
		orderBy = "i.number ASC"
	case "priority":
		skipLabels := opt.SkipLabels
		if len(skipLabels) == 0 {
			skipLabels = defaultBacklogSkipLabels
		}
		if len(skipLabels) > 0 {
			phs := make([]string, len(skipLabels))
			for i, l := range skipLabels {
				phs[i] = "?"
				extraArgs = append(extraArgs, strings.ToLower(strings.TrimSpace(l)))
			}
			extraFilter = `
		  AND NOT EXISTS (
			SELECT 1 FROM item_labels l
			WHERE l.workspace_id = i.workspace_id AND l.number = i.number
			  AND LOWER(l.label) IN (` + strings.Join(phs, ",") + `)
		  )`
		}
		if len(opt.PriorityLabels) > 0 {
			var cases []string
			for rank, lbl := range opt.PriorityLabels {
				cases = append(cases, "WHEN ? THEN ?")
				orderArgs = append(orderArgs, strings.ToLower(strings.TrimSpace(lbl)), rank)
			}
			fallbackRank := len(opt.PriorityLabels)
			orderBy = `
			COALESCE((
				SELECT MIN(CASE LOWER(l.label) ` + strings.Join(cases, " ") + ` ELSE ? END)
				FROM item_labels l WHERE l.workspace_id = i.workspace_id AND l.number = i.number
			), ?) ASC,
			i.number DESC`
			orderArgs = append(orderArgs, fallbackRank, fallbackRank)
		} else {
			buildTier := func(tiers [][]string) string {
				var cases []string
				for rank, group := range tiers {
					for _, lbl := range group {
						cases = append(cases, "WHEN ? THEN ?")
						orderArgs = append(orderArgs, lbl, rank)
					}
				}
				fb := len(tiers)
				orderArgs = append(orderArgs, fb, fb)
				return `COALESCE((SELECT MIN(CASE LOWER(l.label) ` + strings.Join(cases, " ") + ` ELSE ? END) FROM item_labels l WHERE l.workspace_id = i.workspace_id AND l.number = i.number), ?) ASC`
			}
			orderBy = buildTier(defaultBacklogPriorityTiers) + ", " + buildTier(defaultBacklogKindTiers) + ", i.number DESC"
		}
	}
	args := []any{wsID, kind, eventNode, eventNode}
	args = append(args, extraArgs...)
	args = append(args, orderArgs...)
	args = append(args, limit)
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
		ORDER BY `+orderBy+` LIMIT ?`, args...)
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
			  AND (i.kind != 'pr' OR r.head_sha != '')
		  )`,
		wsID, kind).Scan(&n)
	return n, err
}
