// Package workflow is a workspace's workflows: one for pull requests and one for issues, each a
// set of nodes placed on a canvas and joined by links. An event node says when a workflow runs on an
// item; the nodes it links to (agents, decisions, and later testing and posting) run after it. A link
// runs from a named output of one node to a named input of another, so a node can fan out (one output
// to several nodes, or a decision with one output per choice) and links can collapse into one input.
// The one shape refused for now is a loop, because nothing runs loops yet; how a node with several
// incoming links waits for them is the engine's to decide, and nothing here fixes it.
package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The workflow kinds, one tab each.
const (
	PR      = "pr"
	Issue   = "issue"
	Testing = "testing" // dedicated hardware/regression testing workflow canvas for pull requests
	Discord = "discord"
	LFA     = "lfa" // Large Feature Addition tab, organized into user-defined pages ("lfa:<pageID>")
)

// IsPRKind reports whether kind operates on pull requests (either the main PR review canvas or the
// dedicated Testing canvas).
func IsPRKind(kind string) bool { return kind == PR || kind == Testing }

// DiscordMention is the event node that triggers when someone @mentions the bot in Discord.
const DiscordMention = "discord_mention"

// LFAKickOff is the manual kick-off event node for Large Feature Addition workflow pages.
const LFAKickOff = "lfa_kickoff"

// PRConflict is the event node that triggers when an open pull request has remained conflicted
// against its base branch on the same commit for a configurable duration.
const PRConflict = "pr_conflict"

// PRFollowUp is the on-demand event node triggered when a maintainer submits a targeted question
// via "Ask Frontier Follow-up" on the Merge Ready dashboard.
const PRFollowUp = "pr_followup"

// PROwnerDecision is the automatic PR canvas event node triggered when a repository owner records
// an adjudication on the Merge Ready -> Pending Decisions dashboard (not on Dismiss).
const PROwnerDecision = "pr_owner_decision"

// TestRequested and TestRecommended are the entry-point event blocks on the dedicated Testing
// workflow canvas. TestRequested fires on demand when a maintainer clicks "Send to Testing" on
// /merge-ready; TestRecommended fires automatically (when placed and linked on a live Testing
// canvas) whenever a PR review's Merge Queue block publishes a non-empty test recommendation.
const (
	TestRequested   = "test_requested"
	TestRecommended = "test_recommended"
)

// IsLFA reports whether kind is the LFA tab or one of its pages ("lfa:<pageID>").
func IsLFA(kind string) bool { return kind == LFA || strings.HasPrefix(kind, LFA+":") }

// BaseKind maps any LFA page kind ("lfa:<pageID>") to LFA, leaving other kinds unchanged.
func BaseKind(kind string) string {
	if IsLFA(kind) {
		return LFA
	}
	return kind
}

// LFAPageID returns the page id from an LFA page kind ("lfa:<pageID>"), or "" otherwise.
func LFAPageID(kind string) string {
	id, ok := strings.CutPrefix(kind, LFA+":")
	if !ok {
		return ""
	}
	return id
}

// LFAKind builds the workflow kind key for an LFA page id.
func LFAKind(pageID string) string { return LFA + ":" + pageID }

// PRBacklog and IssueBacklog are idle catch-up event blocks: while the workflow is Live and the
// workspace is idle, they pick open items with no case file yet.
// PRSuperReview is an explicit canvas trigger block for escalating a completed PR review with an
// override model.
const (
	PRBacklog     = "pr_backlog"
	IssueBacklog  = "issue_backlog"
	PRSuperReview = "pr_super_review"
)

// IsBacklogEvent reports whether typ is an idle backlog catch-up event block.
func IsBacklogEvent(typ string) bool { return typ == PRBacklog || typ == IssueBacklog }

// Kinds lists the workflow kinds in tab order.
var Kinds = []string{PR, Issue, Testing, Discord, LFA}

// KindLabel names a kind for a tab.
func KindLabel(kind string) string {
	switch BaseKind(kind) {
	case PR:
		return "Pull requests"
	case Testing:
		return "Testing"
	case Discord:
		return "Discord"
	case LFA:
		return "Large features"
	default:
		return "Issues"
	}
}

// NodeType is a kind of node that can be placed on a workflow's canvas.
type NodeType struct {
	Type      string   `json:"type"`
	Kind      string   `json:"kind"` // the workflow it belongs to; "" for steps, which go in any
	AlsoKinds []string `json:"-"`    // additional workflow kinds where this node type is allowed
	Label     string   `json:"label"`
	Event     bool     `json:"event"`   // starts a chain: no input
	OnlyItems bool     `json:"-"`       // PR/Issue/Testing workflows only (uses a GitHub item or case file)
	Hidden    bool     `json:"-"`       // no longer offered when placing a block
	Outputs   []string `json:"outputs"` // a new node's outputs, filled by TypesFor
}

