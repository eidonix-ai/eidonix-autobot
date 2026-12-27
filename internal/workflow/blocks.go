package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// More step blocks: a route by simple facts, and a test on a machine.
const (
	Condition = "condition"
	TestRun   = "test_run"
)

// TagRule checks one output or built-in tag against an operator in a Condition block.
// Supported ops: "is_set", "is_empty", "contains", "not_contains", "equals", "not_equals", "starts_with", "in", "not_in".
type TagRule struct {
	Tag   string `json:"tag"`
	Op    string `json:"op"`
	Value string `json:"value,omitempty"`
}

// ConditionSettings are a Condition node's settings: rules about the item, each on or off, and
// whether all of the ones on must hold or any. It routes without a model.
type ConditionSettings struct {
	Match string `json:"match"` // "all" or "any"

	Files     string    `json:"files,omitempty"`      // a changed file matches this pattern (pull requests)
	MoreLines int       `json:"more_lines,omitempty"` // more changed lines than this (pull requests); 0: off
	Author    string    `json:"author,omitempty"`     // "bot", "first_time", "outside" or "member"; "": off
	Label     string    `json:"label,omitempty"`      // has this label
	Contains  string    `json:"contains,omitempty"`   // the title or description contains this (any case)
	Tag       string    `json:"tag,omitempty"`        // legacy single output tag ...
	TagHas    string    `json:"tag_has,omitempty"`    // ... contains this (any case)
	TagRules  []TagRule `json:"tag_rules,omitempty"`  // structured tag rules (takes precedence over legacy Tag/TagHas)
	RawRules  string    `json:"-"`                    // preserves raw textarea input on form parse error

	OutputTo string `json:"output_to,omitempty"` // what each rule found, as a tag
}

// DefaultCondition is a new Condition node's settings.
func DefaultCondition() ConditionSettings { return ConditionSettings{Match: "all"} }

// EffectiveTagRules returns the active tag rules (TagRules when present, else the legacy single Tag/TagHas rule).
func (s ConditionSettings) EffectiveTagRules() []TagRule {
	if len(s.TagRules) > 0 {
		return s.TagRules
	}
	if s.Tag != "" {
		return []TagRule{{Tag: s.Tag, Op: "contains", Value: s.TagHas}}
	}
	return nil
}

// HasTagRulesUI reports whether the Tag rules checkbox should be checked in the modal form.
func (s ConditionSettings) HasTagRulesUI() bool {
	return len(s.EffectiveTagRules()) > 0 || strings.TrimSpace(s.RawRules) != ""
}

// TagRulesText formats EffectiveTagRules() as one rule per line for the canvas form textarea.
func (s ConditionSettings) TagRulesText() string {
	if s.RawRules != "" {
		return s.RawRules
	}
	rules := s.EffectiveTagRules()
	if len(rules) == 0 {
		return ""
	}
	lines := make([]string, 0, len(rules))
	for _, r := range rules {
		op := r.Op
		if op == "" {
			op = "contains"
		}
		if op == "is_set" || op == "is_empty" {
			lines = append(lines, r.Tag+" "+op)
		} else {
			lines = append(lines, strings.TrimSpace(r.Tag+" "+op+" "+r.Value))
		}
	}
	return strings.Join(lines, "\n")
}

// ParseTagRules parses multi-line tag rules ("tag op [value]" per non-empty line).
func ParseTagRules(raw string) ([]TagRule, error) {
	var out []TagRule
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("tag rule line %d (%q): use 'tag is_set', 'tag is_empty', or 'tag <op> <value>'", i+1, line)
		}
		tag := strings.Trim(fields[0], "{}")
		op := strings.ToLower(fields[1])
		// Preserve spacing in value by slicing after the second token.
		rest := strings.TrimSpace(line[len(fields[0]):])
		val := strings.TrimSpace(rest[len(fields[1]):])
		out = append(out, TagRule{Tag: tag, Op: op, Value: val})
	}
	return out, nil
}

func validTagOp(op string) bool {
	switch op {
	case "", "contains", "not_contains", "equals", "not_equals", "starts_with", "in", "not_in", "is_set", "is_empty":
		return true
	}
	return false
}

