// Package discord is Autobot's bot on Discord, over Discord's HTTP API: it reads which channels it
// can see, opens a forum post per case, posts and edits messages, and checks the signature on the
// interactions (button clicks) Discord sends to Autobot. Every message it sends mentions no one
// unless a caller names a role, and shows no link previews: what it posts may come from a model,
// and must neither ping people nor make Discord fetch an address a model chose.
package discord

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// API is Discord's HTTP API; tests point it elsewhere.
var API = "https://discord.com/api/v10"

const (
	maxContent     = 2000 // Discord's limit for a message
	preview        = 1500 // what a long message shows before its attachment
	suppressEmbeds = 1 << 2
	isComponentsV2 = 1 << 15 // Discord Components V2 layout flag (Container, Section, TextDisplay, Separator)
	typeForum      = 15
	typeText       = 0
)

var client = &http.Client{Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Bot is the bot, by its token.
type Bot struct{ Token string }

// Error is an answer Discord gave other than success.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("Discord answered %d: %s", e.Status, e.Message) }

// IsOldEditRateLimit reports whether Discord rejected a PATCH because too many messages older than
// 1 hour were edited in this channel. Retrying the same PATCH will keep failing for a long window,
// whereas deleting and reposting affected tail messages succeeds immediately without rate-limit drag.
func (e *Error) IsOldEditRateLimit() bool {
	return e != nil && e.Status == http.StatusTooManyRequests && strings.Contains(strings.ToLower(e.Message), "older than 1 hour")
}

// call sends a request as the bot and decodes the answer into out. A rate limit is waited out,
// twice at most.
func (b Bot) call(ctx context.Context, method, path string, body any, out any) error {
	var payload []byte
	contentType := ""
	switch v := body.(type) {
	case nil:
	case *multipartBody:
		payload, contentType = v.data, v.contentType
	default:
		payload, _ = json.Marshal(v)
		contentType = "application/json"
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, API+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bot "+b.Token)
		req.Header.Set("User-Agent", "DiscordBot (https://github.com/eidonix-ai/autobot, 1)")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("could not reach Discord: %v", unwrap(err))
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && try < 2 {
			var e struct{ Message string }
			_ = json.Unmarshal(data, &e)
			if strings.Contains(strings.ToLower(e.Message), "older than 1 hour") {
				return &Error{resp.StatusCode, e.Message}
			}
			wait, _ := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(min(max(wait, 1), 30) * float64(time.Second))):
			}
			continue
		}
		if resp.StatusCode/100 != 2 {
			var e struct{ Message string }
			json.Unmarshal(data, &e)
			if e.Message == "" {
				e.Message = http.StatusText(resp.StatusCode)
			}
			return &Error{resp.StatusCode, e.Message}
		}
		if out != nil && len(data) > 0 {
			return json.Unmarshal(data, out)
		}
		return nil
	}
}

func unwrap(err error) error {
	for {
		u := errors.Unwrap(err)
		if u == nil {
			return err
		}
		err = u
	}
}

// Me is the bot's own account.
type Me struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// Me checks the token and returns the bot's account.
func (b Bot) Me(ctx context.Context) (*Me, error) {
	var m Me
	if err := b.call(ctx, "GET", "/users/@me", nil, &m); err != nil {
		var de *Error
		if errors.As(err, &de) && de.Status == http.StatusUnauthorized {
			return nil, errors.New("Discord does not accept this bot token")
		}
		return nil, err
	}
	return &m, nil
}

// Channel is a channel the bot can see.
type Channel struct {
	ID, Name, Server, GuildID string
	Forum                     bool
}

// Channels lists both text and forum channels the bot can see in a single guild/channel pass
// (halving Discord API calls and avoiding 429 rate limits on Settings).
func (b Bot) Channels(ctx context.Context) (texts, forums []Channel, err error) {
	var guilds []struct{ ID, Name string }
	if err := b.call(ctx, "GET", "/users/@me/guilds", nil, &guilds); err != nil {
		return nil, nil, err
	}
	for _, g := range guilds {
		var chans []struct {
			ID, Name string
			Type     int
		}
		if err := b.call(ctx, "GET", "/guilds/"+g.ID+"/channels", nil, &chans); err != nil {
			return nil, nil, err
		}
		for _, c := range chans {
			switch c.Type {
			case typeText:
				texts = append(texts, Channel{ID: c.ID, Name: c.Name, Server: g.Name, GuildID: g.ID, Forum: false})
			case typeForum:
				forums = append(forums, Channel{ID: c.ID, Name: c.Name, Server: g.Name, GuildID: g.ID, Forum: true})
			}
		}
	}
	return texts, forums, nil
}

