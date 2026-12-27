package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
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
	DetailsHTML   template.HTML
	DetailsLabel  string
	Question      string
	PRURL         string
	CaseURL       string
	RunURL        string
	DecideURL     string
	ExpiresIn     string
}

// ownerDecisionPathView is one rendered decision option (e.g. Path A / Path B) with its Pros and Cons.
type ownerDecisionPathView struct {
	Index int // 1-based index matching cachedOwnerBrief.Paths[Index-1]
	Label string
	Pros  []template.HTML
	Cons  []template.HTML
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
	ContentionHTML template.HTML
	EssenceHTML    template.HTML
	Paths          []ownerDecisionPathView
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

	refs := extractDecisionRefLinks(bodyMD, wsName, headSHA, selfPR)
	return ownerDecisionBrief{Title: title, BodyMD: bodyMD, RefLinks: refs}
}

var knownRootRepoFiles = map[string]bool{
	"agents.md":       true,
	"claude.md":       true,
	"readme.md":       true,
	"contributing.md": true,
	"cargo.toml":      true,
	"pyproject.toml":  true,
	"go.mod":          true,
	"makefile":        true,
	"dockerfile":      true,
	"uv.lock":         true,
}

// extractDecisionRefLinks pulls deduplicated, valid clickable GitHub nuance links (referenced
// prior PRs/issues and repo file:line citations) from decision text. Bare filenames without a
// directory prefix (e.g. "schema.rs:183") are skipped unless they are known repo-root files so
// we never emit duplicate chips or broken GitHub blob URLs.
func extractDecisionRefLinks(text, wsName, headSHA string, selfPR int) []decisionRefLink {
	if wsName == "" || strings.TrimSpace(text) == "" {
		return nil
	}
	var refs []decisionRefLink
	seenIssue := map[int]bool{}
	for _, m := range reDecisionIssueRef.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 || n == selfPR || seenIssue[n] {
			continue
		}
		seenIssue[n] = true
		refs = append(refs, decisionRefLink{
			Label: fmt.Sprintf("#%d", n),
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
	seenFull := map[string]bool{}
	seenShort := map[string]bool{}
	fileCount := 0
	for _, m := range reDecisionFileRef.FindAllStringSubmatch(text, -1) {
		fpath, l1, l2 := strings.TrimPrefix(m[1], "./"), m[2], m[3]
		if !strings.Contains(fpath, "/") && !knownRootRepoFiles[strings.ToLower(fpath)] {
			continue
		}
		fullKey := strings.ToLower(fpath) + ":" + l1
		anchor := "#L" + l1
		if l2 != "" {
			fullKey += "-" + l2
			anchor += "-L" + l2
		}
		if seenFull[fullKey] {
			continue
		}
		shortLbl := fpath + ":" + l1
		if slash := strings.LastIndex(fpath, "/"); slash >= 0 {
			shortLbl = fpath[slash+1:] + ":" + l1
		}
		if l2 != "" {
			shortLbl += "-" + l2
		}
		if seenShort[strings.ToLower(shortLbl)] {
			continue
		}
		seenFull[fullKey] = true
		seenShort[strings.ToLower(shortLbl)] = true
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
	return refs
}

var (
	reBracketIssueRef = regexp.MustCompile(`\[#([1-9][0-9]{0,5})\]([^(\[]|$)`)
	reBareIssueRef    = regexp.MustCompile(`(^|[\s(;,])#([1-9][0-9]{0,5})\b`)
)

// linkifyBriefIssueRefs turns inline `[#262]` or `#262` mentions inside an executive brief into
// clickable Markdown links pointing to the repository's GitHub issue/PR page.
func linkifyBriefIssueRefs(text, wsName string, selfPR int) string {
	if wsName == "" || strings.TrimSpace(text) == "" {
		return text
	}
	// First upgrade explicit `[#262]` (not already a Markdown `[#262](url)` link).
	out := reBracketIssueRef.ReplaceAllStringFunc(text, func(m string) string {
		sub := reBracketIssueRef.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		n, err := strconv.Atoi(sub[1])
		if err != nil || n <= 0 {
			return m
		}
		return fmt.Sprintf("[#%d](https://github.com/%s/issues/%d)%s", n, wsName, n, sub[2])
	})
	// Next upgrade bare `#262` tokens (avoiding already-linked `[#262](...)` since `[` is not in the prefix class).
	out = reBareIssueRef.ReplaceAllStringFunc(out, func(m string) string {
		sub := reBareIssueRef.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		n, err := strconv.Atoi(sub[2])
		if err != nil || n <= 0 || n == selfPR {
			return m
		}
		return fmt.Sprintf("%s[#%d](https://github.com/%s/issues/%d)", sub[1], n, wsName, n)
	})
	return out
}

// looksLikeOwnerDecision reports whether a review report appears to request explicit owner or
// maintainer sign-off or a Charter exception (used to pre-warm executive briefs on publish).
func looksLikeOwnerDecision(report string) bool {
	low := strings.ToLower(report)
	for _, nd := range []string{
		"maintainer sign-off",
		"owner sign-off",
		"maintainer decision",
		"owner decision",
		"maintainer design decision",
		"charter exception",
	} {
		if strings.Contains(low, nd) {
			return true
		}
	}
	return false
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

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func writeDecisionJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// formatDecisionActor returns an unambiguous, auditable identity string for Case File records
// (e.g. "Derek Yates (derek)" when display name differs from username, or "lukealonso").
func formatDecisionActor(u *store.User) string {
	if u == nil {
		return "unknown"
	}
	name := strings.TrimSpace(u.Name())
	user := strings.TrimSpace(u.Username)
	if name == "" {
		if user != "" {
			return user
		}
		return "unknown"
	}
	if user != "" && !strings.EqualFold(name, user) {
		return fmt.Sprintf("%s (%s)", name, user)
	}
	return name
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
	wantJSON := wantsJSON(r)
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
		if wantJSON {
			writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not decline testing: " + err.Error()})
			return
		}
		http.Redirect(w, r, appendQueryParam(back, "error", "Could not decline testing: "+err.Error()), http.StatusSeeOther)
		return
	}
	shortSHA := headSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	note := fmt.Sprintf("Optional hardware testing declined by %s on %s", formatDecisionActor(me(r)), s.clockNow().UTC().Format("2006-01-02 15:04 UTC"))
	if shortSHA != "" {
		note += fmt.Sprintf(" for commit `%s`", shortSHA)
	}
	note += "."
	if reason := strings.TrimSpace(r.PostForm.Get("reason")); reason != "" {
		note += "\n\n" + reason
	}
	_, _ = s.appendCaseNote(ws, num, "pr", title, "Testing Decision", note)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("declined optional hardware testing for pull request #%d", num))
	msg := fmt.Sprintf("Declined hardware testing for %s #%d.", discordRepoPrefix(ws.Name), num)
	if wantJSON {
		writeDecisionJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
		return
	}
	http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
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
	wantJSON := wantsJSON(r)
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
	actorLabel := formatDecisionActor(me(r))
	tsLabel := s.clockNow().UTC().Format("2006-01-02 15:04 UTC")
	if action == "dismiss" || action == "decline" {
		note := fmt.Sprintf("**Owner Adjudication Dismissed by %s** on %s", actorLabel, tsLabel)
		if shortSHA != "" {
			note += fmt.Sprintf(" (commit `%s`)", shortSHA)
		}
		if decision != "" {
			note += "\n\n**Notes:** " + decision
		}
		if c, cerr := s.appendCaseNote(ws, num, "pr", title, "Owner Decision", note); cerr == nil && c != nil && headSHA != "" {
			_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
		} else if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil && headSHA != "" {
			_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("dismissed owner decision prompt on pull request #%d", num))
		msg := fmt.Sprintf("Dismissed owner decision for %s #%d.", discordRepoPrefix(ws.Name), num)
		if wantJSON {
			writeDecisionJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
			return
		}
		http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
		return
	}
	selectedPathIdx, _ := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("path")))
	var cachedBrief *cachedOwnerBrief
	if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
		if vals, verr := s.st.CaseValues(c.UUID); verr == nil {
			if cb, ok := parseCachedOwnerBrief(vals["merge_ready:owner_brief"], headSHA); ok {
				cachedBrief = cb
			}
		}
	}
	chosenPath := resolveChosenOwnerPath(cachedBrief, selectedPathIdx, decision)
	if chosenPath == nil && selectedPathIdx > 0 {
		if fallbackLbl := strings.TrimSpace(r.PostForm.Get(fmt.Sprintf("path_label_%d", selectedPathIdx))); fallbackLbl != "" {
			chosenPath = &ownerBriefPath{Label: fallbackLbl}
		}
	}
	if decision == "" && chosenPath == nil {
		msg := "Select a path or enter your decision before submitting, or click Decline / Dismiss."
		if wantJSON {
			writeDecisionJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
			return
		}
		http.Redirect(w, r, appendQueryParam(back, "error", msg), http.StatusSeeOther)
		return
	}
	if len(decision) > 4000 {
		decision = decision[:4000]
	}
	entry, charterSummary := formatGroundedOwnerDecision(actorLabel, tsLabel, shortSHA, cachedBrief, chosenPath, decision)
	c, cerr := s.appendCaseNote(ws, num, "pr", title, "Owner Decision", entry)
	if cerr != nil {
		msg := "Could not save decision to case file: " + cerr.Error()
		if wantJSON {
			writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": msg})
			return
		}
		http.Redirect(w, r, appendQueryParam(back, "error", msg), http.StatusSeeOther)
		return
	}
	if c != nil && headSHA != "" {
		_ = s.st.SetCaseValue(c.UUID, "merge_ready:owner_decision_sha", headSHA, "owner_decision")
	}
	notice := fmt.Sprintf("Recorded owner decision for %s #%d in Case File.", discordRepoPrefix(ws.Name), num)
	if r.PostForm.Get("amend_charter") == "on" {
		if rev, aerr := s.appendCharterAdjudication(ws, num, charterSummary, me(r)); aerr != nil {
			msg := "Saved to Case File, but could not amend Charter: " + aerr.Error()
			if wantJSON {
				writeDecisionJSON(w, http.StatusInternalServerError, map[string]any{"error": msg})
				return
			}
			http.Redirect(w, r, appendQueryParam(back, "error", msg), http.StatusSeeOther)
			return
		} else if rev > 0 {
			notice = fmt.Sprintf("Recorded owner decision for %s #%d in Case File and amended Charter (rev %d).", discordRepoPrefix(ws.Name), num, rev)
		}
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("recorded owner decision on pull request #%d", num))
	var reReviewRunID int64
	if evID := s.findOwnerDecisionEventNode(ws); evID != "" {
		chosenLabel := ""
		if chosenPath != nil {
			chosenLabel = chosenPath.Label
		}
		contention := ""
		if cachedBrief != nil {
			contention = strings.TrimSpace(cachedBrief.Contention)
		}
		guidance := fmt.Sprintf(
			"Owner decision recorded by %s. Re-review this PR taking this policy/design direction into account.\n"+
				"IMPORTANT: Agreeing to a direction is NOT blanket approval to merge as submitted. "+
				"Independently verify code correctness, safety, tests, benchmarks, and any other remaining blockers along this path, and request changes if technical fixes are still needed.\n\n%s",
			actorLabel, entry,
		)
		trig := ownerDecisionTrigger{
			Actor:      actorLabel,
			Path:       chosenLabel,
			Text:       entry,
			Contention: contention,
			Question:   guidance,
		}
		if runID, rerr := s.startOwnerDecisionWorkflow(r.Context(), ws, evID, num, trig, me(r)); rerr != nil {
			log.Printf("owner decision re-review (%s #%d): %v", ws.Name, num, rerr)
		} else if runID > 0 {
			reReviewRunID = runID
			notice += fmt.Sprintf(" Re-review started (run #%d).", runID)
		}
	}
	if wantJSON {
		resp := map[string]any{"ok": true, "message": notice}
		if reReviewRunID > 0 {
			resp["run_id"] = reReviewRunID
		}
		writeDecisionJSON(w, http.StatusOK, resp)
		return
	}
	http.Redirect(w, r, appendQueryParam(back, "notice", notice), http.StatusSeeOther)
}

