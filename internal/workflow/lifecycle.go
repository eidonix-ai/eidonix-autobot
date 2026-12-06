package workflow

import (
	"errors"
	"fmt"
	"strings"
)

// PR lifecycle & messaging action blocks (canvas-first replacements for hardcoded background loops).
const (
	DiscordDM = "discord_dm"
	ClosePR   = "close_pr"
)

// DiscordDMSettings are a Send Discord DM block's settings. It resolves the item author's linked
// Discord handle and sends them a direct message via the workspace's attached Discord bot.
type DiscordDMSettings struct {
	Message  string `json:"message"`
	Trial    bool   `json:"trial"`
	OutputTo string `json:"output_to,omitempty"`
}

// DefaultDiscordDM returns sensible defaults for a new Send Discord DM block (in trial mode).
func DefaultDiscordDM() DiscordDMSettings {
	return DiscordDMSettings{
		Message: "Heads up on {pr}: {pr:title}",
		Trial:   true,
	}
}

// Check confirms a Send Discord DM block's settings are complete.
func (s DiscordDMSettings) Check() error {
	if strings.TrimSpace(s.Message) == "" {
		return errors.New("write a message to send")
	}
	if len(s.Message) > maxTemplate {
		return fmt.Errorf("the message is limited to %d characters", maxTemplate)
	}
	return nil
}

// DiscordDMFromForm reads a Send Discord DM block's settings from its form.
func DiscordDMFromForm(get func(string) string) DiscordDMSettings {
	return DiscordDMSettings{
		Message:  strings.TrimSpace(get("message")),
		Trial:    get("trial") == "on",
		OutputTo: get("output_to"),
	}
}

// Summary is the short line shown on the canvas card.
func (s DiscordDMSettings) Summary() string {
	if s.Trial {
		return "DM author (trial)"
	}
	return "DM author on Discord"
}

// ClosePRSettings are a Close PR block's settings. When live, it closes the pull request on GitHub,
// optionally posts a closing comment afterward, and removes any active Merge Queue card.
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
