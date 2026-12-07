package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// decisionRefLink is a clickable nuance reference extracted from an owner-decision finding
// (such as a referenced prior PR/issue #262 or a specific file:line like AGENTS.md:205-208).
type decisionRefLink struct {
	Label string
	URL   string
	Kind  string // "issue" or "file"
}

// pendingApprovalCard is a live Human Approval workflow step waiting on a maintainer
// (e.g., Bypass Low Value Review, Allow Suspicious PR, or custom owner scope gates).
type pendingApprovalCard struct {
	ApprovalID    int64
	RunID         int64
	WorkspaceID   int64
	WorkspaceName string
	WorkspacePath string
	RepoShort     string
	ItemNumber    int
	ItemKind      string
	ItemTitle     string
	Author        string
	NodeName      string
	RequestHTML   template.HTML
	Question      string
	PRURL         string
	CaseURL       string
	RunURL        string
	DecideURL     string
	ExpiresIn     string
}

// ownerDecisionCard is an open reviewed PR whose latest review explicitly flagged missing
// owner/maintainer sign-off or a Charter exception and has not yet been adjudicated at this commit.
type ownerDecisionCard struct {
	WorkspaceID    int64
	WorkspaceName  string
	WorkspacePath  string
	RepoShort      string
	Number         int
	Title          string
	Author         string
	AuthorDiscord  string
	AuthorStanding string
	ShortSHA       string
	HeadSHA        string
	VerdictLabel   string
	MergeRisk      string
	MergeRiskTone  string
	DecisionTitle  string
	DecisionHTML   template.HTML
	Excerpt        string
	RefLinks       []decisionRefLink
	SummaryHTML    template.HTML
	PRURL          string
	ValuePropURL   string
	CaseURL        string
	RunURL         string
	DecisionURL    string
}

// pendingTestCard is an executive-summary card for an optional hardware test recommendation
// waiting to be accepted (Send to Testing) or declined.
type pendingTestCard struct {
	WorkspaceID    int64
	WorkspaceName  string
	WorkspacePath  string
	RepoShort      string
	Number         int
	Title          string
	Author         string
	AuthorDiscord  string
	AuthorStanding string
	ShortSHA       string
	HeadSHA        string
	Stale          bool
	Verdict        string
	IsReady        bool
	VerdictLabel   string
	MergeRisk      string
	MergeRiskTone  string
	WhatNeeded     string
	EstTime        string
	Hardware       string
	OnlineHW       string
	CanSendToTest  bool
	FullHTML       template.HTML
	PRURL          string
	ValuePropURL   string
	CaseURL        string
	TestURL        string
	DeclineURL     string
}

type parsedTestRec struct {
	WhatNeeded string
	EstTime    string
	Hardware   string
}