var rePathLetterMention = regexp.MustCompile(`(?i)\bpath\s+([a-c])\b`)

// resolveChosenOwnerPath returns the selected executive brief path either from the explicit 1-based
// radio selection or by resolving an inline "Path A" / "Path B" / "Path C" mention in the owner's
// typed decision so shorthand answers like "Path C" are never saved without meaning.
func resolveChosenOwnerPath(cb *cachedOwnerBrief, selectedIdx int, decision string) *ownerBriefPath {
	if cb == nil || len(cb.Paths) == 0 {
		return nil
	}
	if selectedIdx >= 1 && selectedIdx <= len(cb.Paths) {
		p := cb.Paths[selectedIdx-1]
		return &p
	}
	if m := rePathLetterMention.FindStringSubmatch(decision); len(m) == 2 {
		idx := int(strings.ToUpper(m[1])[0] - 'A')
		if idx >= 0 && idx < len(cb.Paths) {
			p := cb.Paths[idx]
			return &p
		}
	}
	return nil
}

// formatGroundedOwnerDecision formats both the Case File contribution and the concise Charter
// amendment bullet, automatically attaching the presented Point of Contention and chosen path
// context so shorthand choices (clicking Path A or typing "Path C") remain self-explanatory to
// future review agents and maintainers.
func formatGroundedOwnerDecision(who, when, shortSHA string, cb *cachedOwnerBrief, chosen *ownerBriefPath, decision string) (caseEntry, charterBullet string) {
	var b strings.Builder
	fmt.Fprintf(&b, "**Owner Decision by %s**", who)
	if when != "" {
		fmt.Fprintf(&b, " on %s", when)
	}
	if shortSHA != "" {
		fmt.Fprintf(&b, " (commit `%s`)", shortSHA)
	}
	b.WriteString("\n\n")
	if chosen != nil {
		fmt.Fprintf(&b, "**Selected:** %s\n", chosen.Label)
	}
	if decision != "" {
		if chosen != nil {
			fmt.Fprintf(&b, "**Notes:** %s\n", decision)
		} else {
			b.WriteString(decision + "\n")
		}
	}
	if cb != nil && cb.hasStructured() {
		b.WriteString("\n---\n**Decision Context Presented:**\n")
		if strings.TrimSpace(cb.Contention) != "" {
			fmt.Fprintf(&b, "- **Point of Contention:** %s\n", strings.TrimSpace(cb.Contention))
		}
		if chosen != nil {
			if len(chosen.Pros) > 0 {
				fmt.Fprintf(&b, "- **Chosen path pros:** %s\n", strings.Join(chosen.Pros, "; "))
			}
			if len(chosen.Cons) > 0 {
				fmt.Fprintf(&b, "- **Chosen path cons:** %s\n", strings.Join(chosen.Cons, "; "))
			}
		} else if len(cb.Paths) > 0 {
			var labels []string
			for _, p := range cb.Paths {
				if strings.TrimSpace(p.Label) != "" {
					labels = append(labels, strings.TrimSpace(p.Label))
				}
			}
			if len(labels) > 0 {
				fmt.Fprintf(&b, "- **Options presented:** %s\n", strings.Join(labels, " | "))
			}
		}
	}

	b.WriteString("\n> **Review scope:** This owner decision settles only the policy/design direction above. Agreeing to a direction is **not** approval to merge as submitted — independently evaluate code correctness, safety, tests, benchmarks, and any other remaining blockers, and require fixes where needed.\n")

	// Build a self-contained single-sentence Charter bullet.
	var parts []string
	if chosen != nil {
		parts = append(parts, chosen.Label)
		if decision != "" && !strings.EqualFold(strings.TrimSpace(decision), strings.TrimSpace(chosen.Label)) {
			// Avoid duplicating bare "Path C" when chosen.Label already begins with "Path C".
			isBareRef := rePathLetterMention.MatchString(decision) && len(strings.Fields(decision)) <= 2
			if !isBareRef {
				parts = append(parts, decision)
			}
		}
	} else if decision != "" {
		parts = append(parts, decision)
	}
	charterBullet = strings.Join(parts, " — ")
	if cb != nil && strings.TrimSpace(cb.Contention) != "" {
		charterBullet += fmt.Sprintf(" (Re: %s)", strings.TrimSpace(cb.Contention))
	}
	return strings.TrimSpace(b.String()), strings.TrimSpace(charterBullet)
}

