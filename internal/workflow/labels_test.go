package workflow

import (
	"slices"
	"strings"
	"testing"
)

func TestParseClassifySpec(t *testing.T) {
	spec := `
# el8-style taxonomy
[Triage | replace=triage:]
? Which primary triage status applies?
triage:review: Needs implementation review.
triage:design-review: Needs maintainer architecture decision.
none: No triage label.

[Type]
bug: Observed behavior violates a contract.
performance: Latency or throughput issue.

[Area]
area:engram: Engram row gathering and disk I/O.
area:kernels
`
	groups, err := ParseClassifySpec(spec)
	if err != nil {
		t.Fatalf("ParseClassifySpec: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("got %d groups, want 3", len(groups))
	}
	if !groups[0].Exclusive || groups[0].ReplacePrefix != "triage:" || len(groups[0].Items) != 3 {
		t.Fatalf("group 0 = %+v", groups[0])
	}
	if groups[0].Items[0].Name != "triage:review" || groups[0].Items[0].Description != "Needs implementation review." {
		t.Fatalf("colon label parsed wrong: %+v", groups[0].Items[0])
	}
	if groups[1].Exclusive || len(groups[1].Items) != 2 {
		t.Fatalf("group 1 = %+v", groups[1])
	}
	if groups[2].Items[1].Name != "area:kernels" || groups[2].Items[1].Description != "" {
		t.Fatalf("group 2 item 1 = %+v", groups[2].Items[1])
	}
}

func TestFormatRepoLabelsSpec(t *testing.T) {
	got := FormatRepoLabelsSpec([]RepoLabelSpec{
		{Name: "bug", Description: "Broken behavior"},
		{Name: "triage:review", Description: "Needs review"},
		{Name: "triage:validation", Description: "Needs validation"},
		{Name: "priority:P1", Description: "Severe bug"},
		{Name: "area:engram", Description: "Engram subsystem"},
	})
	for _, want := range []string{"[Type]", "bug: Broken behavior", "[Triage | replace=triage:]", "triage:review: Needs review", "[Priority | replace=priority:]", "[Area]", "area:engram: Engram subsystem"} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatRepoLabelsSpec missing %q in:\n%s", want, got)
		}
	}
	if _, err := ParseClassifySpec(got); err != nil {
		t.Fatalf("formatted spec failed to parse: %v\n%s", err, got)
	}
}

func TestComputeLabelDiff(t *testing.T) {
	current := []string{"triage:investigate", "area:engram", "maintainer:keep-me", "priority:P2"}
	add := ParseLabelList("triage:review, area:engram, area:kernels, none")
	remove := ParseLabelList("priority:P2, not-present")
	prefixes := ParseLabelList("triage:, priority:")

	toAdd, toRemove := ComputeLabelDiff(current, add, remove, prefixes)
	if !slices.Equal(toAdd, []string{"triage:review", "area:kernels"}) {
		t.Fatalf("toAdd = %v", toAdd)
	}
	if !slices.Equal(toRemove, []string{"priority:P2", "triage:investigate"}) {
		t.Fatalf("toRemove = %v", toRemove)
	}
}
