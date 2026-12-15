package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
)

// mergeApprovalRecord is stored in case_values['merge_ready:merge_approved'] or
// case_values['merge_ready:close_queued'] and binds a maintainer's batch selection ("Merge Approved"
// or "Close") to the exact commit SHA they reviewed so any newly pushed commit automatically
// invalidates the selection.
type mergeApprovalRecord struct {
	SHA string `json:"sha"`
	By  string `json:"by"`
	At  int64  `json:"at"`
}

func parseMergeApproval(raw, headSHA string) (*mergeApprovalRecord, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var rec mergeApprovalRecord
	if json.Unmarshal([]byte(raw), &rec) != nil || strings.TrimSpace(rec.SHA) == "" {
		return nil, false
	}
	if headSHA != "" && !shaMatches(headSHA, rec.SHA) {
		return nil, false
	}
	return &rec, true
}

// toggleMergeApproved handles POST /w/{owner}/{repo}/merge-ready/{number}/merge-approve to mark
// or unmark an open PR at its current head SHA as "Merge Approved" for batch agent merging.
// Marking a PR "Merge Approved" automatically clears any prior "Close" flag on that PR.
func (s *Server) toggleMergeApproved(w http.ResponseWriter, r *http.Request) {
	s.toggleBatchAction(w, r, "merge_approved")
}

// toggleCloseQueued handles POST /w/{owner}/{repo}/merge-ready/{number}/close-queue to mark
// or unmark an open PR at its current head SHA as "Close" for batch agent closing.
// Marking a PR "Close" automatically clears any prior "Merge Approved" flag on that PR.
func (s *Server) toggleCloseQueued(w http.ResponseWriter, r *http.Request) {
	s.toggleBatchAction(w, r, "close_queued")
}

func (s *Server) toggleBatchAction(w http.ResponseWriter, r *http.Request, kind string) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	wantJSON := wantsJSON(r)
	back := safeReturnPath(r.PostForm.Get("from"), ws.Path()+"/merge-ready")

	isClose := kind == "close_queued"
	key := "merge_ready:merge_approved"
	otherKey := "merge_ready:close_queued"
	label := "Merge Approved"
	valParam := r.PostForm.Get("approved")
	if isClose {
		key = "merge_ready:close_queued"
		otherKey = "merge_ready:merge_approved"
		label = "Close"
		valParam = r.PostForm.Get("closed")
		if strings.TrimSpace(valParam) == "" {
			valParam = r.PostForm.Get("close")
		}
		if strings.TrimSpace(valParam) == "" {
			valParam = r.PostForm.Get("approved")
		}
	}
	vStr := strings.ToLower(strings.TrimSpace(valParam))
	enabled := vStr == "1" || vStr == "true" || vStr == "on" || vStr == "yes"

	headSHA := strings.TrimSpace(r.PostForm.Get("sha"))
	if headSHA == "" {
		if meta, merr := s.st.ItemMeta(ws.ID, num); merr == nil && meta != nil {
			headSHA = strings.TrimSpace(meta.HeadSHA)
		}
	}
	c, cerr := s.st.CaseByNumber(ws.ID, num)
	if cerr != nil || c == nil {
		if wantJSON {
			writeDecisionJSON(w, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("No case file found for PR #%d.", num)})
			return
		}
		http.Redirect(w, r, appendQueryParam(back, "error", fmt.Sprintf("No case file found for PR #%d.", num)), http.StatusSeeOther)
		return
	}

	actor := formatDecisionActor(me(r))
	nowUnix := s.clockNow().UTC().Unix()
	shortSHA := headSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}

	clearedOther := false
	if enabled {
		if headSHA == "" {
			msg := fmt.Sprintf("Cannot mark %s without a known commit SHA — sync from GitHub first.", label)
			if wantJSON {
				writeDecisionJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", msg), http.StatusSeeOther)
			return
		}
		if vals, verr := s.st.CaseValues(c.UUID); verr == nil {
			if _, hadOther := parseMergeApproval(vals[otherKey], headSHA); hadOther {
				clearedOther = true
			}
		}
		rec := mergeApprovalRecord{SHA: headSHA, By: actor, At: nowUnix}
		b, _ := json.Marshal(rec)
		if err := s.st.SetCaseValue(c.UUID, key, string(b), kind); err != nil {
			if wantJSON {
				writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", err.Error()), http.StatusSeeOther)
			return
		}
		// Enforce strict mutual exclusion between Merge Approved and Close.
		_ = s.st.SetCaseValue(c.UUID, otherKey, "", kind)
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("marked pull request #%d as %s (commit %s)", num, label, shortSHA))
	} else {
		if err := s.st.SetCaseValue(c.UUID, key, "", kind); err != nil {
			if wantJSON {
				writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", err.Error()), http.StatusSeeOther)
			return
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("cleared %s on pull request #%d", label, num))
	}

	if wantJSON {
		resp := map[string]any{
			"ok":            true,
			"by":            actor,
			"sha":           headSHA,
			"short":         shortSHA,
			"cleared_other": clearedOther,
		}
		if isClose {
			resp["closed"] = enabled
		} else {
			resp["approved"] = enabled
		}
		writeDecisionJSON(w, http.StatusOK, resp)
		return
	}
	msg := fmt.Sprintf("Cleared %s on %s #%d.", label, discordRepoPrefix(ws.Name), num)
	if enabled {
		msg = fmt.Sprintf("Marked %s #%d as %s (%s).", discordRepoPrefix(ws.Name), num, label, shortSHA)
	}
	http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
}

func (s *Server) approvedMergesPromptAll(w http.ResponseWriter, r *http.Request) {
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	filterWS := strings.TrimSpace(r.URL.Query().Get("ws"))
	if filterWS != "" {
		var kept []store.Workspace
		for _, ws := range wss {
			if strings.EqualFold(ws.Name, filterWS) {
				kept = append(kept, ws)
			}
		}
		wss = kept
	}
	s.serveApprovedMergesPrompt(w, r, wss)
}

func (s *Server) approvedMergesPromptWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	s.serveApprovedMergesPrompt(w, r, []store.Workspace{*ws})
}

