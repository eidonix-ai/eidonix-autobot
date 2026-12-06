package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Post is the block that says something: the same text, as a comment on the item on GitHub and in
// the case's forum post on Discord, whichever are ticked. It is an endpoint, so it keeps no output
// tag.
//
// It replaced two blocks, GitHub Comment and Post to Discord, which are still the types of graphs
// saved before: they load as Post nodes (see Graph.UnmarshalJSON), each with the destination it had.
const (
	Post          = "post"
	githubComment = "github_comment" // the old types
	discordPost   = "discord_post"
)

// PostSettings are a Post node's settings.
type PostSettings struct {
	Message string `json:"message"` // a template
	GitHub  bool   `json:"github"`  // a comment on the item
	// Trial: write what the comment would be into the case file, and post nothing externally.
	Trial   bool `json:"trial"`
	Discord bool `json:"discord"` // post to Discord (channel when DiscordChannel is set, else legacy case forum)
	// DiscordChannel, when set with Discord=true, posts a fire-and-forget message directly into
	// that Discord text channel (e.g. #autobot for @author herding pings), allowing <@userID> pings.
	DiscordChannel string `json:"discord_channel,omitempty"`
	// GroupByAuthor, when set with DiscordChannel, coalesces multiple PRs for the same author
	// triggered by this block within 24 hours into a single Discord message edited in place (so
	// an author with 4 conflicted PRs gets 1 ping with a bullet list instead of 4 separate pings).
	GroupByAuthor bool `json:"group_by_author,omitempty"`
	// Summary: replace the forum post's first message (its summary) instead of adding a message.
	Summary bool `json:"summary"`
	// Once: post at most once per pull request or issue; later runs skip if this block already posted.
	Once bool `json:"once,omitempty"`
}

// DefaultPost is a new Post node's settings: a comment on GitHub, as a trial until someone decides,
// with no text yet.
func DefaultPost() PostSettings { return PostSettings{GitHub: true, Trial: true} }

// DefaultPostFor is a new Post node's settings for a workflow of kind.
func DefaultPostFor(kind string) PostSettings {
	if kind == Discord {
		return PostSettings{Message: "{input.report}", Discord: true}
	}
	return DefaultPost()
}

// Check confirms a Post node's settings are complete.
func (s PostSettings) Check() error {
	switch {
	case strings.TrimSpace(s.Message) == "":
		return errors.New("write the message")
	case len(s.Message) > maxTemplate:
		return fmt.Errorf("the message is limited to %d characters", maxTemplate)
	case !s.GitHub && !s.Discord:
		return errors.New("tick where to post: GitHub, Discord or both")
	}
	return nil
}

// PostFromForm reads a Post node's settings from its form.
func PostFromForm(get func(string) string) PostSettings {
	return PostSettings{
		Message:        strings.TrimSpace(get("message")),
		GitHub:         get("github") == "on",
		Trial:          get("trial") == "on",
		Discord:        get("discord") == "on",
		DiscordChannel: strings.TrimSpace(get("discord_channel")),
		GroupByAuthor:  get("group_by_author") == "on",
		Summary:        get("summary") == "on",
		Once:           get("once") == "on",
	}
}

// PostFromFormFor reads a Post node's settings from its form for a workflow of kind.
func PostFromFormFor(kind string, get func(string) string) PostSettings {
	if kind == Discord {
		return PostSettings{Message: strings.TrimSpace(get("message")), Discord: true, Trial: get("trial") == "on"}
	}
	return PostFromForm(get)
}

// WhereFor says where the node posts for a workflow of kind.
func (s PostSettings) WhereFor(kind string) string {
	if kind == Discord {
		if s.Trial {
			return "Discord reply (trial)"
		}
		return "Discord reply"
	}
	return s.Where()
}

// Where says where the node posts, as its card shows it: "GitHub (trial) · Discord".
func (s PostSettings) Where() string {
	var parts []string
	if s.GitHub {
		if s.Trial {
			parts = append(parts, "GitHub (trial)")
		} else {
			parts = append(parts, "GitHub")
		}
	}
	if s.Discord {
		switch {
		case s.DiscordChannel != "" && s.Trial:
			parts = append(parts, "Discord channel (trial)")
		case s.DiscordChannel != "" && s.GroupByAuthor:
			parts = append(parts, "Discord channel (grouped)")
		case s.DiscordChannel != "":
			parts = append(parts, "Discord channel")
		case s.Summary:
			parts = append(parts, "Discord (summary)")
		default:
			parts = append(parts, "Discord")
		}
	}
	if len(parts) == 0 {
		return "Tick where to post"
	}
	if s.Once {
		parts = append(parts, "once")
	}
	return strings.Join(parts, " · ")
}

// upgrade turns a node of one of the two old posting types into a Post node with the same name and
// settings, each with the destination it had. Any other node is returned as it is.
func upgrade(n Node) Node {
	switch n.Type {
	case githubComment:
		old := struct {
			Message string `json:"message"`
			Trial   bool   `json:"trial"`
		}{"{input.report}", true} // what a block never saved had
		if len(n.Settings) > 0 {
			json.Unmarshal(n.Settings, &old)
		}
		n.Type, n.Name = Post, cmpName(n.Name, "GitHub Comment")
		n.Settings, _ = json.Marshal(PostSettings{Message: old.Message, GitHub: true, Trial: old.Trial})
	case discordPost:
		old := struct {
			Message string `json:"message"`
			Summary bool   `json:"summary"`
		}{Message: "{input.report}"}
		if len(n.Settings) > 0 {
			json.Unmarshal(n.Settings, &old)
		}
		n.Type, n.Name = Post, cmpName(n.Name, "Post to Discord")
		n.Settings, _ = json.Marshal(PostSettings{Message: old.Message, Discord: true, Summary: old.Summary})
	}
	return n
}

// cmpName keeps a node's name, or gives it the old type's label, so a block does not change name when it changes type.
func cmpName(name, old string) string {
	if name != "" {
		return name
	}
	return old
}
