package web

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/store"
)

// bot returns a workspace's Discord bot and its public key, or nil when it has none.
func (s *Server) bot(ws *store.Workspace) (*discord.Bot, string) {
	token, key, err := s.st.DiscordBot(ws.ID)
	if err != nil || token == "" {
		return nil, ""
	}
	return &discord.Bot{Token: token}, key
}

// interactionsPath is where a workspace's bot sends clicks: one address per workspace, so each
// click is checked with that workspace's public key and can answer only its own requests.
func interactionsPath(ws *store.Workspace) string { return "/discord/interactions/" + ws.Name }

func botInteractionsPath(botID int64) string {
	return fmt.Sprintf("/discord/interactions/bot/%d", botID)
}

// discordSettingsFromProbe populates the Settings page's Discord state from the cached parallel probe.
func (s *Server) discordSettingsFromProbe(r *http.Request, ws *store.Workspace, hasBot bool, key string, probe *wsSettingsProbe, data map[string]any) {
	data["ForumID"], data["ForumName"] = s.st.DiscordForum(ws.ID)
	legacyCh, legacyName, legacyRole := s.st.DiscordMergeChannel(ws.ID)
	data["MergeChannelID"], data["MergeChannelName"], data["MergeRoleID"] = legacyCh, legacyName, legacyRole
	mqCh, mqRole, mqPurge, fromCanvas := s.mergeQueueConfig(ws.ID)
	data["MergeFromCanvas"] = fromCanvas
	data["MergeCanvasChannelID"] = mqCh
	data["MergeCanvasRoleID"] = mqRole
	data["MergeCanvasPurgeHours"] = mqPurge
	if fromCanvas {
		data["ActiveMergeChannelID"] = mqCh
	} else {
		data["ActiveMergeChannelID"] = legacyCh
	}
	data["Interactions"] = publicURL(r) + interactionsPath(ws)
	if sb, err := s.st.WorkspaceDiscordBotRecord(ws.ID); err == nil && sb != nil {
		data["SharedBot"] = sb
		data["Interactions"] = publicURL(r) + botInteractionsPath(sb.ID)
	}
	if u := me(r); u != nil {
		if mine, err := s.st.DiscordBots(u.ID); err == nil && len(mine) > 0 {
			data["MyDiscordBots"] = mine
		}
	}
	if !hasBot {
		return
	}
	data["Bot"], data["PublicKey"] = true, key
	if probe == nil {
		return
	}
	if probe.discordErr != "" {
		if _, ok := data["DiscordError"]; !ok {
			data["DiscordError"] = probe.discordErr
		}
	}
	if probe.botName != "" {
		data["BotName"] = probe.botName
		data["Forums"] = probe.forums
		data["MergeChannels"] = probe.mergeChannels
		if fromCanvas && mqCh != "" {
			for _, ch := range probe.mergeChannels {
				if ch.ID == mqCh {
					data["MergeCanvasChannelName"] = "#" + ch.Name + " · " + ch.Server
					break
				}
			}
		}
	}
}