// parseTestRecSummary extracts the executive summary (What's needed, Estimated time, Recommended
// hardware) from a Test Recommendation markdown block without requiring rigid headings.
func parseTestRecSummary(md string) parsedTestRec {
	md = strings.TrimSpace(md)
	if md == "" {
		return parsedTestRec{}
	}
	var out parsedTestRec
	section := ""
	var whatLines, timeLines, hwLines []string
	for _, raw := range strings.Split(md, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		cleanHdr := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimLeft(line, "#*-•> "), "*`: ")))
		if strings.HasPrefix(cleanHdr, "optional test recommendation") || strings.HasPrefix(cleanHdr, "test recommendation") {
			continue
		}
		switch {
		case strings.HasPrefix(cleanHdr, "what to cover") || strings.HasPrefix(cleanHdr, "risk hypotheses") || strings.HasPrefix(cleanHdr, "what's needed") || strings.HasPrefix(cleanHdr, "summary"):
			section = "what"
			if _, after, ok := strings.Cut(line, ":"); ok {
				if rest := cleanInlineMD(after); rest != "" && !strings.HasPrefix(strings.ToLower(rest), "(") {
					whatLines = append(whatLines, rest)
				}
			}
			continue
		case strings.HasPrefix(cleanHdr, "estimated time") || strings.HasPrefix(cleanHdr, "duration") || strings.HasPrefix(cleanHdr, "time estimate"):
			section = "time"
			if _, after, ok := strings.Cut(line, ":"); ok {
				if rest := cleanInlineMD(after); rest != "" {
					timeLines = append(timeLines, rest)
				}
			}
			continue
		case strings.HasPrefix(cleanHdr, "hardware required") || strings.HasPrefix(cleanHdr, "recommended hardware") || strings.HasPrefix(cleanHdr, "hardware"):
			section = "hw"
			if _, after, ok := strings.Cut(line, ":"); ok {
				if rest := cleanInlineMD(after); rest != "" {
					hwLines = append(hwLines, rest)
				}
			}
			continue
		case strings.HasPrefix(cleanHdr, "expected benefit") || strings.HasPrefix(cleanHdr, "benefit") || strings.HasPrefix(cleanHdr, "why test"):
			section = "benefit"
			continue
		}
		txt := cleanInlineMD(strings.TrimLeft(line, "-*• "))
		if txt == "" {
			continue
		}
		switch section {
		case "what":
			if len(whatLines) < 3 {
				whatLines = append(whatLines, txt)
			}
		case "time":
			if len(timeLines) < 1 {
				timeLines = append(timeLines, txt)
			}
		case "hw":
			if len(hwLines) < 2 {
				hwLines = append(hwLines, txt)
			}
		default:
			if len(whatLines) < 2 {
				whatLines = append(whatLines, txt)
			}
		}
	}
	out.WhatNeeded = truncateText(strings.Join(whatLines, " "), 340)
	out.EstTime = truncateText(strings.Join(timeLines, " "), 90)
	hw := strings.Join(hwLines, " ")
	if first := splitDecisionSentences(hw); len(first) > 0 {
		hw = first[0]
	}
	out.Hardware = truncateText(hw, 90)
	return out
}

func cleanInlineMD(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.TrimPrefix(s, "*")
	s = strings.TrimSuffix(s, "*")
	return strings.Join(strings.Fields(s), " ")
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	cut := s[:maxLen]
	if sp := strings.LastIndex(cut, " "); sp > maxLen/2 {
		cut = cut[:sp]
	}
	return strings.TrimRight(cut, ".,;:- ") + "…"
}

var (
	reDecisionIssueRef = regexp.MustCompile(`(?:^|[\s(` + "`" + `\[(,;])#([1-9][0-9]{0,5})\b`)
	reDecisionFileRef  = regexp.MustCompile(`([A-Za-z0-9_./-]+\.(?:rs|py|go|md|txt|proto|cu|cuh|c|cc|cpp|h|hpp|toml|yaml|yml|json)):([1-9][0-9]*)(?:-([1-9][0-9]*))?`)
	reNumberedItem     = regexp.MustCompile(`^[0-9]{1,2}\.\s+`)
)

type ownerDecisionBrief struct {
	Title    string
	BodyMD   string
	RefLinks []decisionRefLink
}

