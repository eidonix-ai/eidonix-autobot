package workflow

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// FieldChange is a single setting or default field difference between two workflow graphs.
type FieldChange struct {
	Field    string `json:"field"`
	Before   string `json:"before,omitempty"`
	After    string `json:"after,omitempty"`
	LineDiff string `json:"line_diff,omitempty"`
}

// NodeSummary identifies a node added or removed in a GraphDiff.
type NodeSummary struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
}

// NodeDiff describes changes to one existing node between two workflow graphs.
type NodeDiff struct {
	ID      string        `json:"id"`
	Type    string        `json:"type"`
	Name    string        `json:"name"`
	OldName string        `json:"old_name,omitempty"`
	Changes []FieldChange `json:"changes"`
}

// GraphDiff is a semantic diff between two workflow graphs (base -> target).
type GraphDiff struct {
	DefaultsChanges []FieldChange `json:"defaults_changes,omitempty"`
	NodesAdded      []NodeSummary `json:"nodes_added,omitempty"`
	NodesRemoved    []NodeSummary `json:"nodes_removed,omitempty"`
	NodesModified   []NodeDiff    `json:"nodes_modified,omitempty"`
	LinksAdded      []Link        `json:"links_added,omitempty"`
	LinksRemoved    []Link        `json:"links_removed,omitempty"`
}

// Empty reports whether base and target have no semantic differences (ignoring X/Y coordinates).
func (d GraphDiff) Empty() bool {
	return len(d.DefaultsChanges) == 0 &&
		len(d.NodesAdded) == 0 &&
		len(d.NodesRemoved) == 0 &&
		len(d.NodesModified) == 0 &&
		len(d.LinksAdded) == 0 &&
		len(d.LinksRemoved) == 0
}

func formatModelRef(m ModelRef) string {
	if !m.Set() {
		return "(unset)"
	}
	if m.Pooled() {
		return m.Model + " (Any provider)"
	}
	return fmt.Sprintf("%d:%s", m.Provider, m.Model)
}

// DiffGraphs computes a semantic diff from base to target, ignoring visual canvas coordinates.
func DiffGraphs(base, target Graph, _ string) GraphDiff {
	var diff GraphDiff

	// 1. Model defaults.
	if base.Defaults.Agent != target.Defaults.Agent {
		diff.DefaultsChanges = append(diff.DefaultsChanges, FieldChange{
			Field: "defaults.agent", Before: formatModelRef(base.Defaults.Agent), After: formatModelRef(target.Defaults.Agent),
		})
	}
	if base.Defaults.Super != target.Defaults.Super {
		diff.DefaultsChanges = append(diff.DefaultsChanges, FieldChange{
			Field: "defaults.super", Before: formatModelRef(base.Defaults.Super), After: formatModelRef(target.Defaults.Super),
		})
	}
	if base.Defaults.Decision != target.Defaults.Decision {
		diff.DefaultsChanges = append(diff.DefaultsChanges, FieldChange{
			Field: "defaults.decision", Before: formatModelRef(base.Defaults.Decision), After: formatModelRef(target.Defaults.Decision),
		})
	}

	// 2. Nodes.
	baseByID := map[string]Node{}
	for _, n := range base.Nodes {
		baseByID[n.ID] = n
	}
	targetByID := map[string]Node{}
	for _, n := range target.Nodes {
		targetByID[n.ID] = n
	}
	for _, n := range target.Nodes {
		old, ok := baseByID[n.ID]
		if !ok {
			diff.NodesAdded = append(diff.NodesAdded, NodeSummary{ID: n.ID, Type: n.Type, Name: DisplayName(n)})
			continue
		}
		changes := diffNodeSettings(old.Settings, n.Settings)
		nameChanged := DisplayName(old) != DisplayName(n)
		typeChanged := old.Type != n.Type
		if typeChanged {
			changes = append([]FieldChange{{Field: "type", Before: old.Type, After: n.Type}}, changes...)
		}
		if nameChanged || len(changes) > 0 {
			nd := NodeDiff{ID: n.ID, Type: n.Type, Name: DisplayName(n), Changes: changes}
			if nameChanged {
				nd.OldName = DisplayName(old)
			}
			diff.NodesModified = append(diff.NodesModified, nd)
		}
	}
	for _, n := range base.Nodes {
		if _, ok := targetByID[n.ID]; !ok {
			diff.NodesRemoved = append(diff.NodesRemoved, NodeSummary{ID: n.ID, Type: n.Type, Name: DisplayName(n)})
		}
	}

	// 3. Links.
	baseLinks := map[Link]bool{}
	for _, lk := range base.Links {
		baseLinks[lk] = true
	}
	targetLinks := map[Link]bool{}
	for _, lk := range target.Links {
		targetLinks[lk] = true
		if !baseLinks[lk] {
			diff.LinksAdded = append(diff.LinksAdded, lk)
		}
	}
	for _, lk := range base.Links {
		if !targetLinks[lk] {
			diff.LinksRemoved = append(diff.LinksRemoved, lk)
		}
	}

	return diff
}

