package workflow

import (
	"fmt"
	"strings"
)

// ClosePR closes a pull request on GitHub (with an optional closing comment) from a workflow canvas.
const ClosePR = "close_pr"

// ClosePRSettings are a Close PR block's settings. When live, it closes the pull request on GitHub
// and optionally posts a closing comment afterward.
type ClosePRSettings struct {
	Comment  string `json:"comment,omitempty"`
	Trial    bool   `json:"trial"`
	OutputTo string `json:"output_to,omitempty"`
}

// DefaultClosePR returns sensible defaults for a new Close PR block (in trial mode).
func DefaultClosePR() ClosePRSettings {
	return ClosePRSettings{
		Trial: true,
	}
}

// Check confirms a Close PR block's settings are sensible.
func (s ClosePRSettings) Check() error {
	if len(s.Comment) > maxTemplate {
		return fmt.Errorf("the closing comment is limited to %d characters", maxTemplate)
	}
	return nil
}

// ClosePRFromForm reads a Close PR block's settings from its form.
func ClosePRFromForm(get func(string) string) ClosePRSettings {
	return ClosePRSettings{
		Comment:  strings.TrimSpace(get("comment")),
		Trial:    get("trial") == "on",
		OutputTo: get("output_to"),
	}
}

// Summary is the short line shown on the canvas card.
func (s ClosePRSettings) Summary() string {
	if s.Trial {
		return "Close PR (trial)"
	}
	return "Close PR on GitHub"
}