// Forums lists the forum channels of the servers the bot is in, by server then name.
func (b Bot) Forums(ctx context.Context) ([]Channel, error) {
	_, forums, err := b.Channels(ctx)
	return forums, err
}

// TextChannels lists the standard text channels of the servers the bot is in, by server then name.
func (b Bot) TextChannels(ctx context.Context) ([]Channel, error) {
	texts, _, err := b.Channels(ctx)
	return texts, err
}

// Button is a button on a message; its ID comes back in the interaction when someone clicks it,
// or, when URL is set, it opens that address directly (Discord Link button, style 5).
type Button struct {
	ID, Label string
	URL       string // when set, renders as a Link button (style 5)
	Style     int    // 1 blue, 2 grey, 3 green, 4 red, 5 link
	Disabled  bool
}

// Message is what the bot sends: text, perhaps buttons, perhaps a role to ping, or a structured
// Components V2 layout tree (Container, Section, TextDisplay, Separator, ActionRow).
type Message struct {
	Text    string
	Buttons []Button
	// Components, when non-empty, sends a Discord Components V2 payload (flags = IS_COMPONENTS_V2)
	// and omits legacy content/embeds/Buttons.
	Components []any
	Role string // a role id this message may ping; "" pings no one
	// AllowUserMentions, when true, lets explicit <@userID> user mentions notify those users
	// while still strictly blocking @everyone, @here, and role pings.
	AllowUserMentions bool
	// ReplyTo, when set, sends the message as a reply to that message id in the same channel,
	// pinging only the replied-to message's author (never @everyone, roles, or text mentions).
	ReplyTo string
	// Tags, when set on CreatePost, applies those forum tag IDs to the new thread.
	Tags []string
}

// ForumTag is a tag configured on a Discord forum channel.
type ForumTag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ForumTags returns the available tags configured on a forum channel.
func (b Bot) ForumTags(ctx context.Context, forum string) ([]ForumTag, error) {
	var ch struct {
		AvailableTags []ForumTag `json:"available_tags"`
	}
	if err := b.call(ctx, "GET", "/channels/"+forum, nil, &ch); err != nil {
		return nil, err
	}
	return ch.AvailableTags, nil
}

type multipartBody struct {
	data        []byte
	contentType string
}

// body builds a message's request: its text (a long one as its beginning, with the whole text
// attached), buttons, no previews, and mentions limited to the role given (or the replied-to user).
func (m Message) body(extra map[string]any) any {
	allowed := map[string]any{"parse": []string{}}
	if m.AllowUserMentions {
		allowed["parse"] = []string{"users"}
	}
	if m.Role != "" {
		allowed["roles"] = []string{m.Role}
	}
	if m.ReplyTo != "" {
		allowed["replied_user"] = true
	}
	if len(m.Components) > 0 {
		p := map[string]any{"allowed_mentions": allowed, "flags": isComponentsV2, "components": m.Components}
		if m.ReplyTo != "" {
			p["message_reference"] = map[string]any{"message_id": m.ReplyTo, "fail_if_not_exists": false}
		}
		for k, v := range extra {
			p[k] = v
		}
		if msg, ok := p["message"].(map[string]any); ok {
			for _, k := range []string{"allowed_mentions", "flags", "components"} {
				msg[k] = p[k]
				delete(p, k)
			}
		}
		return p
	}
	p := map[string]any{"allowed_mentions": allowed, "flags": suppressEmbeds}
	if m.ReplyTo != "" {
		p["message_reference"] = map[string]any{"message_id": m.ReplyTo, "fail_if_not_exists": false}
	}
	for k, v := range extra {
		p[k] = v
	}
	if len(m.Buttons) > 0 {
		var comps []map[string]any
		for _, b := range m.Buttons {
			if b.URL != "" {
				comps = append(comps, map[string]any{"type": 2, "style": 5, "label": b.Label, "url": b.URL, "disabled": b.Disabled})
			} else {
				comps = append(comps, map[string]any{"type": 2, "style": b.Style, "label": b.Label, "custom_id": b.ID, "disabled": b.Disabled})
			}
		}
		p["components"] = []map[string]any{{"type": 1, "components": comps}}
	} else {
		p["components"] = []any{}
	}
	text := strings.TrimSpace(m.Text)
	if utf8.RuneCountInString(text) <= maxContent {
		setContent(p, text)
		return p
	}
	setContent(p, strings.TrimSpace(string([]rune(text)[:preview]))+"\n\n… the full text is attached.")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pj, _ := json.Marshal(p)
	mw.WriteField("payload_json", string(pj))
	fw, _ := mw.CreateFormFile("files[0]", "autobot.md")
	io.WriteString(fw, text)
	mw.Close()
	return &multipartBody{buf.Bytes(), mw.FormDataContentType()}
}