type approvedMergeEntry struct {
	it      store.MergeReadyItem
	rec     *mergeApprovalRecord
	files   []string
	risk    string
	verdict string
	summary string
}

func (s *Server) serveApprovedMergesPrompt(w http.ResponseWriter, r *http.Request, wss []store.Workspace) {
	ids := make([]int64, 0, len(wss))
	for _, ws := range wss {
		ids = append(ids, ws.ID)
	}
	rawItems, err := s.st.MergeReadyPRs(ids)
	if err != nil {
		if wantsJSON(r) {
			writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		s.fail(w, err)
		return
	}

	var approved []approvedMergeEntry
	var closes []approvedMergeEntry
	for _, it := range rawItems {
		if _, testingReq := isTestingRequired(it, testOutcomeForItem(it)); testingReq {
			continue
		}
		mergeRec, isMerge := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA)
		closeRec, isClose := parseMergeApproval(it.CloseQueuedRaw, it.HeadSHA)
		if !isMerge && !isClose {
			continue
		}
		_ = s.st.EnrichMergeReadyItem(&it)
		_, vlabel := effectiveMergeVerdict(it)
		riskLbl, _ := formatMergeRisk(it.MergeRisk)
		if pr := parsePostReviewRisk(it.ReviewSummary, it.ReviewReport); pr != "" {
			riskLbl, _ = formatMergeRisk(pr)
		}
		if riskLbl == "" {
			riskLbl = "Unspecified"
		}
		summary := ""
		if isClose {
			recMD := extractRecommendationMD(it.ReviewSummary, it.ReviewReport)
			summary = plainPurpose(recMD, "")
		} else {
			if co, ok := parseCachedPatchOverview(it.PatchOverviewRaw, it.HeadSHA); ok {
				summary = firstSummaryParagraph(co.Markdown)
			}
			if summary == "" {
				_, motMD := parseExploreBackground(it.ExploreSummary)
				recMD := extractRecommendationMD(it.ReviewSummary, it.ReviewReport)
				summary = plainPurpose(motMD, recMD)
			}
		}
		if isMerge {
			files, _ := s.st.ItemFilePaths(it.WorkspaceID, it.Number, 40)
			approved = append(approved, approvedMergeEntry{
				it:      it,
				rec:     mergeRec,
				files:   files,
				risk:    riskLbl,
				verdict: vlabel,
				summary: summary,
			})
		} else if isClose {
			closes = append(closes, approvedMergeEntry{
				it:      it,
				rec:     closeRec,
				risk:    riskLbl,
				verdict: vlabel,
				summary: summary,
			})
		}
	}

	riskRank := func(r string) int {
		switch strings.ToLower(strings.TrimSpace(r)) {
		case "low":
			return 0
		case "medium":
			return 1
		case "medium-high":
			return 2
		case "high":
			return 3
		default:
			return 4
		}
	}
	slices.SortStableFunc(approved, func(a, b approvedMergeEntry) int {
		if c := strings.Compare(strings.ToLower(a.it.WorkspaceName), strings.ToLower(b.it.WorkspaceName)); c != 0 {
			return c
		}
		if ra, rb := riskRank(a.risk), riskRank(b.risk); ra != rb {
			return ra - rb
		}
		da := a.it.Additions + a.it.Deletions
		db := b.it.Additions + b.it.Deletions
		if da != db {
			return da - db
		}
		return a.it.Number - b.it.Number
	})
	slices.SortStableFunc(closes, func(a, b approvedMergeEntry) int {
		if c := strings.Compare(strings.ToLower(a.it.WorkspaceName), strings.ToLower(b.it.WorkspaceName)); c != 0 {
			return c
		}
		return a.it.Number - b.it.Number
	})

	prompt := buildBatchActionsAgentPrompt(approved, closes, s.clockNow().UTC())
	total := len(approved) + len(closes)
	if wantsJSON(r) {
		writeDecisionJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"count":       total,
			"merge_count": len(approved),
			"close_count": len(closes),
			"prompt":      prompt,
		})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(prompt))
}

