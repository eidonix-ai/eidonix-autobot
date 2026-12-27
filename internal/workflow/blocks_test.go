package workflow

import (
	"strings"
	"testing"
)

func TestConditionHolds(t *testing.T) {
	f := ItemFacts{Files: []string{"internal/web/server.go", "docs/README.md"}, Lines: 120, Author: "alice", Association: "FIRST_TIME_CONTRIBUTOR",
		Labels: []string{"Kernels"}, Title: "Faster attention", Body: "Uses the new CUDA path.", Tags: map[string]string{"value_decision": "deep review"}}
	cases := []struct {
		s    ConditionSettings
		want bool
	}{
		{ConditionSettings{Match: "all", Files: "*.go"}, true},
		{ConditionSettings{Match: "all", Files: "internal/*"}, true},
		{ConditionSettings{Match: "all", Files: "*.rs"}, false},
		{ConditionSettings{Match: "all", MoreLines: 100}, true},
		{ConditionSettings{Match: "all", MoreLines: 500}, false},
		{ConditionSettings{Match: "all", Author: "first_time"}, true},
		{ConditionSettings{Match: "all", Author: "outside"}, true},
		{ConditionSettings{Match: "all", Author: "member"}, false},
		{ConditionSettings{Match: "all", Author: "bot"}, false},
		{ConditionSettings{Match: "all", Label: "kernels"}, true},
		{ConditionSettings{Match: "all", Contains: "cuda"}, true},
		{ConditionSettings{Match: "all", Tag: "value_decision", TagHas: "DEEP"}, true},
		{ConditionSettings{Match: "all", Files: "*.go", MoreLines: 500}, false},
		{ConditionSettings{Match: "any", Files: "*.go", MoreLines: 500}, true},
	}
	for _, c := range cases {
		got, notes := c.s.Holds(f)
		if got != c.want {
			t.Errorf("%+v: %v, want %v (%s)", c.s, got, c.want, strings.Join(notes, "; "))
		}
	}
	if (ConditionSettings{Match: "all"}).Check(PR) == nil {
		t.Error("a condition with no rules passed")
	}
	if (ConditionSettings{Match: "all", Files: "*.go"}).Check(Issue) == nil {
		t.Error("an issue condition on changed files passed")
	}
}