func isValidConditionTagName(kind, tag string) bool {
	if isBuiltInTag(kind, tag) {
		return true
	}
	base, part, hasDot := strings.Cut(tag, ".")
	if !tagNameRE.MatchString(base) {
		return false
	}
	if !hasDot {
		return true
	}
	return tagNameRE.MatchString(part)
}

// rules counts the rules that are on.
func (s ConditionSettings) rules() int {
	n := 0
	for _, on := range []bool{s.Files != "", s.MoreLines > 0, s.Author != "", s.Label != "", s.Contains != ""} {
		if on {
			n++
		}
	}
	n += len(s.EffectiveTagRules())
	return n
}

// Check confirms a Condition node's settings are sensible.
func (s ConditionSettings) Check(kind string) error {
	switch {
	case s.Match != "all" && s.Match != "any":
		return errors.New("choose whether all rules must hold or any")
	case s.rules() == 0:
		return errors.New("turn on at least one rule")
	case s.MoreLines < 0:
		return errors.New("the number of lines cannot be negative")
	case kind == Issue && (s.Files != "" || s.MoreLines > 0):
		return errors.New("an issue changes no files: use the other rules")
	case kind == Discord && (s.Files != "" || s.MoreLines > 0 || s.Author != "" || s.Label != ""):
		return errors.New("a Discord message has no files, labels or GitHub author: use Contains or Tag rules")
	case s.Author != "" && s.Author != "bot" && s.Author != "first_time" && s.Author != "outside" && s.Author != "member":
		return errors.New("choose who the author is")
	}
	for _, r := range s.EffectiveTagRules() {
		if !isValidConditionTagName(kind, r.Tag) {
			return errors.New("the tag is a lower-case word, tag.part, or built-in tag, such as value_proposition.report or run:trigger")
		}
		if !validTagOp(r.Op) {
			return fmt.Errorf("unknown tag operator %q: use is_set, is_empty, contains, not_contains, equals, not_equals, starts_with, in, or not_in", r.Op)
		}
		if (r.Op == "not_contains" || r.Op == "equals" || r.Op == "not_equals" || r.Op == "starts_with" || r.Op == "in" || r.Op == "not_in") && strings.TrimSpace(r.Value) == "" {
			return fmt.Errorf("tag rule {%s} %s needs a value", r.Tag, r.Op)
		}
	}
	if s.Files != "" {
		if _, err := path.Match(s.Files, "x"); err != nil {
			return fmt.Errorf("%q is not a file pattern", s.Files)
		}
	}
	return nil
}

// ConditionFromForm reads a Condition node's settings from its form: each rule's box, then its value.
func ConditionFromForm(get func(string) string) (ConditionSettings, error) {
	on := func(k string) bool { return get("on_"+k) == "on" }
	s := ConditionSettings{Match: get("match")}
	if on("files") {
		s.Files = strings.TrimSpace(get("files"))
	}
	if on("lines") {
		s.MoreLines, _ = strconv.Atoi(get("more_lines"))
	}
	if on("author") {
		s.Author = get("author")
	}
	if on("label") {
		s.Label = strings.TrimSpace(get("label"))
	}
	if on("contains") {
		s.Contains = strings.TrimSpace(get("contains"))
	}
	if on("tag_rules") {
		raw := get("tag_rules")
		rules, err := ParseTagRules(raw)
		if err != nil {
			s.RawRules = raw
			return s, err
		}
		s.TagRules = rules
	} else if on("tag") {
		s.Tag, s.TagHas = strings.Trim(strings.TrimSpace(get("tag")), "{}"), strings.TrimSpace(get("tag_has"))
	}
	return s, nil
}

// ItemFacts are what a Condition knows of the item.
type ItemFacts struct {
	Files       []string // the changed files' paths
	Lines       int      // lines added and removed
	Author      string
	Association string // GitHub's word for the author: OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, FIRST_TIME_CONTRIBUTOR, FIRST_TIMER, NONE
	Labels      []string
	Title, Body string
	Tags        map[string]string
}