const ownerBriefVersion = 2

// ownerBriefPath is one decision option (e.g. Path A / Path B) with plain-English Pros & Cons.
type ownerBriefPath struct {
	Label string   `json:"label"`
	Pros  []string `json:"pros,omitempty"`
	Cons  []string `json:"cons,omitempty"`
}

// cachedOwnerBrief stores the per-commit LLM-distilled executive owner decision brief in
// case_values['merge_ready:owner_brief'] so /merge-ready?show=decisions loads in <100ms while
// presenting a crisp Point of Contention, non-technical Essence, and Path Pros/Cons (and
// filtering out non-blocking "[PASS]" nice-to-have notes).
type cachedOwnerBrief struct {
	Version    int              `json:"v,omitempty"`
	SHA        string           `json:"sha"`
	Needed     bool             `json:"needed"`
	Contention string           `json:"contention,omitempty"`
	Essence    string           `json:"essence,omitempty"`
	Paths      []ownerBriefPath `json:"paths,omitempty"`
	Markdown   string           `json:"markdown,omitempty"`
}

func (cb *cachedOwnerBrief) hasStructured() bool {
	return cb != nil && (strings.TrimSpace(cb.Contention) != "" || strings.TrimSpace(cb.Essence) != "")
}

func (cb *cachedOwnerBrief) allText() string {
	if cb == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(cb.Contention)
	b.WriteByte('\n')
	b.WriteString(cb.Essence)
	b.WriteByte('\n')
	for _, p := range cb.Paths {
		b.WriteString(p.Label)
		b.WriteByte('\n')
		for _, s := range p.Pros {
			b.WriteString(s)
			b.WriteByte('\n')
		}
		for _, s := range p.Cons {
			b.WriteString(s)
			b.WriteByte('\n')
		}
	}
	b.WriteString(cb.Markdown)
	return b.String()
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
	if cb.Version < ownerBriefVersion {
		return nil, false
	}
	if headSHA != "" && cb.SHA != "" && !shaMatches(headSHA, cb.SHA) {
		return nil, false
	}
	return &cb, true
}

