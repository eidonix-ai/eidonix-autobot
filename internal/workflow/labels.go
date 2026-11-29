package workflow

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Classify runs a batch of structured decision questions (exclusive choice groups and/or
// independent yes/no items) over one context and outputs the items meeting Threshold.
// ApplyLabels applies and/or removes GitHub labels on an issue or pull request.
const (
	Classify    = "classify"
	ApplyLabels = "apply_labels"
)

// ClassifyParts are the parts of a Classify block's output. The tag itself holds selected.
var ClassifyParts = []Tag{
	{"selected", "the items meeting the probability threshold, comma-separated", false},
	{"remove", "items from exclusive groups superseded by a selected item, comma-separated", false},
	{"report", "the full probability breakdown for every group and item", false},
}

// ClassifySettings are a Classify block's settings.
type ClassifySettings struct {
	Model       ModelRef `json:"model"`
	Context     string   `json:"context"`
	Questions   string   `json:"questions"`
	Threshold   float64  `json:"threshold"`
	OutputTo    string   `json:"output_to,omitempty"`
	NoCaseEntry bool     `json:"no_case_entry,omitempty"`
}

// WritesToCase reports whether this Classify block appends its result to the case file.
func (s ClassifySettings) WritesToCase() bool { return !s.NoCaseEntry }

// ClassifyGroup is one parsed section of ClassifySettings.Questions.
type ClassifyGroup struct {
	Name          string
	Exclusive     bool   // true: single-choice decision head; false: independent yes/no per item
	Question      string // choice instructions when Exclusive is true
	ReplacePrefix string // optional prefix hint (e.g. "triage:")
	Items         []Choice
}

// DefaultClassify is a new Classify block's settings.
func DefaultClassify(kind string) ClassifySettings {
	ctx := "{pr:title}\n\n{pr:body}\n\nChanged files:\n{pr:files}\n\nCurrent labels: {pr:labels}"
	if kind == Issue {
		ctx = "{issue:title}\n\n{issue:body}\n\nCurrent labels: {issue:labels}"
	} else if kind == Discord {
		ctx = "{discord:message}"
	} else if IsLFA(kind) {
		ctx = "Feature: {lfa:title}\n\n{charter}\n\n{input.report}"
	}
	return ClassifySettings{
		Context:   ctx,
		Threshold: 0.6,
		Questions: "[Labels]\nbug: Observed behavior violates intended behavior or a contract.\nenhancement: Adds new capability or changes intended behavior.\ndocumentation: Documentation is the substantive scope.",
	}
}

// ClassifyFromForm reads a Classify block's settings from its form (except Model, parsed by web).
func ClassifyFromForm(get func(string) string) ClassifySettings {
	s := ClassifySettings{
		Context:     strings.TrimSpace(get("context")),
		Questions:   strings.TrimSpace(get("questions")),
		Threshold:   0.6,
		OutputTo:    get("output_to"),
		NoCaseEntry: get("case_entry") != "on",
	}
	if raw := strings.TrimSpace(get("threshold")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			s.Threshold = v
		} else {
			s.Threshold = -1 // triggers Check error
		}
	}
	return s
}

// ThresholdText formats the probability threshold cleanly for form inputs.
func (s ClassifySettings) ThresholdText() string {
	t := s.Threshold
	if t <= 0 {
		t = 0.6
	}
	return strconv.FormatFloat(t, 'f', 2, 64)
}

// Check confirms a Classify block's settings are valid and complete.
func (s ClassifySettings) Check() error {
	if !s.Model.Set() {
		return errors.New("choose a decision model")
	}
	if len(s.Context) > maxTemplate {
		return fmt.Errorf("context is limited to %d characters", maxTemplate)
	}
	if s.Threshold < 0.05 || s.Threshold > 0.99 {
		return errors.New("probability threshold must be between 0.05 and 0.99")
	}
	groups, err := ParseClassifySpec(s.Questions)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return errors.New("add at least one label or group to classify")
	}
	return nil
}

