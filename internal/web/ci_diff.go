package web

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

const (
	GitHubChangeNone               = "none"
	GitHubChangeBenignTestAddition = "benign_test_addition"
	GitHubChangeWorkflowEdit       = "workflow_edit"
)

var strictTestPathRE = regexp.MustCompile(`^tests/[A-Za-z0-9_./-]+\.(py|rs)$`)

func isSensitiveWorkflowFile(p string) bool {
	if !strings.HasPrefix(p, ".github/workflows/") {
		return true
	}
	low := strings.ToLower(p)
	if !strings.HasSuffix(low, ".yml") && !strings.HasSuffix(low, ".yaml") {
		return true
	}
	base := path.Base(low)
	for _, kw := range []string{"release", "publish", "deploy", "secret", "security", "codeql", "sign", "docker", "tag", "prod"} {
		if strings.Contains(base, kw) {
			return true
		}
	}
	return false
}

// parseStrictTestListLine returns the normalized test path when rawLine is strictly a test-file
// entry inside a pytest/cargo test list (no flags, no shell/YAML metacharacters, no path traversal).
func parseStrictTestListLine(rawLine string) (string, bool) {
	s := strings.TrimSpace(rawLine)
	if s == "" {
		return "", false
	}
	// Strip optional YAML sequence item prefix ("- tests/...") or trailing backslash continuation.
	if strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "-\t") {
		s = strings.TrimSpace(s[1:])
	}
	if strings.HasSuffix(s, `\`) {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	if strings.Contains(s, "..") || !strictTestPathRE.MatchString(s) {
		return "", false
	}
	return s, true
}

// ClassifyGitHubChangeKind returns a fail-closed classification of a PR's `.github/*` edits:
//   - "none": PR does not touch `.github/*`
//   - "benign_test_addition": STRICT allowlist — every changed line across all `.github/*` files
//     is a pure addition of a `tests/.../*.py|.rs` path inside an existing non-release workflow's
//     test list (zero removals, zero new/deleted/renamed files, zero YAML/command/flag edits, and
//     complete non-truncated diff present).
//   - "workflow_edit": all other `.github/*` changes (fail-closed default for anything ambiguous,
//     truncated, missing diff, test removals, or workflow logic edits).
func ClassifyGitHubChangeKind(ghDiff string, files []github.ChangedFile) string {
	var ghFiles []github.ChangedFile
	seenFile := map[string]bool{}
	for _, f := range files {
		if strings.HasPrefix(f.Path, ".github/") && !seenFile[f.Path] {
			seenFile[f.Path] = true
			ghFiles = append(ghFiles, f)
		}
	}
	trimmedDiff := strings.TrimSpace(ghDiff)
	if len(ghFiles) == 0 && !strings.Contains(trimmedDiff, ".github/") {
		return GitHubChangeNone
	}
	// Fail closed if diff is missing or truncated.
	if trimmedDiff == "" || strings.Contains(trimmedDiff, "... [truncated") || strings.Contains(trimmedDiff, "[the diff is longer than") {
		return GitHubChangeWorkflowEdit
	}
	// Reject any added/removed/renamed or sensitive/non-workflow `.github/*` files.
	for _, f := range ghFiles {
		st := strings.ToLower(strings.TrimSpace(f.Status))
		if st == "added" || st == "removed" || st == "renamed" {
			return GitHubChangeWorkflowEdit
		}
		if isSensitiveWorkflowFile(f.Path) {
			return GitHubChangeWorkflowEdit
		}
	}

	diffFiles := map[string]bool{}
	var rawAdded, rawRemoved []string
	inHunk := false
	hunkCount := 0
	hunkHasTestContext := false
	finishHunk := func() bool {
		if !inHunk {
			return true
		}
		return hunkHasTestContext
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(trimmedDiff, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(rawLine, "diff --git "):
			if !finishHunk() {
				return GitHubChangeWorkflowEdit
			}
			inHunk = false
			_, after, ok := strings.Cut(rawLine, " b/")
			p := strings.TrimSpace(after)
			if !ok || p == "" || isSensitiveWorkflowFile(p) {
				return GitHubChangeWorkflowEdit
			}
			diffFiles[p] = true
		case strings.HasPrefix(rawLine, "new file mode"),
			strings.HasPrefix(rawLine, "deleted file mode"),
			strings.HasPrefix(rawLine, "rename from "),
			strings.HasPrefix(rawLine, "rename to "),
			strings.HasPrefix(rawLine, "Binary files "),
			strings.HasPrefix(rawLine, "GIT binary patch"):
			return GitHubChangeWorkflowEdit
		case strings.HasPrefix(rawLine, "@@ "):
			if !finishHunk() {
				return GitHubChangeWorkflowEdit
			}
			inHunk = true
			hunkCount++
			hunkHasTestContext = false
			if strings.Contains(rawLine, "tests/") || strings.Contains(strings.ToLower(rawLine), "pytest") {
				hunkHasTestContext = true
			}
		case !inHunk:
			// Ignore git metadata lines (index, ---, +++).
			continue
		case strings.HasPrefix(rawLine, " "):
			ctxLine := strings.TrimSpace(rawLine[1:])
			if _, ok := parseStrictTestListLine(ctxLine); ok || strings.Contains(strings.ToLower(ctxLine), "pytest") {
				hunkHasTestContext = true
			}
		case strings.HasPrefix(rawLine, "+"):
			p, ok := parseStrictTestListLine(rawLine[1:])
			if !ok {
				return GitHubChangeWorkflowEdit
			}
			rawAdded = append(rawAdded, p)
		case strings.HasPrefix(rawLine, "-"):
			p, ok := parseStrictTestListLine(rawLine[1:])
			if !ok {
				return GitHubChangeWorkflowEdit
			}
			rawRemoved = append(rawRemoved, p)
		case rawLine == `\ No newline at end of file`:
			continue
		default:
			return GitHubChangeWorkflowEdit
		}
	}
	if !finishHunk() || hunkCount == 0 || len(diffFiles) == 0 {
		return GitHubChangeWorkflowEdit
	}
	// Every touched `.github/*` file must be accounted for in the inspected diff.
	for _, f := range ghFiles {
		if !diffFiles[f.Path] {
			return GitHubChangeWorkflowEdit
		}
	}

	// Cancel exact-path `-`/`+` pairs (e.g. adding a trailing `\` to the last existing test line).
	// Any remaining removal fails closed so PRs can never silently drop existing CI tests.
	remCounts := map[string]int{}
	for _, p := range rawRemoved {
		remCounts[p]++
	}
	addCounts := map[string]int{}
	for _, p := range rawAdded {
		addCounts[p]++
	}
	netAdded := 0
	for p, c := range addCounts {
		if c > remCounts[p] {
			netAdded += c - remCounts[p]
		}
	}
	for p, c := range remCounts {
		if c > addCounts[p] {
			return GitHubChangeWorkflowEdit
		}
	}
	if netAdded == 0 {
		return GitHubChangeWorkflowEdit
	}
	return GitHubChangeBenignTestAddition
}

const approvalDetailsMarker = "\n---details---\n"

// splitApprovalRequest splits a Human Approval request on an optional `---details---` separator so
// cards can show a clean 2-second summary on top and tuck verbose diffs/logs into a collapsible drawer.
func splitApprovalRequest(raw string) (summary, details string) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if before, after, ok := strings.Cut(raw, approvalDetailsMarker); ok {
		return strings.TrimSpace(before), strings.TrimSpace(after)
	}
	return strings.TrimSpace(raw), ""
}

// ExtractGitHubDiff returns the unified diff restricted strictly to `.github/*` files, capped at
// maxBytes. It prefers per-file patches when present on files, otherwise slices fullDiff by
// `diff --git` sections.
func ExtractGitHubDiff(fullDiff string, files []github.ChangedFile, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = 6000
	}
	var sections []string
	seenPath := map[string]bool{}
	for _, f := range files {
		if !strings.HasPrefix(f.Path, ".github/") || seenPath[f.Path] || strings.TrimSpace(f.Patch) == "" {
			continue
		}
		seenPath[f.Path] = true
		sections = append(sections, fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s",
			f.Path, f.Path, f.Path, f.Path, strings.TrimRight(f.Patch, "\n")))
	}
	if len(sections) == 0 && strings.TrimSpace(fullDiff) != "" {
		parts := strings.Split(fullDiff, "\ndiff --git ")
		for i, p := range parts {
			sec := p
			if i > 0 {
				sec = "diff --git " + p
			}
			firstLine := sec
			if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
				firstLine = firstLine[:nl]
			}
			if strings.Contains(firstLine, " a/.github/") || strings.Contains(firstLine, " b/.github/") {
				sections = append(sections, strings.TrimRight(sec, "\n"))
			}
		}
	}
	if len(sections) == 0 {
		var stats []string
		seen := map[string]bool{}
		for _, f := range files {
			if strings.HasPrefix(f.Path, ".github/") && !seen[f.Path] {
				seen[f.Path] = true
				stats = append(stats, fmt.Sprintf("%s (%s, +%d -%d)", f.Path, f.Status, f.Additions, f.Deletions))
			}
		}
		return strings.Join(stats, "\n")
	}
	out := strings.Join(sections, "\n\n")
	if len(out) > maxBytes {
		out = strings.ToValidUTF8(out[:maxBytes], "") + "\n... [truncated — open PR on GitHub for full .github/* diff]"
	}
	return out
}

// summarizeGitHubDiffCore computes the deterministic plain-English CI summary and reports whether
// the diff was strictly a benign test-file list edit (no workflow logic changes).
func summarizeGitHubDiffCore(ghDiff string, files []github.ChangedFile, prTitle string) (summary string, benignTestList bool) {
	var ghFiles []github.ChangedFile
	seenFile := map[string]bool{}
	totalAdd, totalDel := 0, 0
	for _, f := range files {
		if strings.HasPrefix(f.Path, ".github/") && !seenFile[f.Path] {
			seenFile[f.Path] = true
			ghFiles = append(ghFiles, f)
			totalAdd += f.Additions
			totalDel += f.Deletions
		}
	}
	// Parse added/removed content lines directly from ghDiff.
	var added, removed []string
	var diffFileNames []string
	seenDiffFile := map[string]bool{}
	for _, rawLine := range strings.Split(ghDiff, "\n") {
		if strings.HasPrefix(rawLine, "diff --git ") {
			if _, after, ok := strings.Cut(rawLine, " b/"); ok {
				p := strings.TrimSpace(after)
				if p != "" && !seenDiffFile[p] {
					seenDiffFile[p] = true
					diffFileNames = append(diffFileNames, p)
				}
			}
			continue
		}
		if strings.HasPrefix(rawLine, "+++") || strings.HasPrefix(rawLine, "---") || strings.HasPrefix(rawLine, "@@") {
			continue
		}
		if strings.HasPrefix(rawLine, "+") {
			t := strings.TrimSpace(rawLine[1:])
			if t != "" {
				added = append(added, t)
			}
		} else if strings.HasPrefix(rawLine, "-") {
			t := strings.TrimSpace(rawLine[1:])
			if t != "" {
				removed = append(removed, t)
			}
		}
	}
	if len(ghFiles) == 0 && len(diffFileNames) > 0 {
		for _, p := range diffFileNames {
			ghFiles = append(ghFiles, github.ChangedFile{Path: p})
		}
		totalAdd, totalDel = len(added), len(removed)
	}
	if len(ghFiles) == 0 {
		return "Modifies `.github/*` workflow files — expand the diff drawer below to inspect.", false
	}

	var fileNames []string
	for _, f := range ghFiles {
		fileNames = append(fileNames, f.Path)
	}
	fileList := "`" + strings.Join(fileNames, "`, `") + "`"

	// Detect if ALL added/removed lines are strictly test file entries (e.g. adding a pytest path to python-cpu.yml).
	isTestPathLine := func(s string) bool {
		clean := strings.TrimRight(strings.TrimLeft(s, "- "), ` \`)
		clean = strings.Trim(clean, `"'`)
		if clean == "" {
			return false
		}
		if strings.HasPrefix(clean, "tests/") && (strings.HasSuffix(clean, ".py") || strings.HasSuffix(clean, ".rs") || strings.HasSuffix(clean, ".sh")) {
			return !strings.ContainsAny(clean, ";|&$`<>()")
		}
		return false
	}
	onlyTestListEdits := len(added)+len(removed) > 0
	var rawAddedTests, rawRemovedTests []string
	for _, l := range added {
		if !isTestPathLine(l) {
			onlyTestListEdits = false
			break
		}
		clean := strings.Trim(strings.TrimRight(strings.TrimLeft(l, "- "), ` \`), `"'`)
		rawAddedTests = append(rawAddedTests, path.Base(clean))
	}
	if onlyTestListEdits {
		for _, l := range removed {
			if !isTestPathLine(l) {
				onlyTestListEdits = false
				break
			}
			clean := strings.Trim(strings.TrimRight(strings.TrimLeft(l, "- "), ` \`), `"'`)
			rawRemovedTests = append(rawRemovedTests, path.Base(clean))
		}
	}

	if onlyTestListEdits {
		// Filter out lines that appeared in both - and + only because a trailing backslash was added/removed.
		remSet := map[string]int{}
		for _, t := range rawRemovedTests {
			remSet[t]++
		}
		var addedTests, removedTests []string
		for _, t := range rawAddedTests {
			if remSet[t] > 0 {
				remSet[t]--
				continue
			}
			addedTests = append(addedTests, t)
		}
		addSet := map[string]int{}
		for _, t := range rawAddedTests {
			addSet[t]++
		}
		for _, t := range rawRemovedTests {
			if addSet[t] > 0 {
				addSet[t]--
				continue
			}
			removedTests = append(removedTests, t)
		}
		var what string
		switch {
		case len(addedTests) > 0 && len(removedTests) == 0:
			what = fmt.Sprintf("Adds `%s` to %s (`+%d -%d`).", strings.Join(addedTests, "`, `"), fileList, totalAdd, totalDel)
		case len(removedTests) > 0 && len(addedTests) == 0:
			what = fmt.Sprintf("Removes `%s` from %s (`+%d -%d`).", strings.Join(removedTests, "`, `"), fileList, totalAdd, totalDel)
		case len(addedTests) == 0 && len(removedTests) == 0:
			what = fmt.Sprintf("Reformats test list line continuation in %s (`+%d -%d`).", fileList, totalAdd, totalDel)
		default:
			what = fmt.Sprintf("Updates test list in %s (`+%d -%d`: adds `%s`, removes `%s`).", fileList, totalAdd, totalDel, strings.Join(addedTests, "`, `"), strings.Join(removedTests, "`, `"))
		}
		return fmt.Sprintf("- **What it does to CI:** %s\n- **Why it's necessary:** Registers this PR's unit test suite so CPU CI runs it automatically.\n- **CI safety check:** Benign test-list entry only — no workflow triggers, permissions, secrets, runners, or shell commands changed.", what), true
	}

	// Non-trivial workflow edit: classify exact risk signals from the diff.
	var signals []string
	addSignal := func(lbl string) {
		for _, s := range signals {
			if s == lbl {
				return
			}
		}
		signals = append(signals, lbl)
	}
	for _, l := range append(append([]string(nil), added...), removed...) {
		low := strings.ToLower(l)
		switch {
		case strings.Contains(low, "secrets.") || strings.Contains(low, "token") || strings.Contains(low, "gpg"):
			addSignal("secrets/signing/tokens")
		case strings.Contains(low, "permissions:") || strings.Contains(low, "write-all") || strings.Contains(low, ": write"):
			addSignal("workflow permissions")
		case strings.Contains(low, "runs-on:"):
			addSignal("runner selection")
		case strings.Contains(low, "pull_request_target") || strings.Contains(low, "workflow_run"):
			addSignal("privileged trigger")
		case strings.Contains(low, "uses:"):
			addSignal("GitHub Action dependency")
		case strings.Contains(low, "curl ") || strings.Contains(low, "wget ") || strings.Contains(low, "pip install") || strings.Contains(low, "apt-get"):
			addSignal("network/package install step")
		case strings.Contains(low, "pytest") || strings.Contains(low, "cargo test") || strings.Contains(low, "kani") || strings.Contains(low, "run:"):
			addSignal("test/run commands")
		}
	}
	safety := "Modifies workflow logic — inspect the `.github/*` diff drawer below before approving."
	if len(signals) > 0 {
		safety = "Touches **" + strings.Join(signals, ", ") + "** — inspect the `.github/*` diff drawer below before approving."
	}
	why := "Supports the PR's changes"
	if t := strings.TrimSpace(prTitle); t != "" {
		if len(t) > 95 {
			t = t[:92] + "…"
		}
		why = fmt.Sprintf("Needed for `%s`", t)
	}
	return fmt.Sprintf("- **What it does to CI:** Modifies %s (`+%d -%d`).\n- **Why it's necessary:** %s.\n- **CI safety check:** %s", fileList, totalAdd, totalDel, why, safety), false
}

// SummarizeGitHubDiff produces the fast deterministic plain-English summary of `.github/*` edits.
func SummarizeGitHubDiff(ghDiff string, files []github.ChangedFile, prTitle string) string {
	sum, _ := summarizeGitHubDiffCore(ghDiff, files, prTitle)
	return sum
}

// IsBenignGitHubTestListDiff reports whether the `.github/*` diff strictly adds/removes test paths.
func IsBenignGitHubTestListDiff(ghDiff string, files []github.ChangedFile, prTitle string) bool {
	_, benign := summarizeGitHubDiffCore(ghDiff, files, prTitle)
	return benign
}

// SummarizeGitHubDiffLLM produces a crisp 3-bullet plain-English summary of a non-trivial `.github/*`
// workflow diff using a single fast OpenAI-compatible completion (returning immediately with zero
// LLM call for benign test-list edits, and falling back cleanly to SummarizeGitHubDiff on error).
func SummarizeGitHubDiffLLM(ctx context.Context, endpoint, apiKey, model, ghDiff string, files []github.ChangedFile, prTitle, prBody string) string {
	fallback, benign := summarizeGitHubDiffCore(ghDiff, files, prTitle)
	if benign || strings.TrimSpace(ghDiff) == "" || strings.TrimSpace(endpoint) == "" || strings.TrimSpace(model) == "" {
		return fallback
	}
	if len(prBody) > 1200 {
		prBody = prBody[:1200]
	}
	if len(ghDiff) > 5000 {
		ghDiff = ghDiff[:5000] + "\n... [truncated]"
	}
	prompt := fmt.Sprintf(`PR title: %s
PR description excerpt: %s

Exact .github/* diff:
%s

Output ONLY these 3 ultra-short plain-English bullets (MAX 20 words per bullet, NO code blocks, NO raw YAML dumps, NO doc line numbers):
- **What it does to CI:** <what this diff actually changes in the workflow>
- **Why it's necessary:** <why this PR needs that CI change>
- **CI safety check:** <any impact on triggers, permissions, secrets, runners, or external downloads — or "No trigger/permission/secret/runner changes.">`, prTitle, prBody, ghDiff)

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	msgs := []agent.Message{
		{Role: "system", Content: "You write 3-bullet plain-English CI security summaries for busy repo maintainers so they understand a GitHub Actions diff in 2 seconds."},
		{Role: "user", Content: prompt},
	}
	msg, _, err := (&agent.OpenAI{Endpoint: endpoint, Key: apiKey, Model: model}).Complete(cctx, msgs, nil)
	if err != nil {
		return fallback
	}
	out := strings.TrimSpace(msg.Content)
	if strings.Contains(out, "**What it does to CI:**") && strings.Contains(out, "**Why it's necessary:**") {
		return out
	}
	return fallback
}

// enrichGitHubSummaryForApproval upgrades values["pr:github_summary"] with a fast 1-shot LLM
// summary when the PR modifies non-trivial `.github/*` workflow logic (0ms no-op for benign
// test-list edits or approvals that do not reference {pr:github_summary}).
func (s *Server) enrichGitHubSummaryForApproval(ctx context.Context, rs *runState, tmpls []string, values map[string]string) {
	if rs == nil || rs.it == nil || !workflow.IsPRKind(rs.run.Kind) {
		return
	}
	usesSummary := false
	for _, t := range tmpls {
		if strings.Contains(t, "{pr:github_summary}") {
			usesSummary = true
			break
		}
	}
	if !usesSummary {
		return
	}
	ghDiff := values["pr:github_diff"]
	if ghDiff == "" || IsBenignGitHubTestListDiff(ghDiff, rs.it.files, rs.it.title) {
		return
	}
	ref := rs.g.Defaults.Agent
	if !ref.Set() {
		ref = rs.g.Defaults.Decision
	}
	if !ref.Set() {
		return
	}
	p, apiKey, release, _, err := s.acquireStepModel(ctx, rs.ws, ref, false, nil, true)
	if err != nil {
		return
	}
	defer release(nil)
	if p.Kind != store.KindOpenAI {
		return
	}
	wireModel, _ := s.resolveProviderModel(p.ID, ref.Model)
	values["pr:github_summary"] = SummarizeGitHubDiffLLM(ctx, p.Endpoint, apiKey, wireModel, ghDiff, rs.it.files, rs.it.title, rs.it.body)
}

// isBenignGitHubTestAddition checks the local git mirror for a PR's `.github/` diff and reports
// whether it strictly passes ClassifyGitHubChangeKind == GitHubChangeBenignTestAddition.
// Always fails closed (returns false) if the mirror or diff is unavailable or truncated.
func (s *Server) isBenignGitHubTestAddition(ctx context.Context, it store.MergeReadyItem, ghPaths []string) bool {
	if s.repos == nil || !s.repos.Ready(it.WorkspaceID) || it.HeadSHA == "" || len(ghPaths) == 0 {
		return false
	}
	r := s.repos.Repo(it.WorkspaceID, "")
	baseRef := strings.TrimSpace(it.BaseRef)
	if baseRef == "" {
		baseRef = "main"
	}
	baseSHA, err := r.Branch(ctx, baseRef)
	if err != nil || baseSHA == "" {
		baseSHA, err = r.DefaultTip(ctx)
		if err != nil || baseSHA == "" {
			return false
		}
	}
	rawDiff, err := r.PathDiff(ctx, baseSHA, it.HeadSHA, ".github/")
	if err != nil || strings.TrimSpace(rawDiff) == "" {
		return false
	}
	var ghFiles []github.ChangedFile
	seen := map[string]bool{}
	for _, p := range ghPaths {
		if strings.HasPrefix(p, ".github/") && !seen[p] {
			seen[p] = true
			ghFiles = append(ghFiles, github.ChangedFile{Path: p})
		}
	}
	return ClassifyGitHubChangeKind(rawDiff, ghFiles) == GitHubChangeBenignTestAddition
}