// renderInlineBriefHTML linkifies inline `[#N]` issue/PR references, renders safe Markdown, and
// strips a single outer `<p>...</p>` wrapper so the result fits cleanly inside headings or list items.
func (s *Server) renderInlineBriefHTML(text, wsName string, selfPR int) template.HTML {
	linked := linkifyBriefIssueRefs(strings.TrimSpace(text), wsName, selfPR)
	if linked == "" {
		return ""
	}
	rendered := strings.TrimSpace(string(s.renderMarkdownSafe(linked)))
	if strings.HasPrefix(rendered, "<p>") && strings.HasSuffix(rendered, "</p>") && strings.Count(rendered, "<p>") == 1 {
		rendered = strings.TrimSuffix(strings.TrimPrefix(rendered, "<p>"), "</p>")
	}
	return template.HTML(rendered)
}

// renderEssenceBriefHTML formats the plain-English Essence block into breathable paragraphs
// (splitting dense 4+ sentence single paragraphs in half on a sentence boundary so cards never
// present a wall of text) and linkifies `[#N]` references.
func (s *Server) renderEssenceBriefHTML(text, wsName string, selfPR int) template.HTML {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if !strings.Contains(text, "\n\n") {
		if sents := splitDecisionSentences(text); len(sents) >= 4 {
			mid := len(sents) / 2
			text = strings.Join(sents[:mid], " ") + "\n\n" + strings.Join(sents[mid:], " ")
		}
	}
	return s.renderMarkdownSafe(linkifyBriefIssueRefs(text, wsName, selfPR))
}

