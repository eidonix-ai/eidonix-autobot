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

// mergeApprovalRecord is stored in case_values['merge_ready:merge_approved'] and binds a
// maintainer's "Merge Approved" checkmark to the exact commit SHA they approved so any newly
// pushed commit automatically invalidates the approval.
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
func (s *Server) toggleMergeApproved(w http.ResponseWriter, r *http.Request) {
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
	approvedStr := strings.ToLower(strings.TrimSpace(r.PostForm.Get("approved")))
	approved := approvedStr == "1" || approvedStr == "true" || approvedStr == "on" || approvedStr == "yes"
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

	if approved {
		if headSHA == "" {
			msg := "Cannot mark Merge Approved without a known commit SHA — sync from GitHub first."
			if wantJSON {
				writeDecisionJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", msg), http.StatusSeeOther)
			return
		}
		rec := mergeApprovalRecord{SHA: headSHA, By: actor, At: nowUnix}
		b, _ := json.Marshal(rec)
		if err := s.st.SetCaseValue(c.UUID, "merge_ready:merge_approved", string(b), "merge_approved"); err != nil {
			if wantJSON {
				writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", err.Error()), http.StatusSeeOther)
			return
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("marked pull request #%d as Merge Approved (commit %s)", num, shortSHA))
	} else {
		if err := s.st.SetCaseValue(c.UUID, "merge_ready:merge_approved", "", "merge_approved"); err != nil {
			if wantJSON {
				writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", err.Error()), http.StatusSeeOther)
			return
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("cleared Merge Approved on pull request #%d", num))
	}

	if wantJSON {
		writeDecisionJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"approved": approved,
			"by":       actor,
			"sha":      headSHA,
			"short":    shortSHA,
		})
		return
	}
	msg := fmt.Sprintf("Cleared Merge Approved on %s #%d.", discordRepoPrefix(ws.Name), num)
	if approved {
		msg = fmt.Sprintf("Marked %s #%d as Merge Approved (%s).", discordRepoPrefix(ws.Name), num, shortSHA)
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
	for _, it := range rawItems {
		rec, ok := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA)
		if !ok {
			continue
		}
		if _, testingReq := isTestingRequired(it, testOutcomeForItem(it)); testingReq {
			continue
		}
		_ = s.st.EnrichMergeReadyItem(&it)
		files, _ := s.st.ItemFilePaths(it.WorkspaceID, it.Number, 40)
		riskLbl, _ := formatMergeRisk(it.MergeRisk)
		if pr := parsePostReviewRisk(it.ReviewSummary, it.ReviewReport); pr != "" {
			riskLbl, _ = formatMergeRisk(pr)
		}
		if riskLbl == "" {
			riskLbl = "Unspecified"
		}
		summary := ""
		if co, ok := parseCachedPatchOverview(it.PatchOverviewRaw, it.HeadSHA); ok {
			summary = firstSummaryParagraph(co.Markdown)
		}
		if summary == "" {
			_, motMD := parseExploreBackground(it.ExploreSummary)
			recMD := extractRecommendationMD(it.ReviewSummary, it.ReviewReport)
			summary = plainPurpose(motMD, recMD)
		}
		approved = append(approved, approvedMergeEntry{
			it:      it,
			rec:     rec,
			files:   files,
			risk:    riskLbl,
			summary: summary,
		})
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

	prompt := buildApprovedMergesAgentPrompt(approved, s.clockNow().UTC())
	if wantsJSON(r) {
		writeDecisionJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"count":  len(approved),
			"prompt": prompt,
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

func buildApprovedMergesAgentPrompt(entries []approvedMergeEntry, _ time.Time) string {
	if len(entries) == 0 {
		return "No pull requests are currently marked Merge Approved."
	}
	var b strings.Builder
	b.WriteString("I have approved the following PRs for merging into their respective repositories. Determine the best order to merge them cleanly (minimizing conflicts), verify each PR's head commit still matches the approved SHA below before merging, and apply the merges for me.\n")

	curRepo := ""
	for _, e := range entries {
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
	cleared := 0
	for _, it := range rawItems {
		if _, ok := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA); ok && it.CaseUUID != "" {
			if serr := s.st.SetCaseValue(it.CaseUUID, "merge_ready:merge_approved", "", "merge_approved"); serr == nil {
				cleared++
			}
		}
	}
	msg := fmt.Sprintf("Cleared Merge Approved from %d pull request(s).", cleared)
	if wantsJSON(r) {
		writeDecisionJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared, "message": msg})
		return
	}
	back := safeReturnPath(r.PostForm.Get("from"), defaultBack)
	http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
}