// AllowedIn reports whether this node type may be placed on a canvas of base workflow kind.
func (t NodeType) AllowedIn(base string) bool {
	if t.OnlyItems && base == Discord {
		return false
	}
	if t.Kind == "" || t.Kind == base {
		return true
	}
	return has(t.AlsoKinds, base)
}

// Types are every node type, in menu order.
var Types = []NodeType{
	{Type: "pr_ready", Kind: PR, Label: "PR First Ready", Event: true},
	{Type: "pr_draft", Kind: PR, Label: "PR Draft", Event: true},
	{Type: "pr_activity", Kind: PR, Label: "PR Activity", Event: true},
	{Type: PRBacklog, Kind: PR, Label: "PR Backlog", Event: true},
	{Type: PRConflict, Kind: PR, Label: "PR Conflict", Event: true},
	{Type: PRSuperReview, Kind: PR, Label: "PR Super Review", Event: true},
	{Type: PRFollowUp, Kind: PR, Label: "PR Follow-up", Event: true},
	{Type: PROwnerDecision, Kind: PR, Label: "Owner Decision", Event: true},
	{Type: "issue_opened", Kind: Issue, Label: "Issue Opened", Event: true},
	{Type: IssueBacklog, Kind: Issue, Label: "Issue Backlog", Event: true},
	{Type: TestRequested, Kind: Testing, Label: "Test Requested", Event: true},
	{Type: TestRecommended, Kind: Testing, Label: "Test Recommended", Event: true},
	{Type: DiscordMention, Kind: Discord, Label: "Discord Mention", Event: true},
	{Type: LFAKickOff, Kind: LFA, Label: "Kick Off", Event: true},
	{Type: Agent, Label: "Agent"},
	{Type: Decision, Label: "Decision"},
	{Type: Classify, Label: "Classify"},
	{Type: CaseEntry, Label: "Case Entry", OnlyItems: true},
	{Type: Post, Label: "Post"},
	{Type: MergeQueue, Kind: PR, AlsoKinds: []string{Testing}, Label: "Merge Queue", OnlyItems: true},
	{Type: ApplyLabels, Label: "Apply Labels", OnlyItems: true},
	{Type: Condition, Label: "Condition"},
	{Type: TestRun, Label: "Test Run", OnlyItems: true},
	{Type: Approval, Label: "Human Approval", OnlyItems: true},
	{Type: ExternalReview, Label: "External Review", OnlyItems: true},
	{Type: Loop, Label: "Loop"},
	{Type: OpenPR, Label: "Open PR", OnlyItems: true},
	{Type: ClosePR, Kind: PR, Label: "Close PR", OnlyItems: true},
	{Type: ModelOverride, Label: "Model Override"},
	{Type: Junction, Label: "Node"},
	// The two blocks Post replaced: graphs saved with them load as Post nodes, but a run from before
	// that kept one in its snapshot still names it, and the palette does not offer them.
	{Type: githubComment, Label: "GitHub Comment", Hidden: true},
	{Type: discordPost, Label: "Post to Discord", Hidden: true},
}

// TypesFor lists the node types a kind's canvas offers.
func TypesFor(kind string) []NodeType {
	base := BaseKind(kind)
	var out []NodeType
	for _, t := range Types {
		if t.AllowedIn(base) && !t.Hidden {
			t.Outputs = Outputs(Node{Type: t.Type})
			out = append(out, t)
		}
	}
	return out
}

// TypeOf looks a node type up.
func TypeOf(typ string) (NodeType, bool) {
	for _, t := range Types {
		if t.Type == typ {
			return t, true
		}
	}
	return NodeType{}, false
}

// ModelDefaults are workflow-level default models inherited by blocks that leave Model unset.
type ModelDefaults struct {
	Agent    ModelRef `json:"agent,omitempty"`
	Super    ModelRef `json:"super,omitempty"`
	Decision ModelRef `json:"decision,omitempty"`
}

// Any reports whether at least one workflow default model is configured.
func (d ModelDefaults) Any() bool { return d.Agent.Set() || d.Super.Set() || d.Decision.Set() }

// Graph is a workflow: its nodes, links, and optional workflow-level model defaults.
type Graph struct {
	Defaults ModelDefaults `json:"defaults,omitempty"`
	Nodes    []Node        `json:"nodes"`
	Links    []Link        `json:"links"`
}

// ResolveAgentModel returns the effective model for an Agent block, falling back to the
// workflow's Super Agent or Default Agent model when the block does not override it.
func (d ModelDefaults) ResolveAgentModel(a AgentSettings) ModelRef {
	if a.Model.Set() {
		return a.Model
	}
	if a.ModelTier == "super" {
		return d.Super
	}
	return d.Agent
}

// ResolveDecisionModel returns the effective model for a Decision or Classify block.
func (d ModelDefaults) ResolveDecisionModel(m ModelRef) ModelRef {
	if m.Set() {
		return m
	}
	return d.Decision
}

