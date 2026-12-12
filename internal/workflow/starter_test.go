package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStarterGraphsValid(t *testing.T) {
	defs := ModelDefaults{
		Agent:    ModelRef{Provider: 1, Model: "default-agent"},
		Super:    ModelRef{Provider: 2, Model: "super-agent"},
		Decision: ModelRef{Provider: 1, Model: "decision-model"},
	}

	for _, kind := range []string{PR, Issue, Testing} {
		t.Run(kind, func(t *testing.T) {
			raw := StarterGraph(kind, "org/sample-repo", "my-bot")
			if raw == "" {
				t.Fatalf("StarterGraph(%q) returned empty string", kind)
			}
			var g Graph
			if err := json.Unmarshal([]byte(raw), &g); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if err := g.Check(kind); err != nil {
				t.Fatalf("graph.Check: %v", err)
			}
			if kind != Testing && !strings.Contains(raw, "@my-bot") {
				t.Errorf("expected custom summon handle @my-bot in starter graph")
			}
			for _, n := range g.Nodes {
				switch n.Type {
				case Agent:
					s, err := AgentSettingsOf(n, kind)
					if err != nil {
						t.Fatalf("node %s agent parse: %v", n.ID, err)
					}
					if s.Persona != "gather_information" {
						if err := s.WithDefaults(defs).Check(kind); err != nil {
							t.Fatalf("node %s agent check: %v", n.ID, err)
						}
					}
					if len(s.Machines) > 0 {
						t.Fatalf("starter node %s references machines %v", n.ID, s.Machines)
					}
					if err := g.CheckNodeTemplates(kind, n.ID, s.Instruction, s.Goal, s.FollowUp); err != nil {
						t.Fatalf("node %s templates: %v", n.ID, err)
					}
				case Decision:
					s, err := SettingsOf(n, DefaultDecision(kind))
					if err != nil {
						t.Fatalf("node %s decision parse: %v", n.ID, err)
					}
					if err := s.WithDefaults(defs).Check(kind); err != nil {
						t.Fatalf("node %s decision check: %v", n.ID, err)
					}
					if err := g.CheckNodeTemplates(kind, n.ID, s.Question, s.Context); err != nil {
						t.Fatalf("node %s templates: %v", n.ID, err)
					}
				case Classify:
					s, err := SettingsOf(n, DefaultClassify(kind))
					if err != nil {
						t.Fatalf("node %s classify parse: %v", n.ID, err)
					}
					if err := s.WithDefaults(defs).Check(); err != nil {
						t.Fatalf("node %s classify check: %v", n.ID, err)
					}
					if err := g.CheckNodeTemplates(kind, n.ID, s.Context); err != nil {
						t.Fatalf("node %s templates: %v", n.ID, err)
					}
				case ApplyLabels:
					s, err := SettingsOf(n, DefaultApplyLabels())
					if err != nil || s.Check() != nil {
						t.Fatalf("node %s apply_labels: %v", n.ID, err)
					}
					if !s.Trial {
						t.Errorf("starter apply_labels node %s should default to trial=true", n.ID)
					}
				case Post:
					s, err := SettingsOf(n, DefaultPostFor(kind))
					if err != nil {
						t.Fatalf("node %s post parse: %v", n.ID, err)
					}
					if err := s.Check(); err != nil {
						t.Fatalf("node %s post check: %v", n.ID, err)
					}
					if !s.Trial {
						t.Errorf("starter post node %s should default to trial=true", n.ID)
					}
					if s.Discord {
						t.Errorf("starter post node %s should not require Discord", n.ID)
					}
					if err := g.CheckNodeTemplates(kind, n.ID, s.Message); err != nil {
						t.Fatalf("node %s templates: %v", n.ID, err)
					}
				case Condition:
					s, err := SettingsOf(n, DefaultCondition())
					if err != nil {
						t.Fatalf("node %s condition parse: %v", n.ID, err)
					}
					if err := s.Check(kind); err != nil {
						t.Fatalf("node %s condition check: %v", n.ID, err)
					}
					for _, r := range s.EffectiveTagRules() {
						if err := g.CheckConditionTagRef(kind, n.ID, r.Tag); err != nil {
							t.Fatalf("node %s condition tag %q: %v", n.ID, r.Tag, err)
						}
					}
				case MergeQueue:
					s, err := SettingsOf(n, DefaultMergeQueue())
					if err != nil {
						t.Fatalf("node %s merge_queue parse: %v", n.ID, err)
					}
					if err := s.Check(); err != nil {
						t.Fatalf("node %s merge_queue check: %v", n.ID, err)
					}
					if !s.Trial {
						t.Errorf("starter merge_queue node %s should default to trial=true", n.ID)
					}
					if err := g.CheckNodeTemplates(kind, n.ID, s.ReviewReport, s.ReviewSummary, s.ValueProp, s.MergeRisk, s.AuthorContext, s.TestReport); err != nil {
						t.Fatalf("node %s templates: %v", n.ID, err)
					}
				case ModelOverride:
					s, err := SettingsOf(n, DefaultModelOverride())
					if err != nil || s.Check() != nil {
						t.Fatalf("node %s model_override: %v", n.ID, err)
					}
				}
			}
		})
	}

	if got := StarterGraph(Discord, "org/repo", ""); got != "" {
		t.Errorf("expected empty starter for Discord, got %d bytes", len(got))
	}
}