func TestConditionTagRulesAndRetag(t *testing.T) {
	f := ItemFacts{
		Author:      "lukealonso",
		Association: "CONTRIBUTOR",
		Tags: map[string]string{
			"pr:author":                "lukealonso",
			"value_proposition.report": "Strong fit",
			"decide_value":             "yes\nyes: 99.6%",
			"bypass_low_value_review":  "Approved by luke on Autobot, Dec 27, 2026 1:00 PM ET",
			"empty_tag":                "   ",
		},
	}
	for _, tc := range []struct {
		s    ConditionSettings
		want bool
	}{
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "value_proposition.report", Op: "is_set"}, {Tag: "decide_value", Op: "starts_with", Value: "yes"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "value_proposition.report", Op: "is_set"}, {Tag: "final_review.report", Op: "is_set"}}}, false},
		{ConditionSettings{Match: "any", TagRules: []TagRule{{Tag: "final_review.report", Op: "is_set"}, {Tag: "empty_tag", Op: "is_empty"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "decide_value", Op: "not_contains", Value: "obsolete"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "value_proposition.report", Op: "equals", Value: "strong fit"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "value_proposition.report", Op: "not_equals", Value: "low value"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "pr:author", Op: "in", Value: "@LukeAlonso, yatesdr, voipmonitor"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "pr:author", Op: "in", Value: "yatesdr, voipmonitor"}}}, false},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "pr:author", Op: "not_in", Value: "yatesdr, voipmonitor"}}}, true},
		{ConditionSettings{Match: "all", TagRules: []TagRule{{Tag: "pr:author", Op: "not_in", Value: "lukealonso, yatesdr"}}}, false},
		// Charter exemption condition: matches private-org maintainer via `in` OR prior approved bypass.
		{ConditionSettings{Match: "any", Author: "member", TagRules: []TagRule{
			{Tag: "pr:author", Op: "in", Value: "lukealonso, yatesdr"},
			{Tag: "bypass_low_value_review", Op: "contains", Value: "Approved"},
		}}, true},
	} {
		if err := tc.s.Check(PR); err != nil {
			t.Fatalf("Check(%+v): %v", tc.s, err)
		}
		if got, _ := tc.s.Holds(f); got != tc.want {
			t.Errorf("Holds(%+v) = %v, want %v", tc.s, got, tc.want)
		}
	}
	// External contributor without prior bypass must NOT satisfy charter exemption.
	ext := ItemFacts{Author: "randomdev", Association: "FIRST_TIME_CONTRIBUTOR", Tags: map[string]string{"pr:author": "randomdev"}}
	exemptCond := ConditionSettings{Match: "any", Author: "member", TagRules: []TagRule{
		{Tag: "pr:author", Op: "in", Value: "lukealonso, yatesdr"},
		{Tag: "bypass_low_value_review", Op: "contains", Value: "Approved"},
	}}
	if got, _ := exemptCond.Holds(ext); got {
		t.Fatal("external contributor without prior bypass must not bypass charter gate")
	}
	// External contributor WITH prior approved bypass MUST persist bypass across force-pushes.
	ext.Tags["bypass_low_value_review"] = "Approved by luke on Autobot"
	if got, _ := exemptCond.Holds(ext); !got {
		t.Fatal("external contributor with prior approved bypass must persist bypass on re-runs")
	}

	raw := "value_proposition.report is_set\ndecide_value starts_with yes\n"
	parsed, err := ParseTagRules(raw)
	if err != nil || len(parsed) != 2 || parsed[0].Tag != "value_proposition.report" || parsed[0].Op != "is_set" || parsed[1].Op != "starts_with" || parsed[1].Value != "yes" {
		t.Fatalf("ParseTagRules = %+v, err=%v", parsed, err)
	}
	roundtrip := (ConditionSettings{Match: "all", TagRules: parsed}).TagRulesText()
	if roundtrip != strings.TrimSpace(raw) {
		t.Fatalf("TagRulesText = %q, want %q", roundtrip, strings.TrimSpace(raw))
	}

	// Retag must rewrite dotted references inside TagRules cleanly when a block is renamed.
	n := Node{ID: "c1", Type: Condition, Settings: mustJSON(ConditionSettings{
		Match:    "all",
		TagRules: []TagRule{{Tag: "value_proposition.report", Op: "is_set"}},
	})}
	rn, changed := Retag(n, PR, "value_proposition", "charter_value")
	if !changed {
		t.Fatal("expected Retag to update Condition TagRules")
	}
	got, _ := SettingsOf(rn, DefaultCondition())
	if len(got.TagRules) != 1 || got.TagRules[0].Tag != "charter_value.report" {
		t.Fatalf("retagged rules = %+v", got.TagRules)
	}

	// CheckConditionTagRef allows downstream/prior-run tags and rejects typos/bad parts.
	g := Graph{Nodes: []Node{
		{ID: "ev", Type: "pr_ready"},
		{ID: "c1", Type: Condition, Name: "Skip"},
		{ID: "vp", Type: Agent, Name: "Value Proposition"},
	}, Links: []Link{{From: "ev", Out: "out", To: "c1", In: "in"}, {From: "c1", Out: "no", To: "vp", In: "in"}}}
	if err := g.CheckConditionTagRef(PR, "c1", "value_proposition.report"); err != nil {
		t.Fatalf("downstream prior-run tag rejected: %v", err)
	}
	if err := g.CheckConditionTagRef(PR, "c1", "value_proposition.bogus"); err == nil {
		t.Fatal("invalid part should be rejected")
	}
	if err := g.CheckConditionTagRef(PR, "c1", "nonexistent.report"); err == nil {
		t.Fatal("unknown tag should be rejected")
	}

	// ConditionSettings.Holds resolves derived built-in tags like {pr:link} via Value().
	linkCond := ConditionSettings{
		Match:    "all",
		TagRules: []TagRule{{Tag: "pr:link", Op: "contains", Value: "github.com/o/r/pull/9"}},
	}
	if ok, _ := linkCond.Holds(ItemFacts{Tags: map[string]string{"pr": "https://github.com/o/r/pull/9"}}); !ok {
		t.Fatal("expected ConditionSettings.Holds to evaluate {pr:link} via Value()")
	}

	// ConditionFromForm preserves the user's raw textarea text when ParseTagRules fails.
	badInput := "value_proposition.report"
	formVals := map[string]string{"match": "all", "on_tag_rules": "on", "tag_rules": badInput}
	badCond, perr := ConditionFromForm(func(k string) string { return formVals[k] })
	if perr == nil {
		t.Fatal("expected ParseTagRules error when operator is omitted")
	}
	if !badCond.HasTagRulesUI() || badCond.TagRulesText() != badInput {
		t.Fatalf("expected RawRules preserved on form error; HasTagRulesUI=%v Text=%q", badCond.HasTagRulesUI(), badCond.TagRulesText())
	}
}