// Summary is the short line shown on the canvas card.
func (s ClassifySettings) Summary(models func(ModelRef) string) string {
	if !s.Model.Set() {
		return "Choose a model"
	}
	groups, err := ParseClassifySpec(s.Questions)
	if err != nil {
		return models(s.Model)
	}
	items := 0
	for _, g := range groups {
		items += len(g.Items)
	}
	return fmt.Sprintf("%d items · ≥%.0f%%", items, s.Threshold*100)
}

// ParseClassifySpec parses a Classify block's questions specification.
//
// Format:
//   - Blank lines and # comments are ignored.
//   - "[Group Name]" starts a group. Options after "|" in the header:
//     "exclusive" marks a single-choice group; "replace=prefix:" marks an exclusive group whose
//     selected option replaces other labels with that prefix.
//   - "? Question text" inside a group marks it as an exclusive single-choice group with that question.
//   - "name: description" (split on ": ") or "name" adds one label/option. Using ": " preserves colons
//     inside GitHub label names such as "triage:review" or "area:engram".
func ParseClassifySpec(spec string) ([]ClassifyGroup, error) {
	var groups []ClassifyGroup
	var cur *ClassifyGroup
	ensureGroup := func(name string) *ClassifyGroup {
		if cur == nil {
			groups = append(groups, ClassifyGroup{Name: name})
			cur = &groups[len(groups)-1]
		}
		return cur
	}
	for lineNo, raw := range strings.Split(spec, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inner := strings.TrimSpace(line[1 : len(line)-1])
			if inner == "" {
				return nil, fmt.Errorf("line %d: empty group header []", lineNo+1)
			}
			parts := strings.Split(inner, "|")
			g := ClassifyGroup{Name: strings.TrimSpace(parts[0])}
			if g.Name == "" {
				return nil, fmt.Errorf("line %d: group header needs a name", lineNo+1)
			}
			for _, opt := range parts[1:] {
				opt = strings.TrimSpace(opt)
				low := strings.ToLower(opt)
				switch {
				case low == "exclusive" || low == "choice":
					g.Exclusive = true
				case strings.HasPrefix(low, "replace="):
					g.Exclusive = true
					g.ReplacePrefix = strings.TrimSpace(opt[len("replace="):])
				case opt != "":
					return nil, fmt.Errorf("line %d: unknown group option %q (use exclusive or replace=prefix:)", lineNo+1, opt)
				}
			}
			groups = append(groups, g)
			cur = &groups[len(groups)-1]
			continue
		}
		if strings.HasPrefix(line, "?") {
			q := strings.TrimSpace(strings.TrimPrefix(line, "?"))
			if q == "" {
				return nil, fmt.Errorf("line %d: question after ? cannot be empty", lineNo+1)
			}
			g := ensureGroup("Choice")
			g.Exclusive = true
			if g.Question == "" {
				g.Question = q
			} else {
				g.Question += "\n" + q
			}
			continue
		}
		// Allow optional leading "- " bullet for readability.
		line = strings.TrimSpace(strings.TrimPrefix(line, "- "))
		name, desc := line, ""
		if idx := strings.Index(line, ": "); idx >= 0 {
			name = strings.TrimSpace(line[:idx])
			desc = strings.TrimSpace(line[idx+2:])
		} else if strings.HasSuffix(line, ":") {
			name = strings.TrimSpace(strings.TrimSuffix(line, ":"))
		}
		if name == "" {
			return nil, fmt.Errorf("line %d: missing label name", lineNo+1)
		}
		g := ensureGroup("Labels")
		for _, existing := range g.Items {
			if strings.EqualFold(existing.Name, name) {
				return nil, fmt.Errorf("line %d: duplicate item %q in group %s", lineNo+1, name, g.Name)
			}
		}
		g.Items = append(g.Items, Choice{Name: name, Description: desc})
	}
	var out []ClassifyGroup
	for _, g := range groups {
		if len(g.Items) == 0 {
			return nil, fmt.Errorf("group %q has no labels or options", g.Name)
		}
		if g.Exclusive && len(g.Items) < 2 {
			// Single option is still valid once auto-"none" is added, unless the single option is "none".
			if strings.EqualFold(g.Items[0].Name, "none") {
				return nil, fmt.Errorf("exclusive group %q needs at least one real label option", g.Name)
			}
		}
		if g.Exclusive && g.Question == "" {
			g.Question = fmt.Sprintf("Which %s label best applies to this item? Choose none if none apply.", g.Name)
		}
		out = append(out, g)
	}
	return out, nil
}