// extractOwnerDecisionBrief extracts the complete numbered Blocker / Should Fix finding block that
// requests owner/maintainer sign-off (preserving all impact & fix sub-bullets without mid-sentence
// truncation) and pulls direct GitHub links to referenced PRs/issues (#262, #126) and files:lines
// (AGENTS.md:205-208, schema.rs:183) so an owner can review the exact nuance in one click.
func extractOwnerDecisionBrief(report, wsName, headSHA string, selfPR int) ownerDecisionBrief {
	needles := []string{
		"maintainer sign-off",
		"owner sign-off",
		"maintainer decision",
		"owner decision",
		"maintainer design decision",
		"charter exception",
	}
	matchesNeedle := func(s string) bool {
		low := strings.ToLower(s)
		for _, nd := range needles {
			if strings.Contains(low, nd) {
				return true
			}
		}
		return false
	}

	// 1. First pass: scan ## Blockers / ## Should Fix / numbered findings for complete finding blocks.
	lines := strings.Split(report, "\n")
	section := ""
	type block struct {
		sec   string
		title string
		lines []string
	}
	var blocks []block
	var cur *block
	flush := func() {
		if cur != nil {
			blocks = append(blocks, *cur)
			cur = nil
		}
	}
	for _, raw := range lines {
		trim := strings.TrimSpace(raw)
		if strings.HasPrefix(trim, "#") {
			flush()
			hdr := strings.ToLower(strings.TrimLeft(trim, "# "))
			switch {
			case strings.Contains(hdr, "blocker"):
				section = "blockers"
			case strings.Contains(hdr, "should fix") || strings.Contains(hdr, "should-fix"):
				section = "should_fix"
			case strings.Contains(hdr, "pre-merge") || strings.Contains(hdr, "recommendation"):
				section = "preamble"
			default:
				section = "other"
			}
			continue
		}
		if section == "blockers" || section == "should_fix" || section == "other" {
			if reNumberedItem.MatchString(trim) && !strings.HasPrefix(raw, "  ") && !strings.HasPrefix(raw, "\t") {
				flush()
				first := reNumberedItem.ReplaceAllString(trim, "")
				cur = &block{sec: section, title: first, lines: []string{first}}
				continue
			}
			if cur != nil {
				if trim == "" {
					// Keep blank line only if next line is indented; flush on paragraph break.
					flush()
				} else {
					cur.lines = append(cur.lines, raw)
				}
			}
		}
	}
	flush()

	var matchedMD []string
	title := ""
	for _, b := range blocks {
		joined := strings.Join(b.lines, "\n")
		if !matchesNeedle(joined) {
			continue
		}
		if title == "" {
			title = extractFindingTitle(b.title)
		}
		// Render finding as clean scannable bullets: bold heading + sub-bullets (splitting prose
		// sentences into bullets when the finding has no nested sub-bullets).
		var rendered []string
		rendered = append(rendered, b.lines[0])
		if len(b.lines) > 1 {
			for _, sub := range b.lines[1:] {
				s := strings.TrimPrefix(strings.TrimPrefix(sub, "   "), "  ")
				if strings.TrimSpace(s) != "" && !strings.HasPrefix(strings.TrimSpace(s), "-") && !strings.HasPrefix(strings.TrimSpace(s), "*") {
					s = "- " + strings.TrimSpace(s)
				}
				rendered = append(rendered, s)
			}
		} else {
			// Single-line prose finding (e.g. "1. **Title.** Sentence 1. Sentence 2.") -> break into title + bullets.
			head := b.lines[0]
			if idx := strings.Index(head, "**"); idx >= 0 {
				if end := strings.Index(head[idx+2:], "**"); end > 0 {
					endPos := idx + 2 + end + 2
					rest := strings.TrimSpace(strings.TrimLeft(head[endPos:], ".:—–- "))
					if rest != "" {
						rendered = []string{head[:endPos]}
						for _, sent := range splitDecisionSentences(rest) {
							if len(sent) >= 12 {
								rendered = append(rendered, "- "+sent)
							}
						}
					}
				}
			}
		}
		matchedMD = append(matchedMD, strings.Join(rendered, "\n"))
		if len(matchedMD) >= 2 {
			break
		}
	}

	var bodyMD string
	if len(matchedMD) > 0 {
		bodyMD = strings.Join(matchedMD, "\n\n")
	} else {
		// Fallback: extract the exact matching sentence(s) as bullet points.
		if fb := extractOwnerDecisionExcerpt(report); fb != "" {
			var bullets []string
			for _, sent := range splitDecisionSentences(fb) {
				if len(sent) >= 12 {
					bullets = append(bullets, "- "+sent)
				}
			}
			if len(bullets) > 0 {
				bodyMD = strings.Join(bullets, "\n")
			} else {
				bodyMD = "- " + fb
			}
		}
	}
	if bodyMD == "" {
		return ownerDecisionBrief{}
	}

	// Extract clickable GitHub nuance links (referenced PRs/issues and file:line citations).
	var refs []decisionRefLink
	seenRef := map[string]bool{}
	if wsName != "" {
		for _, m := range reDecisionIssueRef.FindAllStringSubmatch(bodyMD, -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil || n <= 0 || n == selfPR {
				continue
			}
			lbl := fmt.Sprintf("#%d", n)
			if seenRef[lbl] {
				continue
			}
			seenRef[lbl] = true
			refs = append(refs, decisionRefLink{
				Label: lbl,
				URL:   fmt.Sprintf("https://github.com/%s/issues/%d", wsName, n),
				Kind:  "issue",
			})
			if len(refs) >= 6 {
				break
			}
		}
		refSHA := strings.TrimSpace(headSHA)
		if refSHA == "" {
			refSHA = "main"
		}
		fileCount := 0
		for _, m := range reDecisionFileRef.FindAllStringSubmatch(bodyMD, -1) {
			fpath, l1, l2 := m[1], m[2], m[3]
			lbl := fpath + ":" + l1
			anchor := "#L" + l1
			if l2 != "" {
				lbl += "-" + l2
				anchor += "-L" + l2
			}
			if seenRef[lbl] {
				continue
			}
			seenRef[lbl] = true
			shortLbl := lbl
			if slash := strings.LastIndex(fpath, "/"); slash >= 0 {
				shortLbl = fpath[slash+1:] + ":" + l1
				if l2 != "" {
					shortLbl += "-" + l2
				}
			}
			refs = append(refs, decisionRefLink{
				Label: shortLbl,
				URL:   fmt.Sprintf("https://github.com/%s/blob/%s/%s%s", wsName, refSHA, fpath, anchor),
				Kind:  "file",
			})
			fileCount++
			if fileCount >= 5 {
				break
			}
		}
	}
	return ownerDecisionBrief{Title: title, BodyMD: bodyMD, RefLinks: refs}
}

