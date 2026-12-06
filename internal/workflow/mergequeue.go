package workflow

import (
	"errors"
	"fmt"
	"strings"
)

// MergeQueue publishes a PR's structured review, test recommendation, test report, or follow-up
// outputs atomically to the Merge Ready dashboard (pr_queue_state) via explicit canvas bindings.
const MergeQueue = "merge_queue"

// MergeQueueSettings are a Merge Queue output block's settings.
type MergeQueueSettings struct {
	ReviewReport       string `json:"review_report,omitempty"`       // template for the full review report (e.g. {input.report})
	ReviewSummary      string `json:"review_summary,omitempty"`      // template for the concise summary (e.g. {re_review_summary} or {input.summary})
	ValueProp          string `json:"value_prop,omitempty"`          // template for the Value Proposition report (e.g. {value_proposition.report})
	MergeRisk          string `json:"merge_risk,omitempty"`          // template for merge risk level (e.g. {merge_risk})
	AuthorContext      string `json:"author_context,omitempty"`      // template for author context / motivation (e.g. {explore.summary})
	TestRecommendation string `json:"test_recommendation,omitempty"` // optional template for a risk-based test recommendation summary (what to cover, est. time, hardware, expected benefit)
	TestReport         string `json:"test_report,omitempty"`         // optional template for a completed hardware/regression test report (e.g. {test_engineer.report})
	FollowUp           string `json:"follow_up,omitempty"`           // optional template for appending a Frontier Follow-up answer without overwriting the main review (e.g. {input.report})
	Trial              bool   `json:"trial"`                         // true: dry preview without persisting to Merge Ready
	OutputTo           string `json:"output_to,omitempty"`
}

// DefaultMergeQueue returns sensible defaults for a new Merge Queue block (in trial mode).
func DefaultMergeQueue() MergeQueueSettings {
	return MergeQueueSettings{
		ReviewReport:  "{input.report}",
		ReviewSummary: "{input.summary}",
		Trial:         true,
	}
}

// Check confirms a Merge Queue block's settings are sensible.
func (s MergeQueueSettings) Check() error {
	if strings.TrimSpace(s.ReviewReport) == "" &&
		strings.TrimSpace(s.FollowUp) == "" &&
		strings.TrimSpace(s.TestRecommendation) == "" &&
		strings.TrimSpace(s.TestReport) == "" {
		return errors.New("specify a review report, test recommendation, test report, or follow-up template (such as {input.report})")
	}
	for _, f := range []string{s.ReviewReport, s.ReviewSummary, s.ValueProp, s.MergeRisk, s.AuthorContext, s.TestRecommendation, s.TestReport, s.FollowUp} {
		if len(f) > maxTemplate {
			return fmt.Errorf("templates are limited to %d characters", maxTemplate)
		}
	}
	return nil
}

// MergeQueueFromForm reads a Merge Queue block's settings from its form.
func MergeQueueFromForm(get func(string) string) MergeQueueSettings {
	return MergeQueueSettings{
		ReviewReport:       strings.TrimSpace(get("review_report")),
		ReviewSummary:      strings.TrimSpace(get("review_summary")),
		ValueProp:          strings.TrimSpace(get("value_prop")),
		MergeRisk:          strings.TrimSpace(get("merge_risk")),
		AuthorContext:      strings.TrimSpace(get("author_context")),
		TestRecommendation: strings.TrimSpace(get("test_recommendation")),
		TestReport:         strings.TrimSpace(get("test_report")),
		FollowUp:           strings.TrimSpace(get("follow_up")),
		Trial:              get("trial") == "on",
		OutputTo:           get("output_to"),
	}
}

// Summary is the short line shown on the canvas card.
func (s MergeQueueSettings) Summary() string {
	if strings.TrimSpace(s.ReviewReport) == "" {
		switch {
		case strings.TrimSpace(s.FollowUp) != "":
			return "Merge Ready follow-up"
		case strings.TrimSpace(s.TestReport) != "":
			return "Merge Ready test report"
		case strings.TrimSpace(s.TestRecommendation) != "":
			return "Merge Ready test recommendation"
		}
	}
	if s.Trial {
		return "Merge Ready dashboard (trial)"
	}
	return "Merge Ready dashboard"
}