// RepoLabelSpec is a minimal label name + description used to format repo labels into Classify text.
type RepoLabelSpec struct {
	Name        string
	Description string
}

// FormatRepoLabelsSpec turns a repository's GitHub labels into a clean Classify specification,
// grouping prefixed labels (triage:*, priority:*, area:*, model:*, etc.) together.
func FormatRepoLabelsSpec(labels []RepoLabelSpec) string {
	type bucket struct {
		prefix string
		items  []RepoLabelSpec
	}
	byPrefix := map[string]*bucket{}
	var order []string
	var unprefixed []RepoLabelSpec

	sorted := append([]RepoLabelSpec{}, labels...)
	slices.SortFunc(sorted, func(a, b RepoLabelSpec) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	for _, l := range sorted {
		name := strings.TrimSpace(l.Name)
		if name == "" {
			continue
		}
		l.Name = name
		l.Description = strings.TrimSpace(l.Description)
		if p, _, ok := strings.Cut(name, ":"); ok && p != "" {
			key := strings.ToLower(p)
			b, exists := byPrefix[key]
			if !exists {
				b = &bucket{prefix: p + ":"}
				byPrefix[key] = b
				order = append(order, key)
			}
			b.items = append(b.items, l)
		} else {
			unprefixed = append(unprefixed, l)
		}
	}

	var sections []string
	writeItem := func(b *strings.Builder, l RepoLabelSpec) {
		if l.Description != "" {
			fmt.Fprintf(b, "%s: %s\n", l.Name, l.Description)
		} else {
			fmt.Fprintf(b, "%s\n", l.Name)
		}
	}
	if len(unprefixed) > 0 {
		var b strings.Builder
		b.WriteString("[Type]\n")
		for _, l := range unprefixed {
			writeItem(&b, l)
		}
		sections = append(sections, strings.TrimRight(b.String(), "\n"))
	}
	// Put triage and priority first when present (usually exclusive single-choice groups).
	priorityOrder := []string{"triage", "priority", "area", "model"}
	var ordered []string
	seen := map[string]bool{}
	for _, k := range priorityOrder {
		if _, ok := byPrefix[k]; ok {
			ordered = append(ordered, k)
			seen[k] = true
		}
	}
	for _, k := range order {
		if !seen[k] {
			ordered = append(ordered, k)
		}
	}
	for _, k := range ordered {
		bk := byPrefix[k]
		title := strings.ToUpper(k[:1]) + k[1:]
		var b strings.Builder
		if k == "triage" || k == "priority" {
			fmt.Fprintf(&b, "[%s | replace=%s]\n", title, bk.prefix)
			if k == "triage" {
				b.WriteString("? Which primary triage status is the next blocking action for this item?\n")
			} else {
				b.WriteString("? What bug priority applies? Choose none for features, docs, or optimizations without a bug.\n")
			}
			for _, l := range bk.items {
				writeItem(&b, l)
			}
			b.WriteString("none: No label in this group applies.\n")
		} else {
			fmt.Fprintf(&b, "[%s]\n", title)
			for _, l := range bk.items {
				writeItem(&b, l)
			}
		}
		sections = append(sections, strings.TrimRight(b.String(), "\n"))
	}
	return strings.Join(sections, "\n\n")
}

// ApplyLabelsSettings are an Apply Labels block's settings.
type ApplyLabelsSettings struct {
	Add             string `json:"add"`
	Remove          string `json:"remove,omitempty"`
	ReplacePrefixes string `json:"replace_prefixes,omitempty"`
	Trial           bool   `json:"trial"`
	OutputTo        string `json:"output_to,omitempty"`
	NoCaseEntry     bool   `json:"no_case_entry,omitempty"`
}

// WritesToCase reports whether this Apply Labels block records its applied/previewed diff in the case file.
func (s ApplyLabelsSettings) WritesToCase() bool { return !s.NoCaseEntry }

// DefaultApplyLabels is a new Apply Labels block's settings, in trial mode until turned off.
func DefaultApplyLabels() ApplyLabelsSettings {
	return ApplyLabelsSettings{
		Add:             "{input}",
		Remove:          "",
		ReplacePrefixes: "triage:, priority:",
		Trial:           true,
	}
}

// ApplyLabelsFromForm reads an Apply Labels block's settings from its form.
func ApplyLabelsFromForm(get func(string) string) ApplyLabelsSettings {
	return ApplyLabelsSettings{
		Add:             strings.TrimSpace(get("add")),
		Remove:          strings.TrimSpace(get("remove")),
		ReplacePrefixes: strings.TrimSpace(get("replace_prefixes")),
		Trial:           get("trial") == "on",
		OutputTo:        get("output_to"),
		NoCaseEntry:     get("case_entry") != "on",
	}
}

// Check confirms an Apply Labels block's settings are complete.
func (s ApplyLabelsSettings) Check() error {
	if strings.TrimSpace(s.Add) == "" && strings.TrimSpace(s.Remove) == "" {
		return errors.New("specify labels to add or remove")
	}
	if len(s.Add) > maxTemplate || len(s.Remove) > maxTemplate {
		return fmt.Errorf("label templates are limited to %d characters", maxTemplate)
	}
	if len(s.ReplacePrefixes) > 400 {
		return errors.New("replace prefixes is limited to 400 characters")
	}
	return nil
}

// Summary is the short line shown on the canvas card.
func (s ApplyLabelsSettings) Summary() string {
	line := "Apply GitHub labels"
	if s.Trial {
		line += " (trial)"
	}
	return line
}

// ParseLabelList splits a comma- or newline-separated list of label names, trimming whitespace
// and ignoring blank or "none" entries, preserving order and deduplicating case-insensitively.
func ParseLabelList(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		name := strings.TrimSpace(part)
		name = strings.Trim(name, "`\"'")
		name = strings.TrimSpace(strings.TrimPrefix(name, "- "))
		if name == "" || strings.EqualFold(name, "none") || strings.EqualFold(name, "(none)") {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	return out
}

// ComputeLabelDiff computes the minimal set of labels to add and remove against current GitHub labels.
// Labels already present are not re-added; labels not present are not removed. Whenever any label in
// add matches a prefix in replacePrefixes, any other current label sharing that prefix is scheduled
// for removal while unrelated maintainer labels stay untouched.
func ComputeLabelDiff(current, add, remove, replacePrefixes []string) (toAdd, toRemove []string) {
	curMap := map[string]string{} // lower -> exact current name
	for _, c := range current {
		c = strings.TrimSpace(c)
		if c != "" {
			curMap[strings.ToLower(c)] = c
		}
	}
	addSet := map[string]bool{}
	for _, a := range add {
		key := strings.ToLower(a)
		if addSet[key] {
			continue
		}
		addSet[key] = true
		if _, present := curMap[key]; !present {
			toAdd = append(toAdd, a)
		}
	}

	remSeen := map[string]bool{}
	scheduleRemove := func(name string) {
		key := strings.ToLower(name)
		if addSet[key] || remSeen[key] {
			return
		}
		exact, present := curMap[key]
		if !present {
			return
		}
		remSeen[key] = true
		toRemove = append(toRemove, exact)
	}

	for _, r := range remove {
		scheduleRemove(r)
	}

	// Prefix replacement: if add contains a label with prefix P, remove other current labels with prefix P.
	for _, pref := range replacePrefixes {
		pref = strings.TrimSpace(pref)
		if pref == "" {
			continue
		}
		lowPref := strings.ToLower(pref)
		hasNew := false
		for _, a := range add {
			if strings.HasPrefix(strings.ToLower(a), lowPref) {
				hasNew = true
				break
			}
		}
		if !hasNew {
			continue
		}
		for _, c := range current {
			c = strings.TrimSpace(c)
			if c != "" && strings.HasPrefix(strings.ToLower(c), lowPref) {
				scheduleRemove(c)
			}
		}
	}
	return toAdd, toRemove
}