func splitDecisionSentences(line string) []string {
	var out []string
	start := 0
	for i := 0; i < len(line); i++ {
		if (line[i] == '.' || line[i] == '?' || line[i] == '!') && (i+1 == len(line) || line[i+1] == ' ') {
			seg := strings.TrimSpace(line[start : i+1])
			if seg != "" {
				out = append(out, seg)
			}
			start = i + 1
		}
	}
	if rest := strings.TrimSpace(line[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

// extractFindingTitle pulls the bold heading from a finding's opening line, if present.
func extractFindingTitle(line string) string {
	if s := strings.Index(line, "**"); s >= 0 {
		rest := line[s+2:]
		if e := strings.Index(rest, "**"); e > 0 {
			return cleanInlineMD(rest[:e])
		}
	}
	return truncateText(cleanInlineMD(line), 140)
}

// extractOwnerDecisionExcerpt extracts the exact plain-text sentence(s) from a review report
// stating what the owner/maintainer is being asked to decide (preferring actionable Blockers /
// Should Fix / Fix bullets over opening boilerplate). Returns "" if no explicit owner-decision
// sentence is present so false positives are dropped cleanly.
func extractOwnerDecisionExcerpt(report string) string {
	needles := []string{
		"maintainer sign-off",
		"owner sign-off",
		"maintainer decision",
		"owner decision",
		"maintainer design decision",
		"charter exception",
	}
	matchesNeedle := func(s string) bool {
		low := strings.ToLower(s)
		for _, nd := range needles {
			if strings.Contains(low, nd) {
				return true
			}
		}
		return false
	}
	splitSentences := func(line string) []string {
		var out []string
		start := 0
		for i := 0; i < len(line); i++ {
			if (line[i] == '.' || line[i] == '?' || line[i] == '!') && (i+1 == len(line) || line[i+1] == ' ') {
				// Avoid splitting inside file extensions/paths like "schema.rs" or "docs/cli-design.md".
				if i+1 < len(line) && line[i+1] != ' ' {
					continue
				}
				seg := strings.TrimSpace(line[start : i+1])
				if seg != "" {
					out = append(out, seg)
				}
				start = i + 1
			}
		}
		if rest := strings.TrimSpace(line[start:]); rest != "" {
			out = append(out, rest)
		}
		return out
	}

	var preferred, fallback []string
	seen := map[string]bool{}
	inDetailSection := false
	for _, raw := range strings.Split(report, "\n") {
		trim := strings.TrimSpace(raw)
		if trim == "" {
			continue
		}
		if strings.HasPrefix(trim, "#") {
			hdr := strings.ToLower(trim)
			if strings.Contains(hdr, "blocker") || strings.Contains(hdr, "should fix") || strings.Contains(hdr, "decision") || strings.Contains(hdr, "sign-off") {
				inDetailSection = true
			} else if strings.Contains(hdr, "recommendation") {
				inDetailSection = false
			}
			continue
		}
		cleaned := cleanInlineMD(strings.TrimLeft(trim, "-*•> "))
		if len(cleaned) < 15 || !matchesNeedle(cleaned) {
			continue
		}
		if strings.HasPrefix(cleaned, "[PASS]") || strings.Contains(strings.ToLower(cleaned), "good to have") {
			continue
		}
		// Strip leading numbered list marker ("1. ", "2. ") and leading "Fix: " label for cleaner reading.
		if dot := strings.Index(cleaned, ". "); dot > 0 && dot <= 3 {
			allDigits := true
			for _, r := range cleaned[:dot] {
				if r < '0' || r > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				cleaned = strings.TrimSpace(cleaned[dot+2:])
			}
		}
		for _, sent := range splitSentences(cleaned) {
			if !matchesNeedle(sent) || len(sent) < 15 {
				continue
			}
			sent = strings.TrimPrefix(sent, "Fix: ")
			sent = strings.TrimPrefix(sent, "[WARN] ")
			sent = strings.TrimPrefix(sent, "[FAIL] ")
			key := strings.ToLower(sent)
			if seen[key] {
				continue
			}
			seen[key] = true
			if inDetailSection || strings.HasPrefix(trim, "-") || strings.HasPrefix(trim, "*") {
				preferred = append(preferred, sent)
			} else {
				fallback = append(fallback, sent)
			}
		}
	}
	chosen := preferred
	if len(chosen) == 0 {
		chosen = fallback
	}
	if len(chosen) == 0 {
		return ""
	}
	if len(chosen) > 2 {
		chosen = chosen[:2]
	}
	return truncateText(strings.Join(chosen, " "), 420)
}

func formatExpiresIn(exp, nowT time.Time) string {
	if exp.IsZero() {
		return ""
	}
	d := exp.Sub(nowT)
	if d <= 0 {
		return "expiring"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm left", int(d.Minutes())+1)
	}
	h := int(d.Hours())
	if h < 48 {
		return fmt.Sprintf("%dh left", h)
	}
	return fmt.Sprintf("%dd left", h/24)
}

// matchesPRSearch reports whether a PR matches a cross-tab search query q (#number, number, title,
// author, author Discord handle, or repository name).
func matchesPRSearch(wsName string, number int, title, author, authorDiscord, q string) bool {
	q = strings.TrimSpace(q)
	if q == "" {
		return true
	}
	ql := strings.ToLower(q)
	numQ := strings.TrimPrefix(ql, "#")
	if numQ != "" {
		if n, err := strconv.Atoi(numQ); err == nil && n == number {
			return true
		}
	}
	if strings.Contains(strconv.Itoa(number), numQ) && numQ != "" {
		// Only match numeric substring if user typed digits (e.g. "829" or "#829").
		allDigits := true
		for _, r := range numQ {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return strings.Contains(strings.ToLower(title), ql) ||
		strings.Contains(strings.ToLower(author), ql) ||
		strings.Contains(strings.ToLower(authorDiscord), ql) ||
		strings.Contains(strings.ToLower(wsName), ql)
}

// appendCaseNote appends a finalized contribution to an existing (or newly opened) PR/issue case file.
func (s *Server) appendCaseNote(ws *store.Workspace, number int, kind, title, heading, body string) (*store.Case, error) {
	c, err := s.st.CaseByNumber(ws.ID, number)
	if err != nil {
		if kind == "" {
			kind = "pr"
		}
		c, _, err = s.st.OpenCase(ws, number, kind, title, fmt.Sprintf("Opened for %s", heading))
		if err != nil {
			return nil, err
		}
	}
	id, err := s.st.StartContribution(c.UUID, heading)
	if err != nil {
		return c, err
	}
	if err := s.st.SetDraft(id, strings.TrimSpace(body)); err != nil {
		return c, err
	}
	if _, err := s.st.FinalizeContribution(id); err != nil {
		return c, err
	}
	return c, nil
}

// appendCharterAdjudication appends a dated, PR-linked owner decision under `## Owner Adjudications`
// in the workspace's versioned Charter so future agents & frontier reviewers automatically see it.
func (s *Server) appendCharterAdjudication(ws *store.Workspace, itemNumber int, decision string, actor *store.User) (int, error) {
	decision = strings.Join(strings.Fields(strings.TrimSpace(decision)), " ")
	if decision == "" {
		return 0, nil
	}
	curRev := 0
	curBody := ""
	if ch, err := s.st.Charter(ws.ID, 0); err == nil && ch != nil {
		curRev = ch.Rev
		curBody = strings.TrimRight(ch.Body, "\n")
	}
	who := "maintainer"
	if actor != nil && strings.TrimSpace(actor.Username) != "" {
		who = actor.Username
	}
	dateStr := s.clockNow().UTC().Format("2006-01-02")
	bullet := fmt.Sprintf("- **%s (PR #%d, %s):** %s", dateStr, itemNumber, who, decision)
	if itemNumber <= 0 {
		bullet = fmt.Sprintf("- **%s (%s):** %s", dateStr, who, decision)
	}
	const heading = "## Owner Adjudications"
	var nextBody string
	if strings.Contains(curBody, heading) {
		nextBody = curBody + "\n" + bullet + "\n"
	} else if curBody == "" {
		nextBody = heading + "\n\n" + bullet + "\n"
	} else {
		nextBody = curBody + "\n\n" + heading + "\n\n" + bullet + "\n"
	}
	return s.st.SaveCharter(ws.ID, curRev, nextBody, actor)
}

func safeReturnPath(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return fallback
	}
	return raw
}

func appendQueryParam(rawURL, key, val string) string {
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + url.QueryEscape(key) + "=" + url.QueryEscape(val)
}

// declineMergeReadyTest marks an optional hardware test recommendation as declined for the PR's
// current commit SHA, logs a brief note in the Case File, and clears it from Pending Decisions.
func (s *Server) declineMergeReadyTest(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	back := safeReturnPath(r.PostForm.Get("from"), "/merge-ready?show=decisions")
	headSHA := strings.TrimSpace(r.PostForm.Get("sha"))
	title := fmt.Sprintf("PR #%d", num)
	if meta, merr := s.st.ItemMeta(ws.ID, num); merr == nil && meta != nil && headSHA == "" {
		headSHA = strings.TrimSpace(meta.HeadSHA)
	}
	caseUUID := ""
	if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
		caseUUID = c.UUID
	}
	if err := s.st.DeclinePRQueueTest(ws.ID, num, caseUUID, headSHA); err != nil {
		http.Redirect(w, r, appendQueryParam(back, "error", "Could not decline testing: "+err.Error()), http.StatusSeeOther)
		return
	}
	shortSHA := headSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	note := fmt.Sprintf("Optional hardware testing declined by %s", me(r).Name())
	if shortSHA != "" {
		note += fmt.Sprintf(" for commit `%s`", shortSHA)
	}
	note += "."
	if reason := strings.TrimSpace(r.PostForm.Get("reason")); reason != "" {
		note += "\n\n" + reason
	}
	_, _ = s.appendCaseNote(ws, num, "pr", title, "Testing Decision", note)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("declined optional hardware testing for pull request #%d", num))
	http.Redirect(w, r, appendQueryParam(back, "notice", fmt.Sprintf("Declined hardware testing for %s #%d.", discordRepoPrefix(ws.Name), num)), http.StatusSeeOther)
}

// recordMergeReadyOwnerDecision saves an owner/maintainer adjudication for a PR into its Case File
// (clearing it from Pending Decisions for the current commit) and optionally appends it to the
// Workspace Charter under `## Owner Adjudications`.
func (s *Server) recordMergeReadyOwnerDecision(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	back := safeReturnPath(r.PostForm.Get("from"), "/merge-ready?show=decisions")
	action := strings.ToLower(strings.TrimSpace(r.PostForm.Get("action")))
	decision := strings.TrimSpace(r.PostForm.Get("decision"))
	headSHA := strings.TrimSpace(r.PostForm.Get("sha"))
	title := fmt.Sprintf("PR #%d", num)
	if meta, merr := s.st.ItemMeta(ws.ID, num); merr == nil && meta != nil && headSHA == "" {
		headSHA = strings.TrimSpace(meta.HeadSHA)
	}
	shortSHA := headSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	if action == "dismiss" || action == "decline" {
		if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil && headSHA != "" {
			_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
		} else if headSHA != "" {
			if c, err := s.appendCaseNote(ws, num, "pr", title, "Owner Decision", fmt.Sprintf("Owner adjudication dismissed by %s (commit `%s`).", me(r).Name(), shortSHA)); err == nil && c != nil {
				_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
			}
		}
		if decision != "" {
			note := fmt.Sprintf("Owner adjudication declined by %s (commit `%s`): %s", me(r).Name(), shortSHA, decision)
			_, _ = s.appendCaseNote(ws, num, "pr", title, "Owner Decision", note)
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("dismissed owner decision prompt on pull request #%d", num))
		http.Redirect(w, r, appendQueryParam(back, "notice", fmt.Sprintf("Dismissed owner decision for %s #%d.", discordRepoPrefix(ws.Name), num)), http.StatusSeeOther)
		return
	}
	if decision == "" {
		http.Redirect(w, r, appendQueryParam(back, "error", "Enter your decision before submitting, or click Decline / Dismiss."), http.StatusSeeOther)
		return
	}
	if len(decision) > 4000 {
		decision = decision[:4000]
	}
	entry := fmt.Sprintf("**Owner Decision by %s**", me(r).Name())
	if shortSHA != "" {
		entry += fmt.Sprintf(" (commit `%s`)", shortSHA)
	}
	entry += "\n\n" + decision
	c, cerr := s.appendCaseNote(ws, num, "pr", title, "Owner Decision", entry)
	if cerr != nil {
		http.Redirect(w, r, appendQueryParam(back, "error", "Could not save decision to case file: "+cerr.Error()), http.StatusSeeOther)
		return
	}
	if c != nil && headSHA != "" {
		_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
	}
	notice := fmt.Sprintf("Recorded owner decision for %s #%d in Case File.", discordRepoPrefix(ws.Name), num)
	if r.PostForm.Get("amend_charter") == "on" {
		if rev, aerr := s.appendCharterAdjudication(ws, num, decision, me(r)); aerr != nil {
			http.Redirect(w, r, appendQueryParam(back, "error", "Saved to Case File, but could not amend Charter: "+aerr.Error()), http.StatusSeeOther)
			return
		} else if rev > 0 {
			notice = fmt.Sprintf("Recorded owner decision for %s #%d in Case File and amended Charter (rev %d).", discordRepoPrefix(ws.Name), num, rev)
		}
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("recorded owner decision on pull request #%d", num))
	http.Redirect(w, r, appendQueryParam(back, "notice", notice), http.StatusSeeOther)
}

// cachedOwnerBrief stores the per-commit LLM-distilled owner decision brief in
// case_values['merge_ready:owner_brief'] so /merge-ready?show=decisions loads in <100ms while
// presenting crisp bullet points (and filtering out non-blocking "[PASS]" nice-to-have notes).
type cachedOwnerBrief struct {
	SHA      string `json:"sha"`
	Needed   bool   `json:"needed"`
	Markdown string `json:"markdown,omitempty"`
}

func parseCachedOwnerBrief(raw, headSHA string) (*cachedOwnerBrief, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var cb cachedOwnerBrief
	if json.Unmarshal([]byte(raw), &cb) != nil {
		return nil, false
	}
	if headSHA != "" && cb.SHA != "" && !shaMatches(headSHA, cb.SHA) {
		return nil, false
	}
	return &cb, true
}

// distillOwnerBriefAsync runs a single non-blocking LLM call using the workspace's pooled default
// agent model (e.g. deepseek-4.1-flash-1017) to decide whether the PR truly has a blocking owner
// policy/scope/charter decision and, if so, format a crisp bulleted brief cached per commit SHA.
func (s *Server) distillOwnerBriefAsync(ws *store.Workspace, it store.MergeReadyItem) {
	if ws == nil || it.CaseUUID == "" || strings.TrimSpace(it.ReviewReport) == "" {
		return
	}
	key := fmt.Sprintf("%d:%d:%s", ws.ID, it.Number, it.HeadSHA)
	if _, loaded := s.ownerBriefRunning.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	go func() {
		defer s.ownerBriefRunning.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		_, g, err := s.loadWorkflow(ws, workflow.PR)
		if err != nil {
			return
		}
		ref := g.Defaults.Agent
		if !ref.Set() {
			ref = g.Defaults.Decision
		}
		if !ref.Set() {
			return
		}
		p, apiKey, release, _, err := s.acquireStepModel(ctx, ws, ref, false, nil, true)
		if err != nil {
			return
		}
		defer release(nil)
		if p.Kind != store.KindOpenAI {
			return
		}

		report := strings.TrimSpace(it.ReviewReport)
		if len(report) > 14000 {
			report = report[:14000]
		}
		vp := strings.TrimSpace(it.ValueProp)
		if len(vp) > 3000 {
			vp = vp[:3000]
		}
		prompt := fmt.Sprintf(`Repository: %s
PR #%d: %s
Author: %s

Value Proposition:
%s

Latest Code Review Report:
%s

Task:
Determine whether this PR has a GENUINE, UNRESOLVED, BLOCKING owner/maintainer policy, scope, architecture, design-invariant, or Charter decision that the repository owner must adjudicate before merge.
- Do NOT count ordinary code bugs, missing tests/benchmarks, or "[PASS]" nice-to-have notes.
- If NO genuine blocking owner decision is required, reply with ONLY the single word: NONE
- Otherwise, write a crisp, well-organized brief for a busy repository owner using ONLY this structure (no preamble, no extra headings):

**Decision:** <One clear sentence stating the exact question or choice the owner needs to decide.>

- **Background:** <1–2 concise sentences explaining what the PR changes and which prior PR, issue, or design invariant it affects (keep exact #numbers and file:line refs).>
- **Why owner input is needed:** <1–2 concise sentences explaining the tradeoff or risk that prevents the reviewer from deciding alone.>
- **Options:** <Concrete option A vs. option B.>`,
			ws.Name, it.Number, it.Title, it.Author, vp, report)

		model := &agent.OpenAI{Endpoint: p.Endpoint, Key: apiKey, Model: ref.Model}
		msg, _, err := model.Complete(ctx, []agent.Message{
			{Role: "system", Content: "You distill technical PR reviews into ultra-clear, concise executive briefs for repository owners. Follow the requested format strictly."},
			{Role: "user", Content: prompt},
		}, nil)
		if err != nil {
			return
		}
		out := strings.TrimSpace(msg.Content)
		if out == "" {
			return
		}
		cb := cachedOwnerBrief{SHA: it.HeadSHA}
		upper := strings.ToUpper(strings.Trim(out, ".`*_ \n\t"))
		if upper == "NONE" || strings.HasPrefix(upper, "NONE\n") || strings.HasPrefix(upper, "NONE —") || strings.HasPrefix(upper, "NONE:") {
			cb.Needed = false
		} else {
			cb.Needed = true
			cb.Markdown = out
		}
		if b, merr := json.Marshal(cb); merr == nil {
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:owner_brief", string(b), "owner_brief")
		}
	}()
}