// Holds reports whether the condition holds for the item, with what each rule found.
func (s ConditionSettings) Holds(f ItemFacts) (bool, []string) {
	var results []bool
	var notes []string
	rule := func(ok bool, what string) {
		results = append(results, ok)
		mark := "✗"
		if ok {
			mark = "✓"
		}
		notes = append(notes, mark+" "+what)
	}
	if s.Files != "" {
		hit := ""
		for _, p := range f.Files {
			if matchPath(s.Files, p) {
				hit = p
				break
			}
		}
		rule(hit != "", "a changed file matches "+s.Files+map[bool]string{true: " (" + hit + ")", false: ""}[hit != ""])
	}
	if s.MoreLines > 0 {
		rule(f.Lines > s.MoreLines, fmt.Sprintf("%d changed lines, more than %d", f.Lines, s.MoreLines))
	}
	if s.Author != "" {
		bot := strings.HasSuffix(f.Author, "[bot]")
		var ok bool
		switch s.Author {
		case "bot":
			ok = bot
		case "first_time":
			ok = f.Association == "FIRST_TIME_CONTRIBUTOR" || f.Association == "FIRST_TIMER"
		case "outside":
			ok = !bot && f.Association != "OWNER" && f.Association != "MEMBER" && f.Association != "COLLABORATOR"
		case "member":
			ok = f.Association == "OWNER" || f.Association == "MEMBER" || f.Association == "COLLABORATOR"
		}
		rule(ok, "its author "+f.Author+" is "+map[string]string{"bot": "a bot", "first_time": "a first-time contributor",
			"outside": "from outside the project", "member": "a member of the project"}[s.Author])
	}
	if s.Label != "" {
		has := false
		for _, l := range f.Labels {
			has = has || strings.EqualFold(l, s.Label)
		}
		rule(has, "it has the label "+s.Label)
	}
	if s.Contains != "" {
		rule(strings.Contains(strings.ToLower(f.Title+"\n"+f.Body), strings.ToLower(s.Contains)), "its title or description contains “"+s.Contains+"”")
	}
	for _, r := range s.EffectiveTagRules() {
		raw := Value(f.Tags, r.Tag)
		trimmed := strings.TrimSpace(raw)
		op := r.Op
		if op == "" {
			op = "contains"
		}
		inList := func(val, list string) bool {
			v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(val)), "@")
			if v == "" {
				return false
			}
			for _, item := range strings.Split(list, ",") {
				c := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item)), "@")
				if c != "" && c == v {
					return true
				}
			}
			return false
		}
		switch op {
		case "is_set":
			rule(trimmed != "", "{"+r.Tag+"} is set")
		case "is_empty":
			rule(trimmed == "", "{"+r.Tag+"} is empty")
		case "not_contains":
			rule(!strings.Contains(strings.ToLower(raw), strings.ToLower(r.Value)), "{"+r.Tag+"} does not contain “"+r.Value+"”")
		case "equals":
			rule(strings.EqualFold(trimmed, strings.TrimSpace(r.Value)), "{"+r.Tag+"} equals “"+r.Value+"”")
		case "not_equals":
			rule(!strings.EqualFold(trimmed, strings.TrimSpace(r.Value)), "{"+r.Tag+"} does not equal “"+r.Value+"”")
		case "starts_with":
			rule(strings.HasPrefix(strings.ToLower(trimmed), strings.ToLower(strings.TrimSpace(r.Value))), "{"+r.Tag+"} starts with “"+r.Value+"”")
		case "in":
			rule(inList(trimmed, r.Value), "{"+r.Tag+"} is in “"+r.Value+"”")
		case "not_in":
			rule(!inList(trimmed, r.Value), "{"+r.Tag+"} is not in “"+r.Value+"”")
		default:
			rule(strings.Contains(strings.ToLower(raw), strings.ToLower(r.Value)), "{"+r.Tag+"} contains “"+r.Value+"”")
		}
	}
	all, any := true, false
	for _, r := range results {
		all, any = all && r, any || r
	}
	if s.Match == "any" {
		return any, notes
	}
	return all, notes
}

