package web

import (
	"fmt"
	"path"
	"strings"

	"github.com/eidonix-ai/autobot/internal/github"
)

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
	for _, f := range files {
		if !strings.HasPrefix(f.Path, ".github/") || strings.TrimSpace(f.Patch) == "" {
			continue
		}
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
		for _, f := range files {
			if strings.HasPrefix(f.Path, ".github/") {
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

// SummarizeGitHubDiff produces a crisp, plain-English 2-second summary of what a PR's `.github/*`
// diff changes in CI, why it's needed, and whether any risky workflow primitives (permissions,
// secrets, runners, shell commands, triggers) were touched.
func SummarizeGitHubDiff(ghDiff string, files []github.ChangedFile, prTitle string) string {
	var ghFiles []github.ChangedFile
	totalAdd, totalDel := 0, 0
	for _, f := range files {
		if strings.HasPrefix(f.Path, ".github/") {
			ghFiles = append(ghFiles, f)
			totalAdd += f.Additions
			totalDel += f.Deletions
		}
	}
	// Parse added/removed content lines directly from ghDiff.
	var added, removed []string
	var diffFileNames []string
	seenFile := map[string]bool{}
	for _, rawLine := range strings.Split(ghDiff, "\n") {
		if strings.HasPrefix(rawLine, "diff --git ") {
			if _, after, ok := strings.Cut(rawLine, " b/"); ok {
				p := strings.TrimSpace(after)
				if p != "" && !seenFile[p] {
					seenFile[p] = true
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
		return "Modifies `.github/*` workflow files — expand the diff drawer below to inspect."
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
	var addedTests, removedTests []string
	for _, l := range added {
		if !isTestPathLine(l) {
			onlyTestListEdits = false
			break
		}
		clean := strings.Trim(strings.TrimRight(strings.TrimLeft(l, "- "), ` \`), `"'`)
		addedTests = append(addedTests, path.Base(clean))
	}
	if onlyTestListEdits {
		for _, l := range removed {
			if !isTestPathLine(l) {
				onlyTestListEdits = false
				break
			}
			clean := strings.Trim(strings.TrimRight(strings.TrimLeft(l, "- "), ` \`), `"'`)
			removedTests = append(removedTests, path.Base(clean))
		}
	}

	if onlyTestListEdits {
		var what string
		switch {
		case len(addedTests) > 0 && len(removedTests) == 0:
			what = fmt.Sprintf("Adds `%s` to %s (`+%d -%d`).", strings.Join(addedTests, "`, `"), fileList, totalAdd, totalDel)
		case len(removedTests) > 0 && len(addedTests) == 0:
			what = fmt.Sprintf("Removes `%s` from %s (`+%d -%d`).", strings.Join(removedTests, "`, `"), fileList, totalAdd, totalDel)
		default:
			what = fmt.Sprintf("Updates test list in %s (`+%d -%d`: adds `%s`, removes `%s`).", fileList, totalAdd, totalDel, strings.Join(addedTests, "`, `"), strings.Join(removedTests, "`, `"))
		}
		return fmt.Sprintf("- **What it does to CI:** %s\n- **Why it's necessary:** Registers this PR's unit test suite so CPU CI runs it automatically.\n- **CI safety check:** Benign test-list entry only — no workflow triggers, permissions, secrets, runners, or shell commands changed.", what)
	}

	// Non-trivial workflow edit: classify exact risk signals from the diff so Luke gets an instant 2-second read.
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
	return fmt.Sprintf("- **What it does to CI:** Modifies %s (`+%d -%d`).\n- **Why it's necessary:** %s.\n- **CI safety check:** %s", fileList, totalAdd, totalDel, why, safety)
}