// UnmarshalJSON reads a graph, turning nodes of the two posting blocks Post replaced into Post nodes.
func (g *Graph) UnmarshalJSON(b []byte) error {
	type plain Graph // without this method
	if err := json.Unmarshal(b, (*plain)(g)); err != nil {
		return err
	}
	for i, n := range g.Nodes {
		g.Nodes[i] = upgrade(n)
	}
	return nil
}

// Node is one node on the canvas.
type Node struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Name     string          `json:"name,omitempty"` // shown above the node; its type's label when empty
	X        float64         `json:"x"`
	Y        float64         `json:"y"`
	Settings json.RawMessage `json:"settings,omitempty"`
}

// Link joins an output of one node to an input of another.
type Link struct {
	From string `json:"from"`
	Out  string `json:"out"` // the output's name: "out", or a decision's choice
	To   string `json:"to"`
	In   string `json:"in"` // the input's name: "in"
}

// Outputs are the named outputs of a node: a decision has one per choice, every other node "out".
// (A decision's default choices are the same in either kind of workflow.)
func Outputs(n Node) []string {
	if n.Type == Decision {
		if s, err := DecisionSettingsOf(n, PR); err == nil && len(s.Choices) > 0 {
			out := make([]string, len(s.Choices))
			for i, c := range s.Choices {
				out[i] = c.Name
			}
			return out
		}
	}
	switch n.Type {
	case "pr_activity":
		return []string{"out", "code_not_changed"}
	case Condition:
		return []string{"yes", "no"}
	case TestRun:
		return []string{"passed", "failed"}
	case Approval:
		return []string{"approved", "denied", "timed_out"}
	case ExternalReview:
		return []string{"completed", "timed_out"}
	case Loop:
		return []string{"limit"}
	}
	return []string{"out"}
}

// Inputs are the named inputs of a node; an event node has none.
func Inputs(n Node) []string {
	if t, _ := TypeOf(n.Type); t.Event {
		return nil
	}
	return []string{"in"}
}