func decodeSettingsMap(raw json.RawMessage) map[string]any {
	m := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

func canonicalValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func isZeroJSON(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

func diffNodeSettings(oldRaw, newRaw json.RawMessage) []FieldChange {
	oldMap := decodeSettingsMap(oldRaw)
	newMap := decodeSettingsMap(newRaw)
	keys := map[string]bool{}
	for k := range oldMap {
		keys[k] = true
	}
	for k := range newMap {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	slices.Sort(sorted)

	var out []FieldChange
	for _, k := range sorted {
		ov, nv := oldMap[k], newMap[k]
		if isZeroJSON(ov) && isZeroJSON(nv) {
			continue
		}
		os, ns := canonicalValue(ov), canonicalValue(nv)
		if os == ns {
			continue
		}
		fc := FieldChange{Field: k, Before: os, After: ns}
		if strings.Contains(os, "\n") || strings.Contains(ns, "\n") || len(os) > 120 || len(ns) > 120 {
			fc.LineDiff = unifiedLineDiff(os, ns, 2)
		}
		out = append(out, fc)
	}
	return out
}

// unifiedLineDiff produces a compact unified diff for multi-line prompt/template text.
func unifiedLineDiff(before, after string, context int) string {
	a := strings.Split(before, "\n")
	b := strings.Split(after, "\n")
	if before == "" {
		a = nil
	}
	if after == "" {
		b = nil
	}
	// Guard memory on huge texts by falling back to simple summary if too many lines.
	if len(a)*len(b) > 250_000 {
		return fmt.Sprintf("--- before (%d lines)\n+++ after (%d lines)", len(a), len(b))
	}
	// LCS table.
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	type op struct {
		kind byte // ' ', '-', '+'
		text string
	}
	var ops []op
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, op{' ', a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, op{'-', a[i]})
			i++
		} else {
			ops = append(ops, op{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, op{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, op{'+', b[j]})
	}

	keep := make([]bool, len(ops))
	for idx, o := range ops {
		if o.kind != ' ' {
			lo := max(0, idx-context)
			hi := min(len(ops)-1, idx+context)
			for k := lo; k <= hi; k++ {
				keep[k] = true
			}
		}
	}
	var out strings.Builder
	skipping := false
	for idx, o := range ops {
		if !keep[idx] {
			skipping = true
			continue
		}
		if skipping && out.Len() > 0 {
			out.WriteString("...\n")
		}
		skipping = false
		out.WriteByte(o.kind)
		out.WriteString(o.text)
		out.WriteByte('\n')
	}
	return strings.TrimRight(out.String(), "\n")
}

// Markdown formats a GraphDiff as readable markdown for humans and agents.
func (d GraphDiff) Markdown() string {
	if d.Empty() {
		return "No semantic changes."
	}
	var b strings.Builder
	if len(d.DefaultsChanges) > 0 {
		b.WriteString("### Model defaults\n")
		for _, c := range d.DefaultsChanges {
			fmt.Fprintf(&b, "- `%s`: `%s` → `%s`\n", c.Field, c.Before, c.After)
		}
		b.WriteByte('\n')
	}
	if len(d.NodesAdded) > 0 {
		b.WriteString("### Nodes added\n")
		for _, n := range d.NodesAdded {
			fmt.Fprintf(&b, "- **%s** (`%s`, type `%s`)\n", n.Name, n.ID, n.Type)
		}
		b.WriteByte('\n')
	}
	if len(d.NodesRemoved) > 0 {
		b.WriteString("### Nodes removed\n")
		for _, n := range d.NodesRemoved {
			fmt.Fprintf(&b, "- **%s** (`%s`, type `%s`)\n", n.Name, n.ID, n.Type)
		}
		b.WriteByte('\n')
	}
	if len(d.NodesModified) > 0 {
		b.WriteString("### Nodes modified\n")
		for _, n := range d.NodesModified {
			if n.OldName != "" {
				fmt.Fprintf(&b, "#### %s (renamed from %s) `%s`\n", n.Name, n.OldName, n.ID)
			} else {
				fmt.Fprintf(&b, "#### %s `%s`\n", n.Name, n.ID)
			}
			for _, c := range n.Changes {
				if c.LineDiff != "" {
					fmt.Fprintf(&b, "- `%s`:\n```diff\n%s\n```\n", c.Field, c.LineDiff)
				} else {
					fmt.Fprintf(&b, "- `%s`: `%s` → `%s`\n", c.Field, c.Before, c.After)
				}
			}
		}
		b.WriteByte('\n')
	}
	if len(d.LinksAdded) > 0 || len(d.LinksRemoved) > 0 {
		b.WriteString("### Links\n")
		for _, l := range d.LinksAdded {
			fmt.Fprintf(&b, "- + `%s.%s → %s.%s`\n", l.From, l.Out, l.To, l.In)
		}
		for _, l := range d.LinksRemoved {
			fmt.Fprintf(&b, "- - `%s.%s → %s.%s`\n", l.From, l.Out, l.To, l.In)
		}
	}
	return strings.TrimSpace(b.String())
}