// setContent puts the text where it belongs: a forum post's first message is inside "message".
func setContent(p map[string]any, text string) {
	if msg, ok := p["message"].(map[string]any); ok {
		for _, k := range []string{"allowed_mentions", "flags", "components"} {
			msg[k] = p[k]
			delete(p, k)
		}
		msg["content"] = text
		return
	}
	p["content"] = text
}

// Posted is a message the bot sent: its channel (a forum post is a channel) and id.
type Posted struct {
	Channel string `json:"channel_id"`
	ID      string `json:"id"`
}

// CreatePost opens a forum post titled title, with m as its first message, and returns that message.
func (b Bot) CreatePost(ctx context.Context, forum, title string, m Message) (*Posted, error) {
	if utf8.RuneCountInString(title) > 100 {
		title = string([]rune(title)[:99]) + "…"
	}
	var thread struct {
		ID      string `json:"id"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	extra := map[string]any{"name": title, "message": map[string]any{}}
	if len(m.Tags) > 0 {
		extra["applied_tags"] = m.Tags
	}
	body := m.body(extra)
	if err := b.call(ctx, "POST", "/channels/"+forum+"/threads", body, &thread); err != nil {
		return nil, err
	}
	return &Posted{Channel: thread.ID, ID: thread.Message.ID}, nil
}

// Send posts m in a channel or forum post.
func (b Bot) Send(ctx context.Context, channel string, m Message) (*Posted, error) {
	var p Posted
	if err := b.call(ctx, "POST", "/channels/"+channel+"/messages", m.body(nil), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Reply sends m in channel as a reply to messageID. It never pings @everyone, roles, or mentions in text.
func (b Bot) Reply(ctx context.Context, channel, messageID string, m Message) (*Posted, error) {
	m.ReplyTo = messageID
	return b.Send(ctx, channel, m)
}

// Delete removes messageID from channel. Treating 404 as nil keeps removal idempotent.
func (b Bot) Delete(ctx context.Context, channel, messageID string) error {
	err := b.call(ctx, "DELETE", "/channels/"+channel+"/messages/"+messageID, nil, nil)
	if err != nil {
		var de *Error
		if errors.As(err, &de) && de.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// EmptyTextChannel deletes messages in a regular text channel so an action-only queue starts clean.
// Fails fast on 403 Missing Permissions so the caller gets an immediate actionable error.
func (b Bot) EmptyTextChannel(ctx context.Context, channelID string) (deleted, failed int, err error) {
	before := ""
	var ids []string
	seen := map[string]bool{}
	for page := 0; page < 20; page++ {
		path := "/channels/" + channelID + "/messages?limit=100"
		if before != "" {
			path += "&before=" + before
		}
		var batch []struct {
			ID     string `json:"id"`
			Pinned bool   `json:"pinned"`
		}
		if err := b.call(ctx, "GET", path, nil, &batch); err != nil {
			return 0, 0, err
		}
		if len(batch) == 0 {
			break
		}
		for _, m := range batch {
			if m.ID != "" && !m.Pinned && !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
		lastID := batch[len(batch)-1].ID
		if len(batch) < 100 || lastID == "" || lastID == before {
			break
		}
		before = lastID
	}
	var firstErr error
	for _, id := range ids {
		if ctx.Err() != nil {
			return deleted, failed, ctx.Err()
		}
		if derr := b.Delete(ctx, channelID, id); derr != nil {
			var de *Error
			if errors.As(derr, &de) && de.Status == http.StatusForbidden {
				return deleted, len(ids) - deleted, fmt.Errorf("Discord refused to delete messages (%s) — grant the bot \"Manage Messages\" permission in this channel and try again", de.Message)
			}
			if firstErr == nil {
				firstErr = derr
			}
			failed++
		} else {
			deleted++
		}
	}
	if deleted == 0 && failed > 0 && firstErr != nil {
		return 0, failed, firstErr
	}
	return deleted, failed, nil
}

// DeleteThread removes a forum thread completely so resolved items leave no clutter in the channel.
// Treating 404 as nil keeps removal idempotent.
func (b Bot) DeleteThread(ctx context.Context, threadID string) error {
	err := b.call(ctx, "DELETE", "/channels/"+threadID, nil, nil)
	if err != nil {
		var de *Error
		if errors.As(err, &de) && de.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// ListForumThreads returns all thread IDs (both active and archived public threads) in forumID.
func (b Bot) ListForumThreads(ctx context.Context, forumID string) ([]string, error) {
	var ch struct {
		GuildID string `json:"guild_id"`
	}
	if err := b.call(ctx, "GET", "/channels/"+forumID, nil, &ch); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if ch.GuildID != "" {
		var active struct {
			Threads []struct {
				ID       string `json:"id"`
				ParentID string `json:"parent_id"`
			} `json:"threads"`
		}
		if err := b.call(ctx, "GET", "/guilds/"+ch.GuildID+"/threads/active", nil, &active); err != nil {
			return nil, err
		}
		for _, t := range active.Threads {
			if t.ParentID == forumID {
				add(t.ID)
			}
		}
	}
	before := ""
	for page := 0; page < 20; page++ {
		path := "/channels/" + forumID + "/threads/archived/public?limit=100"
		if before != "" {
			path += "&before=" + before
		}
		var arch struct {
			Threads []struct {
				ID             string `json:"id"`
				ThreadMetadata struct {
					ArchiveTimestamp string `json:"archive_timestamp"`
				} `json:"thread_metadata"`
			} `json:"threads"`
			HasMore bool `json:"has_more"`
		}
		if err := b.call(ctx, "GET", path, nil, &arch); err != nil {
			// Some guilds/channels may return 403 on archived threads; return what we have if active succeeded.
			var de *Error
			if errors.As(err, &de) && (de.Status == http.StatusForbidden || de.Status == http.StatusNotFound) {
				break
			}
			return ids, err
		}
		if len(arch.Threads) == 0 {
			break
		}
		for _, t := range arch.Threads {
			add(t.ID)
		}
		lastTS := arch.Threads[len(arch.Threads)-1].ThreadMetadata.ArchiveTimestamp
		if !arch.HasMore || lastTS == "" || lastTS == before {
			break
		}
		before = lastTS
	}
	return ids, nil
}

// EmptyForum deletes every thread (active and archived) in forumID so the channel starts clean.
// Fails fast on 403 Missing Permissions so the caller gets an immediate actionable error instead of
// retrying hundreds of threads.
func (b Bot) EmptyForum(ctx context.Context, forumID string) (deleted, failed int, err error) {
	ids, err := b.ListForumThreads(ctx, forumID)
	if err != nil {
		return 0, 0, err
	}
	var firstErr error
	for _, id := range ids {
		if ctx.Err() != nil {
			return deleted, failed, ctx.Err()
		}
		if derr := b.DeleteThread(ctx, id); derr != nil {
			var de *Error
			if errors.As(derr, &de) && de.Status == http.StatusForbidden {
				return deleted, len(ids) - deleted, fmt.Errorf("Discord refused to delete threads (%s) — grant the bot \"Manage Threads\" permission in this forum channel and try again", de.Message)
			}
			if firstErr == nil {
				firstErr = derr
			}
			failed++
		} else {
			deleted++
		}
	}
	if deleted == 0 && failed > 0 && firstErr != nil {
		return 0, failed, firstErr
	}
	return deleted, failed, nil
}

// ArchiveThread updates a forum thread's tags (when non-empty), optionally locks it, and archives it
// so it leaves the active forum post list cleanly.
func (b Bot) ArchiveThread(ctx context.Context, threadID string, tags []string, locked bool) error {
	payload := map[string]any{"archived": true, "locked": locked}
	if len(tags) > 0 {
		payload["applied_tags"] = tags
	}
	return b.call(ctx, "PATCH", "/channels/"+threadID, payload, nil)
}

// UpdateThreadMeta updates an open forum thread's title (clamped to 100 runes) and optional tags
// so status transitions (e.g. Needs CI -> Ready to Merge) update cleanly in the Forum post list.
func (b Bot) UpdateThreadMeta(ctx context.Context, threadID, title string, tags []string) error {
	payload := map[string]any{}
	if title != "" {
		payload["name"] = clampRunes(title, 100)
	}
	if len(tags) > 0 {
		payload["applied_tags"] = tags
	}
	if len(payload) == 0 {
		return nil
	}
	return b.call(ctx, "PATCH", "/channels/"+threadID, payload, nil)
}

// ChatMessage is a message read from a Discord channel, for context around a mention.
type ChatMessage struct {
	ID      string
	Author  string
	Bot     bool
	Content string
}

// ChannelInfo returns a channel's basic metadata (ID, Name, GuildID, and Forum flag).
func (b Bot) ChannelInfo(ctx context.Context, channelID string) (*Channel, error) {
	var c struct {
		ID      string `json:"id"`
		GuildID string `json:"guild_id"`
		Name    string `json:"name"`
		Type    int    `json:"type"`
	}
	if err := b.call(ctx, "GET", "/channels/"+channelID, nil, &c); err != nil {
		return nil, err
	}
	return &Channel{ID: c.ID, Name: c.Name, GuildID: c.GuildID, Forum: c.Type == typeForum}, nil
}

// LookupGuildMemberID searches guildID for a case-insensitive match against username,
// global_name, or server nickname, returning the Discord user ID (or "" if no safe match).
// Pass 1 requires an exact match; Pass 2 accepts an unambiguous word-boundary prefix match on
// server nickname or global_name (e.g. "festr" matching "Festr ᵐƒշ", or "D-Rock" matching
// "D-Rock [LIL]") only when exactly one non-bot member matches.
func (b Bot) LookupGuildMemberID(ctx context.Context, guildID, handle string) (string, error) {
	handle = strings.TrimSpace(strings.TrimPrefix(handle, "@"))
	if guildID == "" || handle == "" {
		return "", nil
	}
	var members []struct {
		Nick string `json:"nick"`
		User struct {
			ID         string `json:"id"`
			Username   string `json:"username"`
			GlobalName string `json:"global_name"`
			Bot        bool   `json:"bot"`
		} `json:"user"`
	}
	path := "/guilds/" + guildID + "/members/search?query=" + url.QueryEscape(handle) + "&limit=10"
	if err := b.call(ctx, "GET", path, nil, &members); err != nil {
		return "", err
	}
	// Pass 1: exact case-insensitive match on username, global_name, or nick.
	for _, m := range members {
		if m.User.ID == "" || m.User.Bot {
			continue
		}
		if strings.EqualFold(m.User.Username, handle) ||
			strings.EqualFold(m.User.GlobalName, handle) ||
			strings.EqualFold(m.Nick, handle) {
			return m.User.ID, nil
		}
	}
	// Pass 2: unambiguous word-boundary prefix match on server nick or global_name
	// (handles display-name flair like "Festr ᵐƒշ" or "D-Rock [LIL]" without matching "luke123").
	lowHandle := strings.ToLower(handle)
	prefixMatch := func(display string) bool {
		low := strings.ToLower(strings.TrimSpace(display))
		if len(low) <= len(lowHandle) || !strings.HasPrefix(low, lowHandle) {
			return false
		}
		r, _ := utf8.DecodeRuneInString(low[len(lowHandle):])
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	var matchedID string
	for _, m := range members {
		if m.User.ID == "" || m.User.Bot {
			continue
		}
		if prefixMatch(m.Nick) || prefixMatch(m.User.GlobalName) {
			if matchedID != "" && matchedID != m.User.ID {
				return "", nil // ambiguous: never risk tagging the wrong user
			}
			matchedID = m.User.ID
		}
	}
	return matchedID, nil
}

// SendDM opens (or reuses) a direct-message channel with userID and posts m to it.
func (b Bot) SendDM(ctx context.Context, userID string, m Message) (*Posted, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("empty Discord user ID")
	}
	var dm struct {
		ID string `json:"id"`
	}
	if err := b.call(ctx, "POST", "/users/@me/channels", map[string]any{"recipient_id": userID}, &dm); err != nil {
		return nil, err
	}
	if dm.ID == "" {
		return nil, errors.New("Discord returned no DM channel ID")
	}
	return b.Send(ctx, dm.ID, m)
}

// BotMessage is a non-pinned message posted by this bot in a text channel.
type BotMessage struct {
	ID        string
	Timestamp time.Time
}

// ListOwnBotMessages returns up to 100 non-pinned messages in channelID authored by botUserID
// (or any bot when botUserID == ""), used to keep an action-only #text channel strictly 1:1
// with desired cards (eliminating orphan/duplicate bot posts).
func (b Bot) ListOwnBotMessages(ctx context.Context, channelID, botUserID string) ([]BotMessage, error) {
	if channelID == "" {
		return nil, nil
	}
	var msgs []struct {
		ID        string    `json:"id"`
		Timestamp time.Time `json:"timestamp"`
		Pinned    bool      `json:"pinned"`
		Author    struct {
			ID  string `json:"id"`
			Bot bool   `json:"bot"`
		} `json:"author"`
	}
	if err := b.call(ctx, "GET", "/channels/"+channelID+"/messages?limit=100", nil, &msgs); err != nil {
		return nil, err
	}
	var out []BotMessage
	for _, m := range msgs {
		if m.ID == "" || m.Pinned || !m.Author.Bot {
			continue
		}
		if botUserID != "" && m.Author.ID != "" && m.Author.ID != botUserID {
			continue
		}
		out = append(out, BotMessage{ID: m.ID, Timestamp: m.Timestamp})
	}
	return out, nil
}

// BulkDelete removes 2..100 recent (<14 day old) messages in a single Discord API call, avoiding
// per-message DELETE rate limits.
func (b Bot) BulkDelete(ctx context.Context, channelID string, ids []string) error {
	if len(ids) < 2 {
		return errors.New("bulk delete requires at least 2 message IDs")
	}
	return b.call(ctx, "POST", "/channels/"+channelID+"/messages/bulk-delete", map[string]any{"messages": ids}, nil)
}

// PurgeHumanMessagesOlderThan deletes non-bot, non-pinned messages in channelID whose timestamp is
// older than maxAge relative to now (defaulting to time.Now()). Passing maxAge <= 0 deletes all
// non-bot, non-pinned messages immediately. Bot cards and pinned notes are never touched.
// Uses Discord's single-call bulk-delete endpoint for recent (<13 day) messages so purging 20-100
// chat messages completes in ~100ms instead of hitting per-message DELETE rate limits.
func (b Bot) PurgeHumanMessagesOlderThan(ctx context.Context, channelID string, maxAge time.Duration, now time.Time) (int, error) {
	if channelID == "" {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	var msgs []struct {
		ID        string    `json:"id"`
		Timestamp time.Time `json:"timestamp"`
		Pinned    bool      `json:"pinned"`
		Author    struct {
			Bot bool `json:"bot"`
		} `json:"author"`
	}
	if err := b.call(ctx, "GET", "/channels/"+channelID+"/messages?limit=100", nil, &msgs); err != nil {
		return 0, err
	}
	cutoff := now.Add(-maxAge)
	bulkCutoff := now.Add(-13 * 24 * time.Hour) // Discord bulk-delete rejects messages >= 14 days old
	var bulkIDs, singleIDs []string
	for _, m := range msgs {
		if m.ID == "" || m.Author.Bot || m.Pinned {
			continue
		}
		if maxAge > 0 && (m.Timestamp.IsZero() || m.Timestamp.After(cutoff)) {
			continue
		}
		if !m.Timestamp.IsZero() && m.Timestamp.After(bulkCutoff) {
			bulkIDs = append(bulkIDs, m.ID)
		} else {
			singleIDs = append(singleIDs, m.ID)
		}
	}
	deleted := 0
	if len(bulkIDs) >= 2 {
		if berr := b.BulkDelete(ctx, channelID, bulkIDs); berr == nil {
			deleted += len(bulkIDs)
		} else {
			var de *Error
			if errors.As(berr, &de) && de.Status == http.StatusForbidden {
				return deleted, berr
			}
			// Fallback to individual deletes if bulk-delete isn't supported or rejects an edge case.
			singleIDs = append(bulkIDs, singleIDs...)
		}
	} else if len(bulkIDs) == 1 {
		singleIDs = append(bulkIDs, singleIDs...)
	}
	for _, id := range singleIDs {
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
		if derr := b.Delete(ctx, channelID, id); derr != nil {
			var de *Error
			if errors.As(derr, &de) && de.Status == http.StatusForbidden {
				return deleted, derr
			}
			continue
		}
		deleted++
	}
	return deleted, nil
}

// RecentMessages reads up to limit messages in channelID before beforeID (oldest first).
func (b Bot) RecentMessages(ctx context.Context, channelID, beforeID string, limit int) ([]ChatMessage, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	path := fmt.Sprintf("/channels/%s/messages?limit=%d", channelID, limit)
	if beforeID != "" {
		path += "&before=" + beforeID
	}
	var raw []struct {
		ID      string `json:"id"`
		Content string `json:"content"`
		Author  struct {
			Username   string `json:"username"`
			GlobalName string `json:"global_name"`
			Bot        bool   `json:"bot"`
		} `json:"author"`
	}
	if err := b.call(ctx, "GET", path, nil, &raw); err != nil {
		return nil, err
	}
	// Discord returns newest first; reverse to chronological order.
	out := make([]ChatMessage, 0, len(raw))
	for i := len(raw) - 1; i >= 0; i-- {
		m := raw[i]
		name := m.Author.GlobalName
		if name == "" {
			name = m.Author.Username
		}
		out = append(out, ChatMessage{ID: m.ID, Author: name, Bot: m.Author.Bot, Content: strings.TrimSpace(m.Content)})
	}
	return out, nil
}

// GatewayURL asks Discord for the WebSocket Gateway URL for this bot.
func (b Bot) GatewayURL(ctx context.Context) (string, error) {
	var g struct {
		URL string `json:"url"`
	}
	if err := b.call(ctx, "GET", "/gateway/bot", nil, &g); err != nil {
		return "", err
	}
	if g.URL == "" {
		return "", errors.New("Discord returned no gateway URL")
	}
	return strings.TrimRight(g.URL, "/") + "/?v=10&encoding=json", nil
}

// Edit replaces one of the bot's messages.
// An edit keeps to one message's length: a summary should.
func (b Bot) Edit(ctx context.Context, channel, message string, m Message) error {
	if t := []rune(strings.TrimSpace(m.Text)); len(t) > maxContent {
		m.Text = string(t[:maxContent-1]) + "…"
	}
	return b.call(ctx, "PATCH", "/channels/"+channel+"/messages/"+message, m.body(nil), nil)
}

// Verify checks that an interaction came from Discord: its Ed25519 signature over the timestamp
// and the body, with the application's public key (hex, from the Developer Portal).
func Verify(publicKey, signature, timestamp string, body []byte) bool {
	key, err := hex.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(key, append([]byte(timestamp), body...), sig)
}

// Update is the answer to a click that replaces the clicked message with m.
func Update(m Message) []byte {
	b, _ := json.Marshal(map[string]any{"type": 7, "data": m.body(nil)})
	return b
}

// Private is the answer to a click that only the clicker sees.
func Private(text string) []byte {
	b, _ := json.Marshal(map[string]any{"type": 4, "data": map[string]any{"content": text, "flags": 64, "allowed_mentions": map[string]any{"parse": []string{}}}})
	return b
}

func clampRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxLen {
		return string(r)
	}
	if maxLen <= 1 {
		return string(r[:maxLen])
	}
	return string(r[:maxLen-1]) + "…"
}

// Modal returns a Discord Interaction Response Type 9 (MODAL) containing a single multi-line
// paragraph text input (custom_id=inputID). Lengths are clamped to Discord's strict modal limits.
func Modal(customID, title, inputID, label, placeholder string, required bool) []byte {
	input := map[string]any{
		"type":       4, // Text Input
		"custom_id":  inputID,
		"label":      clampRunes(label, 45),
		"style":      2, // Paragraph
		"required":   required,
		"max_length": 1000,
	}
	if placeholder != "" {
		input["placeholder"] = clampRunes(placeholder, 100)
	}
	b, _ := json.Marshal(map[string]any{
		"type": 9, // MODAL
		"data": map[string]any{
			"custom_id": customID,
			"title":     clampRunes(title, 45),
			"components": []map[string]any{
				{
					"type":       1, // Action Row
					"components": []map[string]any{input},
				},
			},
		},
	})
	return b
}