// DisplayName is what the canvas shows above a node.
func DisplayName(n Node) string {
	if n.Name != "" {
		return n.Name
	}
	t, _ := TypeOf(n.Type)
	return t.Label
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var idRE = regexp.MustCompile(`^[a-z0-9]{1,24}$`)

// MaxNodes caps a workflow's size.
const MaxNodes = 100

// Check confirms a graph is a valid workflow of kind: known node types for the kind, unique ids,
// event settings that check out and step settings that can be read (a step placed but not yet set
// up is allowed; it cannot run), and links without loops between ports the nodes have.
func (g Graph) Check(kind string) error {
	base := BaseKind(kind)
	if base != PR && base != Issue && base != Testing && base != Discord && base != LFA {
		return fmt.Errorf("no workflow kind %q", kind)
	}
	if len(g.Nodes) > MaxNodes {
		return fmt.Errorf("a workflow is limited to %d nodes", MaxNodes)
	}
	byID := map[string]Node{}
	for _, n := range g.Nodes {
		t, ok := TypeOf(n.Type)
		if !ok || !t.AllowedIn(base) {
			return fmt.Errorf("a %s workflow has no node type %q", KindLabel(kind), n.Type)
		}
		if !idRE.MatchString(n.ID) {
			return fmt.Errorf("node id %q is not valid", n.ID)
		}
		if _, dup := byID[n.ID]; dup {
			return fmt.Errorf("two nodes share the id %s", n.ID)
		}
		if len([]rune(n.Name)) > 60 || strings.ContainsAny(n.Name, "\n\r\t") {
			return fmt.Errorf("node names are one line of up to 60 characters")
		}
		if n.X < -1e6 || n.X > 1e6 || n.Y < -1e6 || n.Y > 1e6 {
			return fmt.Errorf("node %s is placed out of range", n.ID)
		}
		if t.Event {
			s, err := EventSettingsOf(n)
			if err != nil {
				return err
			}
			if err := s.Check(n.Type); err != nil {
				return fmt.Errorf("%s: %w", t.Label, err)
			}
		}
		var err error
		switch n.Type {
		case Agent:
			_, err = AgentSettingsOf(n, kind)
		case Decision:
			_, err = DecisionSettingsOf(n, kind)
		case Classify:
			_, err = SettingsOf(n, DefaultClassify(kind))
		case CaseEntry:
			_, err = CaseEntrySettingsOf(n)
		case Post:
			_, err = SettingsOf(n, DefaultPostFor(kind))
		case ApplyLabels:
			_, err = SettingsOf(n, DefaultApplyLabels())
		case Condition:
			_, err = SettingsOf(n, DefaultCondition())
		case TestRun:
			_, err = SettingsOf(n, DefaultTestRun())
		case Approval:
			_, err = SettingsOf(n, DefaultApproval(kind))
		case ExternalReview:
			var er ExternalReviewSettings
			if er, err = SettingsOf(n, DefaultExternalReview(kind)); err == nil && len(n.Settings) > 0 {
				err = er.Check()
			}
		case Loop:
			_, err = SettingsOf(n, DefaultLoop())
		case OpenPR:
			_, err = SettingsOf(n, DefaultOpenPR(kind))
		case ClosePR:
			_, err = SettingsOf(n, DefaultClosePR())
		case MergeQueue:
			_, err = SettingsOf(n, DefaultMergeQueue())
		case ModelOverride:
			var mo ModelOverrideSettings
			if mo, err = SettingsOf(n, DefaultModelOverride()); err == nil {
				err = mo.Check()
			}
		}
		if err != nil {
			return err
		}
		byID[n.ID] = n
	}
	next := map[string][]string{}
	seen := map[Link]bool{}
	for _, l := range g.Links {
		from, okf := byID[l.From]
		to, okt := byID[l.To]
		if !okf || !okt || l.From == l.To {
			return errors.New("a link joins nodes that are not on the canvas")
		}
		if t, _ := TypeOf(to.Type); t.Event {
			return errors.New("an event node starts a workflow; nothing can link into it")
		}
		if !has(Outputs(from), l.Out) || !has(Inputs(to), l.In) {
			return fmt.Errorf("a link uses an output or input that %s or %s does not have", label(from), label(to))
		}
		if seen[l] {
			return errors.New("two links join the same output and input")
		}
		seen[l] = true
		next[l.From] = append(next[l.From], l.To)
	}
	// Any shape but a loop: walk from every node, and fail on reaching a node already on the path.
	const (
		unvisited = iota
		onPath
		done
	)
	mark := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		switch mark[id] {
		case onPath:
			return errors.New("links cannot loop back to an earlier step (not yet supported)")
		case done:
			return nil
		}
		mark[id] = onPath
		for _, n := range next[id] {
			if err := visit(n); err != nil {
				return err
			}
		}
		mark[id] = done
		return nil
	}
	for id := range byID {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

func label(n Node) string {
	if t, ok := TypeOf(n.Type); ok {
		return t.Label
	}
	return n.Type
}

// EventSettings are an event node's settings: when the workflow runs on an item.
type EventSettings struct {
	Mode          string `json:"mode"`           // "summoned": only when summoned; "always": whenever the event happens
	SummonPhrase  string `json:"summon_phrase"`  // a comment containing it summons Autobot
	ReviewRequest bool   `json:"review_request"` // PRs: a review request to the workspace's GitHub user also summons
	// StopTag was the block's own opt-out tag. The workspace has one now (its Settings), which every
	// block uses; the old field stays in saved blocks, unused, and the callers of Decide and Summons
	// put the workspace's in it.
	StopTag     string `json:"stop_tag,omitempty"`
	TrustedOnly bool   `json:"trusted_only"` // honor summons only from the author and collaborators

	// PR Activity only: what activity on an open pull request runs it, and how long to wait for a
	// burst of activity to settle first.
	Activity     []string `json:"activity,omitempty"`
	QuietMinutes int      `json:"quiet_minutes,omitempty"`
	CaseExists   bool     `json:"case_exists,omitempty"` // only for a pull request that already has a case file

	// Pull requests only: which pull requests it handles.
	Branches     string `json:"branches,omitempty"` // target branches, comma separated; "" is the default branch
	Authors      string `json:"authors,omitempty"`  // "all", "skip_bots" or "only_bots"
	SkipMaintain bool   `json:"skip_maintainers,omitempty"`
	MaxLines     int    `json:"max_lines,omitempty"`  // changed lines above which OverLimit applies; 0 is no limit
	OverLimit    string `json:"over_limit,omitempty"` // "skip" or "summoned"
	WaitCI       string `json:"wait_ci,omitempty"`    // "no", "finished" or "passed"

	// Discord Mention only: which channels it listens in, and cooldown between replies.
	Channels        string `json:"channels,omitempty"`         // comma-separated channel names or IDs; "" is any channel the bot can see
	IgnoreChannels  string `json:"ignore_channels,omitempty"`  // comma-separated channel names or IDs to skip
	CooldownSeconds int    `json:"cooldown_seconds,omitempty"` // per-channel cooldown in seconds; 0 is none

	// PR Backlog / Issue Backlog only: idle catch-up on open items with no case file yet.
	BacklogOrder          string `json:"backlog_order,omitempty"`           // "newest", "oldest", or "priority"
	IdleSlots             int    `json:"idle_slots,omitempty"`              // max concurrent runs when idle (1..20)
	IncludeDrafts         bool   `json:"include_drafts,omitempty"`          // PR Backlog only: also catch up draft PRs
	BacklogSkipLabels     string `json:"backlog_skip_labels,omitempty"`     // comma-separated labels to skip in priority backlog (blank = built-in defaults)
	BacklogPriorityLabels string `json:"backlog_priority_labels,omitempty"` // comma-separated priority label order, highest first (blank = built-in defaults)

	// PR Conflict only: fires when an open PR remains CONFLICTING on the same SHA.
	ConflictAfterHours   int    `json:"conflict_after_hours,omitempty"`   // hours conflicted (or since ConflictAfterTag) before firing
	ConflictAfterMinutes int    `json:"conflict_after_minutes,omitempty"` // optional additional minutes conflicted (e.g. 0h + 5m for rapid Discord pings)
	ConflictAfterTag     string `json:"conflict_after_tag,omitempty"`     // optional prior step tag whose timestamp starts the clock
	ConflictMaxPerSweep  int    `json:"conflict_max_per_sweep,omitempty"` // max PRs triggered per sweep (default 5)

	// LFA Kick Off only: optional prompt guide shown in the Kick Off modal.
	KickOffGuide string `json:"kickoff_guide,omitempty"`

	// PR Super Review only: explicit canvas-configured escalation trigger, override model, allowed
	// model list, and GitHub caller permissions.
	SuperModel       ModelRef   `json:"super_model,omitempty"`       // override model; unset inherits workflow's Super Agent default
	AllowedModels    []ModelRef `json:"allowed_models,omitempty"`    // models offered on confirmation / selectable; empty = only the default override model
	AllowAuthor      bool       `json:"allow_author,omitempty"`      // PR initiator may trigger via GitHub comment
	AllowContributor bool       `json:"allow_contributor,omitempty"` // repo contributors (merged PR / CONTRIBUTOR) may trigger
	AllowMaintainer  bool       `json:"allow_maintainer,omitempty"`  // repo maintainers & collaborators may trigger
}

// ConflictDelay returns the total configured delay for a PR Conflict event node.
func (s EventSettings) ConflictDelay() time.Duration {
	return time.Duration(s.ConflictAfterHours)*time.Hour + time.Duration(s.ConflictAfterMinutes)*time.Minute
}

// Activities are the kinds of activity on an open pull request that can run PR Activity, in the
// order its settings list them.
var Activities = []struct{ Key, Label string }{
	{"comments", "New comments"},
	{"pushes", "New pushes (commits)"},
	{"reviews", "Reviews submitted"},
	{"checks", "CI finished"},
	{"edits", "Title or description edited"},
	{"labels", "Labels changed"},
}

// DefaultEvent is a new event node's settings.
func DefaultEvent(typ string) EventSettings {
	t, _ := TypeOf(typ)
	if t.Kind == Discord {
		return EventSettings{CooldownSeconds: 10}
	}
	if t.Kind == LFA {
		return EventSettings{}
	}
	if IsBacklogEvent(typ) {
		s := EventSettings{BacklogOrder: "newest", IdleSlots: 1}
		if typ == PRBacklog {
			s.Authors, s.OverLimit, s.WaitCI = "skip_bots", "skip", "finished"
		}
		return s
	}
	if typ == PRFollowUp || typ == PROwnerDecision || typ == TestRequested || typ == TestRecommended {
		return EventSettings{}
	}
	if typ == PRConflict {
		return EventSettings{
			ConflictAfterHours:  48,
			ConflictMaxPerSweep: 5,
		}
	}
	if typ == PRSuperReview {
		return EventSettings{
			SummonPhrase:     "@autobot",
			AllowAuthor:      true,
			AllowContributor: true,
			AllowMaintainer:  true,
		}
	}
	s := EventSettings{Mode: "always", SummonPhrase: "@autobot review", TrustedOnly: true}
	if t.Kind == Issue {
		s.SummonPhrase = "@autobot"
		return s
	}
	s.ReviewRequest, s.Authors, s.OverLimit, s.WaitCI = true, "skip_bots", "summoned", "finished"
	if typ == "pr_activity" {
		s.Activity, s.QuietMinutes = []string{"comments", "pushes"}, 15
	}
	return s
}

// EventSettingsOf reads an event node's settings, or the defaults when it has none yet.
func EventSettingsOf(n Node) (EventSettings, error) {
	t, _ := TypeOf(n.Type)
	if len(n.Settings) == 0 {
		return DefaultEvent(n.Type), nil
	}
	var s EventSettings
	if err := json.Unmarshal(n.Settings, &s); err != nil {
		return s, fmt.Errorf("%s: unreadable settings", t.Label)
	}
	return s, nil
}

var branchRE = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

// Check confirms the settings are complete and sensible for an event node of type typ.
func (s EventSettings) Check(typ string) error {
	t, _ := TypeOf(typ)
	kind := t.Kind
	if kind == LFA {
		if len(s.KickOffGuide) > 2000 {
			return errors.New("the prompt guide is limited to 2000 characters")
		}
		return nil
	}
	if typ == PRFollowUp || typ == PROwnerDecision || typ == TestRequested || typ == TestRecommended {
		return nil
	}
	if kind == Discord {
		if s.CooldownSeconds < 0 || s.CooldownSeconds > 3600 {
			return errors.New("the cooldown is 0 to 3600 seconds")
		}
		if len(s.Channels) > 500 || len(s.IgnoreChannels) > 500 {
			return errors.New("channel lists are limited to 500 characters")
		}
		return nil
	}
	if IsBacklogEvent(typ) {
		if s.BacklogOrder != "" && s.BacklogOrder != "newest" && s.BacklogOrder != "oldest" && s.BacklogOrder != "priority" {
			return errors.New("choose newest, oldest, or highest priority first")
		}
		if s.IdleSlots < 1 || s.IdleSlots > 20 {
			return errors.New("idle slots must be from 1 to 20")
		}
		if typ == IssueBacklog {
			return nil
		}
		switch {
		case s.Authors != "all" && s.Authors != "skip_bots" && s.Authors != "only_bots":
			return errors.New("choose which authors' pull requests it handles")
		case s.MaxLines < 0 || s.MaxLines > 10_000_000:
			return errors.New("the size limit must be a number of changed lines, or 0 for none")
		case s.OverLimit != "skip" && s.OverLimit != "summoned":
			return errors.New("choose what happens to pull requests over the size limit")
		case s.WaitCI != "no" && s.WaitCI != "finished" && s.WaitCI != "passed":
			return errors.New("choose whether to wait for CI")
		}
		for _, b := range strings.Split(s.Branches, ",") {
			if b = strings.TrimSpace(b); b != "" && !branchRE.MatchString(b) {
				return fmt.Errorf("%q is not a branch name", b)
			}
		}
		return nil
	}
	if typ == PRFollowUp {
		return nil
	}
	if typ == PRConflict {
		if s.ConflictAfterHours < 0 || s.ConflictAfterHours > 24*90 {
			return errors.New("conflict delay must be 0 to 2160 hours")
		}
		if s.ConflictAfterMinutes < 0 || s.ConflictAfterMinutes > 24*60 {
			return errors.New("conflict delay minutes must be 0 to 1440")
		}
		if s.ConflictMaxPerSweep < 0 || s.ConflictMaxPerSweep > 50 {
			return errors.New("max per sweep must be 0 to 50")
		}
		return nil
	}
	if typ == PRSuperReview {
		if strings.TrimSpace(s.SummonPhrase) == "" || len(s.SummonPhrase) > 100 {
			return errors.New("the summon handle must be 1 to 100 characters")
		}
		return nil
	}
	switch {
	case s.Mode != "summoned" && s.Mode != "always":
		return errors.New("choose when it runs: only if summoned, or always")
	case strings.TrimSpace(s.SummonPhrase) == "" || len(s.SummonPhrase) > 100:
		return errors.New("the summon phrase must be 1 to 100 characters")
	}
	if kind == Issue {
		return nil
	}
	if typ == "pr_activity" {
		// Summoned with no activity ticked runs on a summons only; always-run needs something to run on.
		if len(s.Activity) == 0 && s.Mode != "summoned" {
			return errors.New("choose at least one kind of activity")
		}
		for _, a := range s.Activity {
			if !knownActivity(a) {
				return fmt.Errorf("no kind of activity %q", a)
			}
		}
		if s.QuietMinutes < 0 || s.QuietMinutes > 24*60 {
			return errors.New("the quiet period is 0 to 1440 minutes")
		}
	}
	switch {
	case s.Authors != "all" && s.Authors != "skip_bots" && s.Authors != "only_bots":
		return errors.New("choose which authors' pull requests it handles")
	case s.MaxLines < 0 || s.MaxLines > 10_000_000:
		return errors.New("the size limit must be a number of changed lines, or 0 for none")
	case s.OverLimit != "skip" && s.OverLimit != "summoned":
		return errors.New("choose what happens to pull requests over the size limit")
	case s.WaitCI != "no" && s.WaitCI != "finished" && s.WaitCI != "passed":
		return errors.New("choose whether to wait for CI")
	}
	for _, b := range strings.Split(s.Branches, ",") {
		if b = strings.TrimSpace(b); b != "" && !branchRE.MatchString(b) {
			return fmt.Errorf("%q is not a branch name", b)
		}
	}
	return nil
}

func knownActivity(key string) bool {
	for _, a := range Activities {
		if a.Key == key {
			return true
		}
	}
	return false
}

// HasActivity reports whether the settings include a kind of activity, for the settings form.
func (s EventSettings) HasActivity(key string) bool {
	for _, a := range s.Activity {
		if a == key {
			return true
		}
	}
	return false
}

// WithOptOut is the settings with the workspace's opt-out tag, which is what stops a run whatever the
// block saved.
func (s EventSettings) WithOptOut(tag string) EventSettings {
	s.StopTag = strings.TrimSpace(tag)
	return s
}

// Summary is the one line an event node shows on the canvas; its StopTag is the workspace's opt-out tag
// (WithOptOut).
func (s EventSettings) Summary() string {
	parts := []string{"Always runs"}
	if s.Mode == "summoned" {
		parts[0] = "Only if summoned"
	}
	if s.CaseExists {
		parts = append(parts, "with a case file")
	}
	if s.StopTag != "" {
		parts = append(parts, "stops on “"+s.StopTag+"”")
	}
	return strings.Join(parts, " · ")
}

// SummaryFor is the one line an event node shows on the canvas.
func (s EventSettings) SummaryFor(typ string) string {
	if typ == LFAKickOff {
		return "Manual kick off · user prompt"
	}
	if typ == TestRequested {
		return "On-demand · Send to Testing"
	}
	if typ == TestRecommended {
		return "Automatic · when PR review recommends testing"
	}
	if typ == DiscordMention {
		parts := []string{"Any channel"}
		if c := strings.TrimSpace(s.Channels); c != "" {
			parts[0] = "Channels: " + c
		}
		if ig := strings.TrimSpace(s.IgnoreChannels); ig != "" {
			parts = append(parts, "except "+ig)
		}
		if s.CooldownSeconds > 0 {
			parts = append(parts, fmt.Sprintf("%ds cooldown", s.CooldownSeconds))
		}
		return strings.Join(parts, " · ")
	}
	if IsBacklogEvent(typ) {
		order := "newest first"
		switch s.BacklogOrder {
		case "oldest":
			order = "oldest first"
		case "priority":
			order = "highest priority first"
		}
		slots := s.IdleSlots
		if slots < 1 {
			slots = 1
		}
		unit := "slots"
		if slots == 1 {
			unit = "slot"
		}
		parts := []string{"Idle catch-up", order, fmt.Sprintf("%d %s", slots, unit)}
		if typ == PRBacklog && s.IncludeDrafts {
			parts = append(parts, "includes drafts")
		}
		if s.StopTag != "" {
			parts = append(parts, "stops on “"+s.StopTag+"”")
		}
		return strings.Join(parts, " · ")
	}
	if typ == PRFollowUp {
		return "On-demand question from Merge Ready"
	}
	if typ == PROwnerDecision {
		return "Automatic · when an owner decision is recorded"
	}
	if typ == PRConflict {
		h := s.ConflictAfterHours
		m := s.ConflictAfterMinutes
		var when string
		switch {
		case h == 0 && m == 0:
			when = "Immediately on conflict"
		case h == 0 && m > 0:
			when = fmt.Sprintf("After %dm conflicted", m)
		case m == 0 && h >= 24 && h%24 == 0:
			when = fmt.Sprintf("After %dd conflicted", h/24)
		case m == 0:
			when = fmt.Sprintf("After %dh conflicted", h)
		default:
			when = fmt.Sprintf("After %dh %dm conflicted", h, m)
		}
		if strings.TrimSpace(s.ConflictAfterTag) != "" {
			when += " since " + strings.TrimSpace(s.ConflictAfterTag)
		}
		return when
	}
	if typ == PRSuperReview {
		handle := SuperSummonHandle(s.SummonPhrase, "")
		if handle == "" {
			handle = "@autobot"
		}
		parts := []string{handle + " super"}
		if who := s.SuperAudienceLabel(); who != "" {
			parts = append(parts, who)
		} else {
			parts = append(parts, "Autobot users only")
		}
		if len(s.AllowedModels) > 1 {
			parts = append(parts, fmt.Sprintf("%d models", len(s.AllowedModels)))
		} else if len(s.AllowedModels) == 1 {
			parts = append(parts, s.AllowedModels[0].Model)
		} else if s.SuperModel.Set() {
			parts = append(parts, s.SuperModel.Model)
		} else {
			parts = append(parts, "Super Agent")
		}
		return strings.Join(parts, " · ")
	}
	return s.Summary()
}

// SuperAudienceLabel describes who may trigger a PR Super Review on GitHub, or "" if none are enabled.
func (s EventSettings) SuperAudienceLabel() string {
	var who []string
	if s.AllowAuthor {
		who = append(who, "PR authors")
	}
	if s.AllowContributor {
		who = append(who, "contributors")
	}
	if s.AllowMaintainer {
		who = append(who, "maintainers")
	}
	switch len(who) {
	case 0:
		return ""
	case 1:
		return who[0]
	case 2:
		return who[0] + " and " + who[1]
	default:
		return strings.Join(who[:len(who)-1], ", ") + ", and " + who[len(who)-1]
	}
}

// EffectiveSuperModel returns the default override model for a PR Super Review block, falling back
// to the workflow's Super Agent default when the block does not pick a specific model.
func (s EventSettings) EffectiveSuperModel(defs ModelDefaults) ModelRef {
	if s.SuperModel.Set() {
		return s.SuperModel
	}
	return defs.Super
}

// MatchesDiscordChannel reports whether a Discord Mention event node handles messages in a channel
// (matching by channel name, with or without leading #, or by channel ID).
func MatchesDiscordChannel(ev EventSettings, channelName, channelID string) bool {
	inList := func(list string) bool {
		wantName := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(channelName), "#"))
		for _, item := range strings.Split(list, ",") {
			item = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item), "#"))
			if item == "" {
				continue
			}
			if item == channelID || (wantName != "" && item == wantName) {
				return true
			}
		}
		return false
	}
	if strings.TrimSpace(ev.Channels) != "" && !inList(ev.Channels) {
		return false
	}
	if strings.TrimSpace(ev.IgnoreChannels) != "" && inList(ev.IgnoreChannels) {
		return false
	}
	return true
}