func firstSummaryParagraph(md string) string {
	for _, raw := range strings.Split(strings.TrimSpace(md), "\n\n") {
		p := cleanInlineMD(strings.TrimSpace(raw))
		if p != "" && !strings.HasPrefix(p, "-") && !strings.HasPrefix(p, "*") {
			return truncateText(p, 260)
		}
	}
	return truncateText(cleanInlineMD(md), 260)
}

func buildApprovedMergesAgentPrompt(entries []approvedMergeEntry, now time.Time) string {
	return buildBatchActionsAgentPrompt(entries, nil, now)
}

func buildBatchActionsAgentPrompt(merges, closes []approvedMergeEntry, _ time.Time) string {
	if len(merges) == 0 && len(closes) == 0 {
		return "No pull requests are currently marked Merge Approved or Close."
	}
	var b strings.Builder
	switch {
	case len(merges) > 0 && len(closes) > 0:
		b.WriteString("I have queued the following PRs across their respective repositories to be merged or closed. For the Approved for Merge list, determine the best order to merge them cleanly (minimizing conflicts), verify each PR's head commit still matches the approved SHA below before merging, and apply the merges for me. For the Queued to Close list, verify each PR's head commit still matches the listed SHA and close them with a concise, polite closing comment explaining why.\n")
	case len(merges) > 0:
		b.WriteString("I have approved the following PRs for merging into their respective repositories. Determine the best order to merge them cleanly (minimizing conflicts), verify each PR's head commit still matches the approved SHA below before merging, and apply the merges for me.\n")
	default:
		b.WriteString("I have queued the following PRs to be closed in their respective repositories. Verify each PR's head commit still matches the listed SHA below (skip any with new commits since review), and close them for me with a concise, polite closing comment explaining why.\n")
	}

	if len(merges) > 0 {
		if len(closes) > 0 {
			b.WriteString("\n## Approved for Merge\n")
		}
		curRepo := ""
		for _, e := range merges {
			if e.it.WorkspaceName != curRepo {
				curRepo = e.it.WorkspaceName
				fmt.Fprintf(&b, "\n### %s\n", curRepo)
			}
			base := strings.TrimSpace(e.it.BaseRef)
			if base == "" {
				base = "main"
			}
			fmt.Fprintf(&b, "- #%d — %s (https://github.com/%s/pull/%d)\n", e.it.Number, strings.TrimSpace(e.it.Title), e.it.WorkspaceName, e.it.Number)
			fmt.Fprintf(&b, "  - Approved SHA: %s (base: %s, +%d/-%d, risk: %s", e.it.HeadSHA, base, e.it.Additions, e.it.Deletions, e.risk)
			if e.rec != nil && e.rec.By != "" {
				fmt.Fprintf(&b, ", approved by %s", e.rec.By)
			}
			b.WriteString(")\n")
			if len(e.files) > 0 {
				fmt.Fprintf(&b, "  - Files: %s\n", strings.Join(e.files, ", "))
			}
		}
	}

	if len(closes) > 0 {
		b.WriteString("\n## Queued to Close\n")
		curRepo := ""
		for _, e := range closes {
			if e.it.WorkspaceName != curRepo {
				curRepo = e.it.WorkspaceName
				fmt.Fprintf(&b, "\n### %s\n", curRepo)
			}
			fmt.Fprintf(&b, "- #%d — %s (https://github.com/%s/pull/%d)\n", e.it.Number, strings.TrimSpace(e.it.Title), e.it.WorkspaceName, e.it.Number)
			fmt.Fprintf(&b, "  - Head SHA: %s", e.it.HeadSHA)
			if e.verdict != "" {
				fmt.Fprintf(&b, " (status: %s", e.verdict)
				if e.rec != nil && e.rec.By != "" {
					fmt.Fprintf(&b, ", marked to close by %s", e.rec.By)
				}
				b.WriteString(")")
			} else if e.rec != nil && e.rec.By != "" {
				fmt.Fprintf(&b, " (marked to close by %s)", e.rec.By)
			}
			b.WriteString("\n")
			if e.summary != "" {
				fmt.Fprintf(&b, "  - Context: %s\n", e.summary)
			}
		}
	}
	return b.String()
}

