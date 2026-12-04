package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiffGraphs(t *testing.T) {
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

	a1 := DefaultAgent(PR)
	a1.Persona = "custom"
	a1.Instruction = "Line one\nOld line two\nLine three"
	a1.Goal = "Done"

	a2 := a1
	a2.Instruction = "Line one\nNew line two\nLine three"

	base := Graph{
		Defaults: ModelDefaults{Agent: ModelRef{Provider: 1, Model: "old-model"}},
		Nodes: []Node{
			{ID: "ev", Type: "pr_ready", X: 0, Y: 0},
			{ID: "rev", Type: Agent, Name: "Review", X: 100, Y: 200, Settings: raw(a1)},
			{ID: "drop", Type: Junction, Name: "Old Junction", X: 200, Y: 200},
		},
		Links: []Link{{From: "ev", Out: "out", To: "rev", In: "in"}},
	}

	// Coordinate-only move has an empty semantic diff.
	moved := Graph{
		Defaults: base.Defaults,
		Nodes: []Node{
			{ID: "ev", Type: "pr_ready", X: 50, Y: 50},
			{ID: "rev", Type: Agent, Name: "Review", X: 999, Y: 999, Settings: raw(a1)},
			{ID: "drop", Type: Junction, Name: "Old Junction", X: 200, Y: 200},
		},
		Links: base.Links,
	}
	if d := DiffGraphs(base, moved, PR); !d.Empty() {
		t.Fatalf("expected empty diff for coordinate move, got %s", d.Markdown())
	}

	// Semantic edits: default model pooled, node modified + renamed, node removed, node added, link added.
	target := Graph{
		Defaults: ModelDefaults{Agent: ModelRef{Provider: 0, Model: "new-model"}},
		Nodes: []Node{
			{ID: "ev", Type: "pr_ready", X: 0, Y: 0},
			{ID: "rev", Type: Agent, Name: "Final Review", X: 100, Y: 200, Settings: raw(a2)},
			{ID: "pst", Type: Post, Name: "Post Review", X: 400, Y: 200, Settings: raw(PostSettings{Message: "{final_review}", GitHub: true, Trial: true})},
		},
		Links: []Link{
			{From: "ev", Out: "out", To: "rev", In: "in"},
			{From: "rev", Out: "out", To: "pst", In: "in"},
		},
	}

	d := DiffGraphs(base, target, PR)
	md := d.Markdown()
	for _, want := range []string{
		"defaults.agent",
		"new-model (Any provider)",
		"Post Review",
		"Old Junction",
		"renamed from Review",
		"-Old line two",
		"+New line two",
		"`rev.out → pst.in`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("diff markdown missing %q:\n%s", want, md)
		}
	}
}