// EventFromForm reads an event node's settings from its settings form; all returns every value of
// a field (the activity checklist).
func EventFromForm(typ string, get func(string) string, all func(string) []string) EventSettings {
	t, _ := TypeOf(typ)
	kind := t.Kind
	if kind == LFA {
		return EventSettings{KickOffGuide: strings.TrimSpace(get("kickoff_guide"))}
	}
	if kind == Discord {
		cd, _ := strconv.Atoi(strings.TrimSpace(get("cooldown_seconds")))
		return EventSettings{
			Channels:        strings.TrimSpace(get("channels")),
			IgnoreChannels:  strings.TrimSpace(get("ignore_channels")),
			CooldownSeconds: cd,
		}
	}
	if IsBacklogEvent(typ) {
		slots, _ := strconv.Atoi(strings.TrimSpace(get("idle_slots")))
		order := strings.TrimSpace(get("backlog_order"))
		if order != "oldest" && order != "priority" {
			order = "newest"
		}
		s := EventSettings{
			BacklogOrder:          order,
			IdleSlots:             slots,
			IncludeDrafts:         get("include_drafts") == "on",
			BacklogSkipLabels:     strings.TrimSpace(get("backlog_skip_labels")),
			BacklogPriorityLabels: strings.TrimSpace(get("backlog_priority_labels")),
		}
		if typ == PRBacklog {
			s.Branches = strings.TrimSpace(get("branches"))
			s.Authors = get("authors")
			s.SkipMaintain = get("skip_maintainers") == "on"
			s.MaxLines, _ = strconv.Atoi(strings.TrimSpace(get("max_lines")))
			s.OverLimit = get("over_limit")
			s.WaitCI = get("wait_ci")
		}
		return s
	}
	if typ == PRFollowUp || typ == PROwnerDecision || typ == TestRequested || typ == TestRecommended {
		return EventSettings{}
	}
	if typ == PRConflict {
		h := 0
		if rawH := strings.TrimSpace(get("conflict_after_hours")); rawH != "" {
			if parsed, err := strconv.Atoi(rawH); err == nil {
				h = parsed
			} else {
				h = -1 // trigger validation error instead of silently firing immediately
			}
		}
		m := 0
		if rawM := strings.TrimSpace(get("conflict_after_minutes")); rawM != "" {
			if parsed, err := strconv.Atoi(rawM); err == nil {
				m = parsed
			} else {
				m = -1 // trigger validation error instead of silently firing immediately
			}
		}
		capN, _ := strconv.Atoi(strings.TrimSpace(get("conflict_max_per_sweep")))
		if capN <= 0 {
			capN = 5
		}
		return EventSettings{
			ConflictAfterHours:   h,
			ConflictAfterMinutes: m,
			ConflictAfterTag:     strings.TrimSpace(get("conflict_after_tag")),
			ConflictMaxPerSweep:  capN,
			IncludeDrafts:        get("include_drafts") == "on",
		}
	}
	if typ == PRSuperReview {
		parseRef := func(raw string) ModelRef {
			raw = strings.TrimSpace(raw)
			if raw == "" || raw == "super" {
				return ModelRef{}
			}
			p, m, ok := strings.Cut(raw, ":")
			if !ok || strings.TrimSpace(m) == "" {
				return ModelRef{}
			}
			id, err := strconv.ParseInt(p, 10, 64)
			if err != nil || id < 0 {
				return ModelRef{}
			}
			return ModelRef{Provider: id, Model: m}
		}
		var allowed []ModelRef
		seen := map[ModelRef]bool{}
		for _, raw := range all("allowed_models") {
			ref := parseRef(raw)
			if ref.Set() && !seen[ref] {
				seen[ref] = true
				allowed = append(allowed, ref)
			}
		}
		return EventSettings{
			SummonPhrase:     strings.TrimSpace(get("summon_phrase")),
			SuperModel:       parseRef(get("super_model")),
			AllowedModels:    allowed,
			AllowAuthor:      get("allow_author") == "on",
			AllowContributor: get("allow_contributor") == "on",
			AllowMaintainer:  get("allow_maintainer") == "on",
		}
	}
	s := EventSettings{
		Mode:         get("mode"),
		SummonPhrase: strings.TrimSpace(get("summon_phrase")),
		TrustedOnly:  get("trusted_only") == "on",
	}
	if kind == Issue {
		return s
	}
	s.ReviewRequest = get("review_request") == "on"
	if typ == "pr_activity" {
		s.Activity = all("activity")
		s.QuietMinutes, _ = strconv.Atoi(get("quiet_minutes"))
		s.CaseExists = get("case_exists") == "on"
	}
	s.Branches = strings.TrimSpace(get("branches"))
	s.Authors = get("authors")
	s.SkipMaintain = get("skip_maintainers") == "on"
	s.MaxLines, _ = strconv.Atoi(get("max_lines"))
	s.OverLimit = get("over_limit")
	s.WaitCI = get("wait_ci")
	return s
}
