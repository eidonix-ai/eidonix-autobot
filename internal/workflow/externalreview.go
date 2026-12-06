package workflow

import (
	"fmt"
	"strconv"
	"strings"
)

// ExternalReview queues a review job for a trusted reviewer's local agent client (connected via a
// reviewer-scoped MCP token) and pauses the workflow slot-free until submitted or timed out.
const ExternalReview = "external_review"

// ExternalReviewParts are the sub-tags produced by a completed External Review block.
var ExternalReviewParts = []Tag{
	{"summary", "the short review summary submitted by the external reviewer", true},
	{"report", "the full markdown review report submitted by the external reviewer", true},
	{"model", "the agreed frontier model bound to the reviewer's MCP token", true},
	{"reviewer", "the Discord username bound to the reviewer's MCP token", true},
}

// ExternalReviewSettings configures an External Review canvas block.
type ExternalReviewSettings struct {
	Instruction   string `json:"instruction"`
	Goal          string `json:"goal,omitempty"`
	AllowedModels string `json:"allowed_models,omitempty"` // optional comma-separated allowlist (blank = any reviewer token)
	TimeoutHours  int    `json:"timeout_hours"`
	LeaseMinutes  int    `json:"lease_minutes"`
	NoCaseEntry   bool   `json:"no_case_entry,omitempty"`
	OutputTo      string `json:"output_to,omitempty"`
}

// DefaultExternalReview returns sensible defaults for a new External Review block.
func DefaultExternalReview(kind string) ExternalReviewSettings {
	instr := "Review pull request #{pr:number} ({pr:title}) using the project charter, diff, and case file below.\n\n{case}"
	if BaseKind(kind) == Issue {
		instr = "Review issue #{issue:number} ({issue:title}) using the project charter and case file below.\n\n{case}"
	}
	return ExternalReviewSettings{
		Instruction:  instr,
		Goal:         "Clear verdict (Ready to merge / Changes requested), Blockers, Should-fix, Simplify, and Nits.",
		TimeoutHours: 6,
		LeaseMinutes: 20,
	}
}

// Check validates an External Review block's settings.
func (s ExternalReviewSettings) Check() error {
	if strings.TrimSpace(s.Instruction) == "" {
		return fmt.Errorf("write the review instructions for the external reviewer")
	}
	if len(s.Instruction) > maxTemplate {
		return fmt.Errorf("the review instructions are limited to %d characters", maxTemplate)
	}
	if len(s.Goal) > 1000 {
		return fmt.Errorf("the goal is limited to 1,000 characters")
	}
	if len(s.AllowedModels) > 400 {
		return fmt.Errorf("allowed models is limited to 400 characters")
	}
	if s.TimeoutHours < 1 || s.TimeoutHours > 168 {
		return fmt.Errorf("the timeout must be between 1 and 168 hours (one week)")
	}
	if s.LeaseMinutes < 5 || s.LeaseMinutes > 120 {
		return fmt.Errorf("the claim lease must be between 5 and 120 minutes")
	}
	return nil
}

// ExternalReviewFromForm reads an External Review block's settings from its modal form.
func ExternalReviewFromForm(get func(string) string) ExternalReviewSettings {
	hours, _ := strconv.Atoi(strings.TrimSpace(get("timeout_hours")))
	lease, _ := strconv.Atoi(strings.TrimSpace(get("lease_minutes")))
	return ExternalReviewSettings{
		Instruction:   strings.TrimSpace(get("instruction")),
		Goal:          strings.TrimSpace(get("goal")),
		AllowedModels: strings.TrimSpace(get("allowed_models")),
		TimeoutHours:  hours,
		LeaseMinutes:  lease,
		NoCaseEntry:   get("no_case_entry") == "on",
		OutputTo:      strings.TrimSpace(get("output_to")),
	}
}

// Summary is the one-line summary shown on the canvas card.
func (s ExternalReviewSettings) Summary() string {
	h := s.TimeoutHours
	if h <= 0 {
		h = 6
	}
	if m := strings.TrimSpace(s.AllowedModels); m != "" {
		return fmt.Sprintf("MCP review (%s) · %dh timeout", m, h)
	}
	return fmt.Sprintf("MCP review queue · %dh timeout", h)
}