// matchPath matches a pattern against a whole path or, with no slash in it, against the file name;
// a pattern ending in /* covers everything under that folder.
func matchPath(pattern, p string) bool {
	if !strings.Contains(pattern, "/") {
		ok, _ := path.Match(pattern, path.Base(p))
		return ok
	}
	if ok, _ := path.Match(pattern, p); ok {
		return true
	}
	if dir, ok := strings.CutSuffix(pattern, "/*"); ok {
		return strings.HasPrefix(p, dir+"/")
	}
	return false
}

// TestRunSettings are a Test Run node's settings: a script on one of the workspace's machines,
// with the item's code (a pull request's head) in its folder. It passes when the script exits 0.
type TestRunSettings struct {
	Machine int64  `json:"machine"`
	Script  string `json:"script"` // a template; bash, with -e and -x
	GPUs    int    `json:"gpus"`
	Minutes int    `json:"minutes"`
	// OutputTo keeps the run's summary and the end of its output as a tag.
	OutputTo string `json:"output_to,omitempty"`
}

// DefaultTestRun is a new Test Run node's settings.
func DefaultTestRun() TestRunSettings {
	return TestRunSettings{Script: "make test", Minutes: 30}
}

// Check confirms a Test Run node's settings are complete; the machine being the workspace's is the
// web layer's to check.
func (s TestRunSettings) Check() error {
	switch {
	case s.Machine == 0:
		return errors.New("choose a machine")
	case strings.TrimSpace(s.Script) == "":
		return errors.New("write the script")
	case len(s.Script) > 64<<10:
		return errors.New("the script is limited to 64 KB")
	case s.GPUs < 0 || s.GPUs > 8:
		return errors.New("GPUs are 0 to 8")
	case s.Minutes < 1 || s.Minutes > 120:
		return errors.New("the time limit is 1 to 120 minutes")
	}
	return nil
}

// TestRunFromForm reads a Test Run node's settings from its form.
func TestRunFromForm(get func(string) string) TestRunSettings {
	s := TestRunSettings{Script: strings.TrimSpace(get("script"))}
	s.Machine, _ = strconv.ParseInt(get("machine"), 10, 64)
	s.GPUs, _ = strconv.Atoi(get("gpus"))
	s.Minutes, _ = strconv.Atoi(get("minutes"))
	return s
}

// SettingsOf reads a node's settings into the type of def, or returns def when it has none yet.
func SettingsOf[T any](n Node, def T) (T, error) {
	if len(n.Settings) == 0 {
		return def, nil
	}
	var s T
	if err := json.Unmarshal(n.Settings, &s); err != nil {
		t, _ := TypeOf(n.Type)
		return s, fmt.Errorf("%s: unreadable settings", t.Label)
	}
	return s, nil
}

// People.
const Approval = "approval"

// ApprovalSettings are a Human Approval node's settings: the question asked above the buttons, the
// details shown above it, and how long to wait.
type ApprovalSettings struct {
	Question string `json:"question,omitempty"` // a template; a block saved before it existed has none
	Request  string `json:"request"`            // a template: the optional details, shown above the question
	Hours    int    `json:"hours"`
	// OutputTo keeps the answer (who gave it, and when) as a tag.
	OutputTo string `json:"output_to,omitempty"`
}

// DefaultApproval is a new Human Approval node's settings, for a workflow of kind.
func DefaultApproval(kind string) ApprovalSettings {
	if IsLFA(kind) {
		return ApprovalSettings{Question: "Proceed with {lfa:title}?", Hours: 24}
	}
	if kind == Issue {
		return ApprovalSettings{Question: "Go on with {issue}?", Hours: 24}
	}
	return ApprovalSettings{Question: "Run {pr} on the hardware?", Hours: 24}
}

// Check confirms a Human Approval node's settings are complete.
func (s ApprovalSettings) Check() error {
	switch {
	case strings.TrimSpace(s.Question) == "":
		return errors.New("write the question asked above the buttons")
	case len(s.Question) > 1000:
		return errors.New("the question is limited to 1,000 characters")
	case len(s.Request) > 4000:
		return errors.New("the details are limited to 4,000 characters")
	case s.Hours < 1 || s.Hours > 336:
		return errors.New("the time limit is 1 to 336 hours (two weeks)")
	}
	return nil
}