// extractJSONObject strips optional Markdown code fences and returns the outermost `{...}` JSON
// object substring if present.
func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return ""
}

// distillOwnerBriefAsync runs a single non-blocking LLM call using the workspace's pooled default
// agent model (e.g. deepseek-4.1-flash-1017) to decide whether the PR truly has a blocking owner
// policy/scope/charter decision and, if so, produce a zero-prior-context executive brief (Point of
// Contention, plain-English Essence, and Path A/B Pros & Cons) cached per commit SHA.
func (s *Server) distillOwnerBriefAsync(ws *store.Workspace, it store.MergeReadyItem) {
	if ws == nil || it.CaseUUID == "" || strings.TrimSpace(it.ReviewReport) == "" {
		return
	}
	key := fmt.Sprintf("v%d:%d:%d:%s", ownerBriefVersion, ws.ID, it.Number, it.HeadSHA)
	if _, loaded := s.ownerBriefRunning.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	go func() {
		defer s.ownerBriefRunning.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		_, g, err := s.loadWorkflow(ws, workflow.PR)
		if err != nil {
			log.Printf("owner brief (%s #%d): loadWorkflow: %v", ws.Name, it.Number, err)
			return
		}
		ref := g.Defaults.Agent
		if !ref.Set() {
			ref = g.Defaults.Decision
		}
		if !ref.Set() {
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

		// Gather referenced prior PR/issue numbers (plus this PR itself) from local SQLite so the
		// model actually knows what e.g. #262 or #430 established instead of assuming the owner remembers.
		refNums := []int{it.Number}
		seenNum := map[int]bool{it.Number: true}
		for _, m := range reDecisionIssueRef.FindAllStringSubmatch(report+"\n"+vp, -1) {
			n, perr := strconv.Atoi(m[1])
			if perr != nil || n <= 0 || seenNum[n] {
				continue
			}
			seenNum[n] = true
			refNums = append(refNums, n)
			if len(refNums) >= 10 {
				break
			}
		}
		summaries, _ := s.st.ItemSummaries(ws.ID, refNums)
		prBodySection := ""
		if selfItem, ok := summaries[it.Number]; ok && strings.TrimSpace(selfItem.Body) != "" {
			prBodySection = "\nPR Description (excerpt):\n" + strings.TrimSpace(selfItem.Body) + "\n"
		}
		var priorB strings.Builder
		for _, n := range refNums {
			if n == it.Number {
				continue
			}
			if refIt, ok := summaries[n]; ok {
				status := refIt.State
				if refIt.Merged {
					status = "merged"
				}
				fmt.Fprintf(&priorB, "- #%d (%s, %s): %s\n", refIt.Number, refIt.Kind, status, strings.TrimSpace(refIt.Title))
				if body := strings.TrimSpace(refIt.Body); body != "" {
					body = strings.Join(strings.Fields(body), " ")
					if len(body) > 450 {
						body = body[:450] + "…"
					}
					fmt.Fprintf(&priorB, "  Summary: %s\n", body)
				}
			}
		}
		priorSection := ""
		if priorB.Len() > 0 {
			priorSection = "\nReferenced Prior PRs / Issues (from repository history):\n" + priorB.String()
		}

		prompt := fmt.Sprintf(`Repository: %s
PR #%d: %s
Author: %s
%s%s
Value Proposition:
%s

Latest Code Review Report:
%s

Task:
Determine whether this PR has a GENUINE, UNRESOLVED, BLOCKING owner/maintainer policy, scope, architecture, compatibility, or Charter decision that the repository owner must adjudicate before merge.
- Do NOT count ordinary code bugs, missing tests/benchmarks, or "[PASS]" nice-to-have notes.
- Return ONLY a single valid JSON object (no markdown fences, no commentary outside JSON).

If NO genuine blocking owner decision is needed, return:
{"needed": false}

Otherwise, write an executive-level decision brief for a busy project owner who remembers NOTHING about prior PR/issue numbers (like #262) and does NOT want to parse internal code symbols, struct/field names, proto tag numbers, or file:line paths.

Rules for writing the brief:
1. "contention": 1 crisp, plain-English sentence naming the actual decision or policy tradeoff in contention (NO code symbols, NO file paths, NO unexplained PR numbers).
2. "essence": 1 short, non-technical paragraph (2–4 sentences) explaining:
   - What exists today (and if a prior PR/issue like [#262] established it, briefly explain in plain words what that prior change actually did and why).
   - What this PR wants to change and its intended benefit.
   - Why this requires an owner call instead of the code reviewer deciding alone.
3. "paths": 2 clear contrasting options ("Path A — ..." and "Path B — ..."), or at most 3 if there is an obvious hybrid/split option. Each path MUST have:
   - "label": short plain-English title (e.g. "Path A — Approve the new default")
   - "pros": 1–3 short, concrete plain-English bullets
   - "cons": 1–3 short, concrete plain-English bullets
4. When referencing a prior PR or issue in "essence", "pros", or "cons", cite it as [#262] (the UI turns [#262] into a link) ONLY alongside a plain-English explanation of what it did. Never put plain English words inside square brackets.
5. Keep file:line paths and internal symbol names OUT of the brief (they are already linked separately in the "Review nuance" bar below).

Return JSON matching this exact schema:
{
  "needed": true,
  "contention": "...",
  "essence": "...",
  "paths": [
    {"label": "Path A — ...", "pros": ["..."], "cons": ["..."]},
    {"label": "Path B — ...", "pros": ["..."], "cons": ["..."]}
  ]
}`,
			ws.Name, it.Number, it.Title, it.Author, prBodySection, priorSection, vp, report)

		msgs := []agent.Message{
			{Role: "system", Content: "You write ultra-clear, jargon-free executive decision memos for repository owners in strict JSON. Assume the owner has zero prior memory of referenced PR numbers and wants to grasp the real point of contention in 20 seconds."},
			{Role: "user", Content: prompt},
		}
		exclude := map[int64]bool{}
		var msg agent.Message
		var gotReply bool
		for attempt := 0; attempt < 3; attempt++ {
			p, apiKey, release, total, aerr := s.acquireStepModel(ctx, ws, ref, false, exclude, true)
			if aerr != nil {
				log.Printf("owner brief (%s #%d): acquire model %s: %v", ws.Name, it.Number, ref.Model, aerr)
				return
			}
			if p.Kind != store.KindOpenAI {
				release(nil)
				return
			}
			wireModel, recordedModel := s.resolveProviderModel(p.ID, ref.Model)
			m, _, cerr := (&agent.OpenAI{Endpoint: p.Endpoint, Key: apiKey, Model: wireModel}).Complete(ctx, msgs, nil)
			release(cerr)
			if cerr == nil {
				msg = m
				gotReply = true
				break
			}
			log.Printf("owner brief (%s #%d): model.Complete (%s) provider=%d:%s: %v", ws.Name, it.Number, formatModelLog(recordedModel, wireModel), p.ID, p.Name, cerr)
			if !ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(cerr) || attempt+1 >= total {
				return
			}
			exclude[p.ID] = true
		}
		if !gotReply {
			return
		}
		out := strings.TrimSpace(msg.Content)
		if out == "" {
			return
		}

		cb := cachedOwnerBrief{Version: ownerBriefVersion, SHA: it.HeadSHA}
		if rawJSON := extractJSONObject(out); rawJSON != "" {
			var parsed struct {
				Needed     bool             `json:"needed"`
				Contention string           `json:"contention"`
				Essence    string           `json:"essence"`
				Paths      []ownerBriefPath `json:"paths"`
			}
			if jerr := json.Unmarshal([]byte(rawJSON), &parsed); jerr == nil {
				cb.Needed = parsed.Needed
				cb.Contention = strings.TrimSpace(parsed.Contention)
				cb.Essence = strings.TrimSpace(parsed.Essence)
				for _, path := range parsed.Paths {
					path.Label = strings.TrimSpace(path.Label)
					if path.Label == "" && len(path.Pros) == 0 && len(path.Cons) == 0 {
						continue
					}
					var pros, cons []string
					for _, s := range path.Pros {
						if t := strings.TrimSpace(s); t != "" {
							pros = append(pros, t)
						}
					}
					for _, s := range path.Cons {
						if t := strings.TrimSpace(s); t != "" {
							cons = append(cons, t)
						}
					}
					path.Pros, path.Cons = pros, cons
					cb.Paths = append(cb.Paths, path)
					if len(cb.Paths) >= 3 {
						break
					}
				}
				if cb.Needed && !cb.hasStructured() {
					cb.Needed = false
				}
			} else {
				log.Printf("owner brief (%s #%d): json parse fallback: %v", ws.Name, it.Number, jerr)
				cb.Needed = true
				cb.Markdown = out
			}
		} else {
			upper := strings.ToUpper(strings.Trim(out, ".`*_ \n\t"))
			if upper == "NONE" || strings.HasPrefix(upper, "NONE\n") || strings.HasPrefix(upper, "NONE —") || strings.HasPrefix(upper, "NONE:") {
				cb.Needed = false
			} else {
				cb.Needed = true
				cb.Markdown = out
			}
		}
		if b, merr := json.Marshal(cb); merr == nil {
			if serr := s.st.SetCaseValue(it.CaseUUID, "merge_ready:owner_brief", string(b), "owner_brief"); serr != nil {
				log.Printf("owner brief (%s #%d): save cache: %v", ws.Name, it.Number, serr)
			}
		}
	}()
}
