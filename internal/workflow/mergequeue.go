package workflow

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MergeQueue publishes a PR's review outputs to the Merge Ready dashboard and optionally to a
// Discord channel via the workspace's attached shared Discord bot, binding explicit canvas tags
// instead of relying on hardcoded block names.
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
	DiscordChannel     string `json:"discord_channel,omitempty"`     // optional Discord channel ID from the workspace's attached bot
	MaintainerRoleID   string `json:"maintainer_role_id,omitempty"`  // optional Discord role ID allowed to click card action buttons
	ChatPurgeHours     int    `json:"chat_purge_hours,omitempty"`    // hours after which non-bot chat in text channel is purged (0 = off)
	Trial              bool   `json:"trial"`                         // true: updates web Merge Ready only, does not post/edit Discord
	OutputTo           string `json:"output_to,omitempty"`
}

// DefaultMergeQueue returns sensible defaults for a new Merge Queue block (in trial mode).
func DefaultMergeQueue() MergeQueueSettings {
	return MergeQueueSettings{
		ReviewReport:   "{input.report}",
		ReviewSummary:  "{input.summary}",
		ChatPurgeHours: 24,
		Trial:          true,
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
	if s.ChatPurgeHours < 0 || s.ChatPurgeHours > 24*30 {
		return errors.New("chat purge window must be 0 to 720 hours")
	}
	return nil
}

// MergeQueueFromForm reads a Merge Queue block's settings from its form.
func MergeQueueFromForm(get func(string) string) MergeQueueSettings {
	purge, _ := strconv.Atoi(strings.TrimSpace(get("chat_purge_hours")))
	return MergeQueueSettings{
		ReviewReport:       strings.TrimSpace(get("review_report")),
		ReviewSummary:      strings.TrimSpace(get("review_summary")),
		ValueProp:          strings.TrimSpace(get("value_prop")),
		MergeRisk:          strings.TrimSpace(get("merge_risk")),
		AuthorContext:      strings.TrimSpace(get("author_context")),
		TestRecommendation: strings.TrimSpace(get("test_recommendation")),
		TestReport:         strings.TrimSpace(get("test_report")),
		FollowUp:           strings.TrimSpace(get("follow_up")),
		DiscordChannel:     strings.TrimSpace(get("discord_channel")),
		MaintainerRoleID:   strings.TrimSpace(get("maintainer_role_id")),
		ChatPurgeHours:     purge,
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
	line := "Merge Ready dashboard"
	if s.DiscordChannel != "" {
		line += " + Discord"
	}
	if s.Trial {
		line += " (trial)"
	}
	return line
}