// CheckRun is Check for a step about to run: a block saved before the question existed (details
// only) still runs, asking as it always did.
func (s ApprovalSettings) CheckRun() error {
	if s.Question == "" && strings.TrimSpace(s.Request) != "" {
		s.Question = "-"
	}
	return s.Check()
}

// Junction is the block called Node on the canvas: a wire connector. Any number of links may come
// into its one input and leave its one output; it does no work, has no settings but its name and
// keeps no output tag. A block after it sees what it would see with the links joined directly: the
// steps that fired into the Node are the sources of the steps after it (the engine looks through it),
// and the tags of everything upstream of the Node are upstream of them too.
const Junction = "junction"

// JunctionSettings are a Node's settings: none, but the type is kept so that its form is a settings
// form like any other block's.
type JunctionSettings struct{}

// ModelOverride is a pass-through block (like Node/Junction) that overrides the model used by
// downstream Agent block(s) reached on the branch that passed through it. It produces no output
// tag and passes upstream {input} sources straight through, letting a Decision, Condition, or
// PR Super Review branch switch models without duplicating downstream Agent blocks.
const ModelOverride = "model_override"

// ModelOverrideSettings configure a Model Override block.
type ModelOverrideSettings struct {
	Model     ModelRef `json:"model,omitempty"`      // explicit model override; empty inherits ModelTier
	ModelTier string   `json:"model_tier,omitempty"` // "super" (workflow Super Agent, default) or "" (Default Agent)
	Scope     string   `json:"scope,omitempty"`      // "next" (next non-formatter Agent block only, default) or "downstream" (all downstream Agent blocks)
}

// DefaultModelOverride is a new Model Override node's settings: Super Agent, next Agent block only.
func DefaultModelOverride() ModelOverrideSettings {
	return ModelOverrideSettings{ModelTier: "super", Scope: "next"}
}

// EffectiveScope returns "downstream" or "next" (default).
func (s ModelOverrideSettings) EffectiveScope() string {
	if s.Scope == "downstream" {
		return "downstream"
	}
	return "next"
}

// ResolveModel returns the effective model for this override block given workflow defaults.
func (s ModelOverrideSettings) ResolveModel(defs ModelDefaults) ModelRef {
	if s.Model.Set() {
		return s.Model
	}
	if s.ModelTier == "super" {
		return defs.Super
	}
	return defs.Agent
}

// Check validates a Model Override node's settings.
func (s ModelOverrideSettings) Check() error {
	if s.ModelTier != "" && s.ModelTier != "super" {
		return errors.New("choose a valid model tier")
	}
	if s.Scope != "" && s.Scope != "next" && s.Scope != "downstream" {
		return errors.New("choose whether the override applies to the next agent or all downstream agents")
	}
	return nil
}

// Summary is the one-line subtitle shown on the canvas node.
func (s ModelOverrideSettings) Summary(defs ModelDefaults) string {
	who := "Default Agent"
	if s.Model.Set() {
		who = s.Model.Model
	} else if s.ModelTier == "super" {
		who = "Super Agent"
		if defs.Super.Set() {
			who += " (" + defs.Super.Model + ")"
		}
	} else if defs.Agent.Set() {
		who += " (" + defs.Agent.Model + ")"
	}
	scope := "next agent"
	if s.EffectiveScope() == "downstream" {
		scope = "all downstream"
	}
	return who + " · " + scope
}

// Restartable says whether the node of a graph (as JSON) may simply run again after Autobot restarted
// while it ran: an Agent, a Decision, a Condition, a Node, or a Model Override only compute, and a
// run of them that was cut off left nothing behind. A Post, a Case Entry, a Test Run or an Approval
// may have written, posted or started something already, so they are never run twice.
func Restartable(graph, node string) bool {
	var g Graph
	if json.Unmarshal([]byte(graph), &g) != nil {
		return false
	}
	for _, n := range g.Nodes {
		if n.ID == node {
			switch n.Type {
			case Agent, Decision, Classify, Condition, Junction, ModelOverride, Loop:
				return true
			}
			return false
		}
	}
	return false
}