// saveBot sets up a workspace's bot, once Discord accepts its token. Any member may.
func (s *Server) saveBot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	f := r.PostForm
	fail := func(msg string) {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": msg})
	}
	if f.Get("remove") == "on" {
		if err := s.st.RemoveDiscordBot(ws, me(r)); err != nil {
			s.fail(w, err)
			return
		}
		s.invalidateSettingsProbe(ws.ID)
		s.discordHub.Poke()
		http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
		return
	}
	token, key := strings.TrimSpace(f.Get("token")), strings.ToLower(strings.TrimSpace(f.Get("public_key")))
	if k, err := hex.DecodeString(key); err != nil || len(k) != 32 {
		fail("The public key is 64 hexadecimal characters: the application's General Information page shows it.")
		return
	}
	if token == "" {
		if old, _, err := s.st.DiscordBot(ws.ID); err == nil {
			token = old
		}
	}
	if token == "" {
		fail("Give the bot's token: the application's Bot page makes one.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if _, err := (discord.Bot{Token: token}).Me(ctx); err != nil {
		fail("Not saved: " + err.Error() + ".")
		return
	}
	if err := s.st.SetDiscordBot(ws, f.Get("token"), key, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateSettingsProbe(ws.ID)
	s.discordHub.Poke()
	http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
}

// setForum sets the forum a workspace's cases are posted in: one its bot can see.
func (s *Server) setForum(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	id := r.PostForm.Get("forum")
	if id == "" {
		if err := s.st.SetDiscordForum(ws, "", "", me(r)); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
		return
	}
	b, _ := s.bot(ws)
	if b == nil {
		http.Error(w, "This workspace has no Discord bot.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	forums, err := b.Forums(ctx)
	if err != nil {
		s.settingsPage(w, r, http.StatusBadGateway, ws, map[string]any{"DiscordError": "Could not ask Discord for its forums: " + err.Error() + "."})
		return
	}
	for _, f := range forums {
		if f.ID == id {
			if err := s.st.SetDiscordForum(ws, f.ID, f.Name, me(r)); err != nil {
				s.fail(w, err)
				return
			}
			http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
			return
		}
	}
	s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": "Choose a forum the bot can see."})
}

// setMergeChannel sets the action-only channel (regular #text channel or Forum channel) where
// actionable PR cards (Ready to Merge, Pending CI Approval, Needs Rebase) are posted and removed
// automatically as soon as they are addressed.
func (s *Server) setMergeChannel(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PostForm.Get("merge_channel"))
	roleID := strings.TrimSpace(r.PostForm.Get("merge_role"))
	if roleID != "" {
		for _, ch := range roleID {
			if ch < '0' || ch > '9' {
				s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": "Maintainer role ID must be a numeric Discord snowflake (or left blank)."})
				return
			}
		}
	}
	if id == "" {
		if err := s.st.SetDiscordMergeChannel(ws, "", "", roleID, me(r)); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
		return
	}
	b, _ := s.bot(ws)
	if b == nil {
		http.Error(w, "This workspace has no Discord bot.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	texts, forums, cerr := b.Channels(ctx)
	if cerr != nil {
		s.settingsPage(w, r, http.StatusBadGateway, ws, map[string]any{"DiscordError": "Could not ask Discord for its channels: " + cerr.Error() + "."})
		return
	}
	channels := append(texts, forums...)
	for _, ch := range channels {
		if ch.ID == id {
			if err := s.st.SetDiscordMergeChannel(ws, ch.ID, ch.Name, roleID, me(r)); err != nil {
				s.fail(w, err)
				return
			}
			s.rememberMergeChannelType(ch.ID, ch.Forum)
			http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
			return
		}
	}
	s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": "Choose a text or forum channel the bot can see."})
}

// interaction is what a workspace's bot sends when someone clicks one of its buttons. Each one is
// checked to be signed by Discord with that workspace's application's public key; anything else
// is refused.
func (s *Server) interaction(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	ws, err := s.st.Workspace(r.PathValue("owner") + "/" + r.PathValue("repo"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_, key, err := s.st.DiscordBot(ws.ID)
	if err != nil || key == "" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || !discord.Verify(key, r.Header.Get("X-Signature-Ed25519"), r.Header.Get("X-Signature-Timestamp"), body) {
		log.Printf("discord interaction (%s): rejected bad signature (%s)", ws.Name, time.Since(started).Round(time.Millisecond))
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	var in struct {
		Type int `json:"type"`
		Data struct {
			CustomID string `json:"custom_id"`
		} `json:"data"`
	}
	json.Unmarshal(body, &in)
	defer func() {
		if in.Type != 1 {
			log.Printf("discord interaction (%s): type=%d custom_id=%q dur=%s", ws.Name, in.Type, in.Data.CustomID, time.Since(started).Round(time.Millisecond))
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	if in.Type == 1 { // Discord checking the endpoint
		io.WriteString(w, `{"type":1}`)
		return
	}
	s.dispatchVerifiedInteraction(w, ws, in.Type, in.Data.CustomID, body)
}

// botInteraction handles Discord interactions posted to a shared bot's canonical URL
// (/discord/interactions/bot/{id}), verifying against the bot's Ed25519 public key and dispatching
// across any workspace lent to that bot.
func (s *Server) botInteraction(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	botID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || botID <= 0 {
		http.NotFound(w, r)
		return
	}
	rec, err := s.st.DiscordBotByID(botID)
	if err != nil || rec == nil || rec.PublicKey == "" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || !discord.Verify(rec.PublicKey, r.Header.Get("X-Signature-Ed25519"), r.Header.Get("X-Signature-Timestamp"), body) {
		log.Printf("discord bot interaction (bot %d): rejected bad signature (%s)", botID, time.Since(started).Round(time.Millisecond))
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	var in struct {
		Type int `json:"type"`
		Data struct {
			CustomID string `json:"custom_id"`
		} `json:"data"`
	}
	json.Unmarshal(body, &in)
	defer func() {
		if in.Type != 1 {
			log.Printf("discord bot interaction (bot %d): type=%d custom_id=%q dur=%s", botID, in.Type, in.Data.CustomID, time.Since(started).Round(time.Millisecond))
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	if in.Type == 1 {
		io.WriteString(w, `{"type":1}`)
		return
	}
	loans, err := s.st.DiscordBotLoans(botID)
	if err != nil || len(loans) == 0 {
		w.Write(discord.Private("This Discord bot is not lent to any workspace."))
		return
	}
	var anchorWS *store.Workspace
	for wsID := range loans {
		if w, werr := s.st.WorkspaceByID(wsID); werr == nil && w != nil {
			anchorWS = w
			break
		}
	}
	if anchorWS == nil {
		w.Write(discord.Private("This Discord bot is not lent to any active workspace."))
		return
	}
	s.dispatchVerifiedInteraction(w, anchorWS, in.Type, in.Data.CustomID, body)
}

func (s *Server) dispatchVerifiedInteraction(w http.ResponseWriter, ws *store.Workspace, itype int, customID string, body []byte) {
	if itype == 5 && (strings.HasPrefix(customID, "rwm:") || strings.HasPrefix(customID, "frm:")) {
		s.mergeReadyModalSubmit(w, ws, body)
		return
	}
	if strings.HasPrefix(customID, "rw:") || strings.HasPrefix(customID, "fr:") ||
		strings.HasPrefix(customID, "rb:") || strings.HasPrefix(customID, "mr:") || strings.HasPrefix(customID, "sr:") {
		s.mergeReadyClick(w, ws, body)
		return
	}
	s.approvalClick(w, ws, body)
}

// --- Shared user-owned Discord bots (/discord, matching /providers) ---

func (s *Server) discordBotList(w http.ResponseWriter, r *http.Request) {
	s.discordBotsPage(w, r, http.StatusOK, nil)
}

func (s *Server) discordBotsPage(w http.ResponseWriter, r *http.Request, status int, data map[string]any) {
	mine, err := s.st.DiscordBots(me(r).ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	var others []*store.DiscordBotRecord
	if me(r).IsAdmin {
		all, err := s.st.DiscordBots(0)
		if err != nil {
			s.fail(w, err)
			return
		}
		for _, b := range all {
			if b.OwnerID != me(r).ID {
				others = append(others, b)
			}
		}
	}
	if data == nil {
		data = map[string]any{}
	}
	if r.URL.Query().Has("deleted") {
		data["Notice"] = "Discord bot deleted."
	}
	data["Title"], data["Bots"], data["Others"] = "Discord bots", mine, others
	s.render(w, r, status, "discord_bots.html", data)
}

func (s *Server) createDiscordBot(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	fail := func(msg string) {
		fCopy := cloneFormWithout(f, "token")
		s.discordBotsPage(w, r, http.StatusBadRequest, map[string]any{"Error": msg, "Form": fCopy})
	}
	token := strings.TrimSpace(f.Get("token"))
	key := strings.ToLower(strings.TrimSpace(f.Get("public_key")))
	if k, err := hex.DecodeString(key); err != nil || len(k) != 32 {
		fail("The public key is 64 hexadecimal characters: the application's General Information page shows it.")
		return
	}
	if token == "" {
		fail("Give the bot's token: the application's Bot page makes one.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	botMe, err := (discord.Bot{Token: token}).Me(ctx)
	if err != nil {
		fail("Not saved: " + err.Error() + ".")
		return
	}
	name := strings.TrimSpace(f.Get("name"))
	if name == "" {
		name = botMe.Username
	}
	rec, err := s.st.CreateDiscordBot(name, token, key, me(r))
	if msg, ok := inputError(err); ok {
		fail(msg)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/discord/%d?saved=1", rec.ID), http.StatusSeeOther)
}

func cloneFormWithout(f map[string][]string, drop string) map[string][]string {
	out := map[string][]string{}
	for k, v := range f {
		if k == drop {
			continue
		}
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (s *Server) openDiscordBot(w http.ResponseWriter, r *http.Request, ownerOnly bool) (*store.DiscordBotRecord, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return nil, false
	}
	b, err := s.st.DiscordBotByID(id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return nil, false
	}
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	u := me(r)
	if b.OwnerID != u.ID && (ownerOnly || !u.IsAdmin) {
		http.NotFound(w, r)
		return nil, false
	}
	return b, true
}

func (s *Server) showDiscordBot(w http.ResponseWriter, r *http.Request) {
	b, ok := s.openDiscordBot(w, r, false)
	if !ok {
		return
	}
	s.discordBotPage(w, r, http.StatusOK, b, nil)
}

func (s *Server) discordBotPage(w http.ResponseWriter, r *http.Request, status int, b *store.DiscordBotRecord, data map[string]any) {
	loans, err := s.st.DiscordBotLoans(b.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	if r.URL.Query().Has("saved") {
		data["Notice"] = "Saved."
	}
	if tok, _, err := s.st.DiscordBotToken(b.ID); err == nil && tok != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if botMe, merr := (discord.Bot{Token: tok}).Me(ctx); merr == nil && botMe != nil {
			data["BotName"] = botMe.Username
		} else if merr != nil {
			data["BotErr"] = merr.Error() + "."
		}
	}
	data["Title"] = b.Name + " · Discord"
	data["B"] = b
	data["IsOwner"] = b.OwnerID == me(r).ID
	data["Workspaces"] = wss
	data["Loans"] = loans
	data["Interactions"] = publicURL(r) + botInteractionsPath(b.ID)
	s.render(w, r, status, "discord_bot.html", data)
}

func (s *Server) saveSharedDiscordBot(w http.ResponseWriter, r *http.Request) {
	b, ok := s.openDiscordBot(w, r, true)
	if !ok {
		return
	}
	f := r.PostForm
	fail := func(msg string) {
		s.discordBotPage(w, r, http.StatusBadRequest, b, map[string]any{"Error": msg, "Form": cloneFormWithout(f, "token")})
	}
	key := strings.ToLower(strings.TrimSpace(f.Get("public_key")))
	if k, err := hex.DecodeString(key); err != nil || len(k) != 32 {
		fail("The public key is 64 hexadecimal characters: the application's General Information page shows it.")
		return
	}
	token := strings.TrimSpace(f.Get("token"))
	if token != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if _, err := (discord.Bot{Token: token}).Me(ctx); err != nil {
			fail("Not saved: " + err.Error() + ".")
			return
		}
	}
	if err := s.st.UpdateDiscordBot(b.ID, f.Get("name"), token, key); err != nil {
		if msg, ok := inputError(err); ok {
			fail(msg)
			return
		}
		s.fail(w, err)
		return
	}
	if loans, err := s.st.DiscordBotLoans(b.ID); err == nil {
		for wsID := range loans {
			s.invalidateSettingsProbe(wsID)
		}
	}
	s.discordHub.Poke()
	http.Redirect(w, r, fmt.Sprintf("/discord/%d?saved=1", b.ID), http.StatusSeeOther)
}

func (s *Server) lendDiscordBot(w http.ResponseWriter, r *http.Request) {
	b, ok := s.openDiscordBot(w, r, true)
	if !ok {
		return
	}
	oldLoans, _ := s.st.DiscordBotLoans(b.ID)
	var ids []int64
	for _, raw := range r.PostForm["workspace"] {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if err := s.st.LendDiscordBot(b, ids, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	for wsID := range oldLoans {
		s.invalidateSettingsProbe(wsID)
	}
	for _, wsID := range ids {
		s.invalidateSettingsProbe(wsID)
	}
	s.discordHub.Poke()
	http.Redirect(w, r, fmt.Sprintf("/discord/%d?saved=1", b.ID), http.StatusSeeOther)
}

func (s *Server) deleteDiscordBot(w http.ResponseWriter, r *http.Request) {
	b, ok := s.openDiscordBot(w, r, true)
	if !ok {
		return
	}
	loans, _ := s.st.DiscordBotLoans(b.ID)
	if err := s.st.DeleteDiscordBot(b.ID); err != nil {
		s.fail(w, err)
		return
	}
	for wsID := range loans {
		s.invalidateSettingsProbe(wsID)
	}
	s.discordHub.Poke()
	http.Redirect(w, r, "/discord?deleted=1", http.StatusSeeOther)
}

// attachWorkspaceDiscordBot lets a bot owner attach one of their shared Discord bots directly from
// a workspace's Settings -> Discord panel.
func (s *Server) attachWorkspaceDiscordBot(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	botID, err := strconv.ParseInt(strings.TrimSpace(r.PostForm.Get("bot_id")), 10, 64)
	if err != nil || botID <= 0 {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": "Choose a Discord bot to attach."})
		return
	}
	b, err := s.st.DiscordBotByID(botID)
	if err != nil || b.OwnerID != me(r).ID {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"DiscordError": "You can only attach a Discord bot you own."})
		return
	}
	if err := s.st.AttachWorkspaceDiscordBot(ws, b.ID, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateSettingsProbe(ws.ID)
	s.discordHub.Poke()
	http.Redirect(w, r, ws.Path()+"/settings?saved=1#discord", http.StatusSeeOther)
}