func (s *Server) clearMergeApprovedAll(w http.ResponseWriter, r *http.Request) {
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	filterWS := strings.TrimSpace(r.PostForm.Get("ws"))
	if filterWS != "" {
		var kept []store.Workspace
		for _, ws := range wss {
			if strings.EqualFold(ws.Name, filterWS) {
				kept = append(kept, ws)
			}
		}
		wss = kept
	}
	s.runClearMergeApproved(w, r, "/merge-ready", wss)
}

func (s *Server) clearMergeApprovedWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	s.runClearMergeApproved(w, r, ws.Path()+"/merge-ready", []store.Workspace{*ws})
}

func (s *Server) runClearMergeApproved(w http.ResponseWriter, r *http.Request, defaultBack string, wss []store.Workspace) {
	ids := make([]int64, 0, len(wss))
	for _, ws := range wss {
		ids = append(ids, ws.ID)
	}
	rawItems, err := s.st.MergeReadyPRs(ids)
	if err != nil {
		if wantsJSON(r) {
			writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		s.fail(w, err)
		return
	}
	clearedMerge := 0
	clearedClose := 0
	for _, it := range rawItems {
		if it.CaseUUID == "" {
			continue
		}
		if _, ok := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA); ok {
			if serr := s.st.SetCaseValue(it.CaseUUID, "merge_ready:merge_approved", "", "merge_approved"); serr == nil {
				clearedMerge++
			}
		}
		if _, ok := parseMergeApproval(it.CloseQueuedRaw, it.HeadSHA); ok {
			if serr := s.st.SetCaseValue(it.CaseUUID, "merge_ready:close_queued", "", "close_queued"); serr == nil {
				clearedClose++
			}
		}
	}
	cleared := clearedMerge + clearedClose
	msg := fmt.Sprintf("Cleared queued merge/close selections from %d pull request(s).", cleared)
	if wantsJSON(r) {
		writeDecisionJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"cleared":       cleared,
			"cleared_merge": clearedMerge,
			"cleared_close": clearedClose,
			"message":       msg,
		})
		return
	}
	back := safeReturnPath(r.PostForm.Get("from"), defaultBack)
	http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
}
