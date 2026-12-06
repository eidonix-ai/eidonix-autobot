package store

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// DiscordBotRecord is a shared user-owned Discord bot (token sealed to its row ID + Ed25519
// application public key) that the owner can lend to any workspaces they have access to — matching
// the exact ownership and lending model of inference Providers and test Machines.
type DiscordBotRecord struct {
	ID         int64
	OwnerID    int64
	Owner      string
	Name       string
	PublicKey  string
	HasToken   bool
	LoanCount  int
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func sharedDiscordBotLabel(id int64) []byte {
	return []byte("autobot shared discord bot token " + strconv.FormatInt(id, 10))
}

func discordTokenLabel(workspaceID int64) []byte {
	return []byte("autobot discord bot token " + strconv.FormatInt(workspaceID, 10))
}

func discordKey(workspaceID int64, what string) string {
	return "discord/" + strconv.FormatInt(workspaceID, 10) + "/" + what
}

func checkDiscordBotName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsFunc(name, unicode.IsControl) {
		return "", invalid("Give the Discord bot a name of up to 100 characters, such as flare-autobot.")
	}
	return name, nil
}

// CreateDiscordBot creates a new user-owned shared Discord bot with an encrypted token and public key.
func (s *Store) CreateDiscordBot(name, token, publicKey string, owner *User) (*DiscordBotRecord, error) {
	name, err := checkDiscordBotName(name)
	if err != nil {
		return nil, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, invalid("Give the bot's token: the application's Bot page makes one.")
	}
	publicKey = strings.ToLower(strings.TrimSpace(publicKey))
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.Exec(`INSERT INTO discord_bots (owner_id, name, token, public_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		owner.ID, name, []byte{}, publicKey, t, t)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	sealed, err := s.sealWith(sharedDiscordBotLabel(id), token)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE discord_bots SET token = ? WHERE id = ?`, sealed, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.DiscordBotByID(id)
}

// UpdateDiscordBot updates a shared bot's name, public key, and (when non-empty) token.
func (s *Store) UpdateDiscordBot(id int64, name, token, publicKey string) error {
	name, err := checkDiscordBotName(name)
	if err != nil {
		return err
	}
	publicKey = strings.ToLower(strings.TrimSpace(publicKey))
	token = strings.TrimSpace(token)
	t := now()
	if token != "" {
		sealed, err := s.sealWith(sharedDiscordBotLabel(id), token)
		if err != nil {
			return err
		}
		res, err := s.db.Exec(`UPDATE discord_bots SET name = ?, token = ?, public_key = ?, updated_at = ? WHERE id = ?`,
			name, sealed, publicKey, t, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	}
	res, err := s.db.Exec(`UPDATE discord_bots SET name = ?, public_key = ?, updated_at = ? WHERE id = ?`,
		name, publicKey, t, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteDiscordBot deletes a shared bot and automatically unlinks any workspaces it was lent to.
func (s *Store) DeleteDiscordBot(id int64) error {
	res, err := s.db.Exec(`DELETE FROM discord_bots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DiscordBots lists shared Discord bots: for ownerID > 0 only that user's bots, for ownerID == 0 all bots.
func (s *Store) DiscordBots(ownerID int64) ([]*DiscordBotRecord, error) {
	q := `SELECT b.id, b.owner_id, ` + authorName + `, b.name, b.public_key, length(b.token) > 0,
		(SELECT COUNT(*) FROM discord_bot_loans l WHERE l.bot_id = b.id), b.created_at, b.updated_at
		FROM discord_bots b JOIN users u ON u.id = b.owner_id`
	var args []any
	if ownerID > 0 {
		q += ` WHERE b.owner_id = ?`
		args = append(args, ownerID)
	}
	q += ` ORDER BY b.name, b.id`
	rows, err := s.ro().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DiscordBotRecord
	for rows.Next() {
		b, err := scanDiscordBotRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DiscordBotByID returns one shared Discord bot record by ID.
func (s *Store) DiscordBotByID(id int64) (*DiscordBotRecord, error) {
	row := s.ro().QueryRow(`SELECT b.id, b.owner_id, `+authorName+`, b.name, b.public_key, length(b.token) > 0,
		(SELECT COUNT(*) FROM discord_bot_loans l WHERE l.bot_id = b.id), b.created_at, b.updated_at
		FROM discord_bots b JOIN users u ON u.id = b.owner_id WHERE b.id = ?`, id)
	return scanDiscordBotRecord(row)
}

func scanDiscordBotRecord(sc interface{ Scan(...any) error }) (*DiscordBotRecord, error) {
	var b DiscordBotRecord
	var created, updated int64
	err := sc.Scan(&b.ID, &b.OwnerID, &b.Owner, &b.Name, &b.PublicKey, &b.HasToken, &b.LoanCount, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.CreatedAt = time.Unix(created, 0)
	b.UpdatedAt = time.Unix(updated, 0)
	return &b, nil
}

// DiscordBotToken decrypts and returns a shared bot's token and public key by bot ID.
func (s *Store) DiscordBotToken(id int64) (token, publicKey string, err error) {
	var sealed []byte
	err = s.ro().QueryRow(`SELECT token, public_key FROM discord_bots WHERE id = ?`, id).Scan(&sealed, &publicKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	token, err = s.unsealWith(sharedDiscordBotLabel(id), sealed)
	if errors.Is(err, errUnreadable) {
		return "", "", errors.New("the saved bot token cannot be decrypted with the current key; save it again")
	}
	if err != nil {
		return "", "", err
	}
	return token, publicKey, nil
}

// DiscordBotLoans returns the set of workspace IDs currently using shared bot id.
func (s *Store) DiscordBotLoans(botID int64) (map[int64]bool, error) {
	rows, err := s.ro().Query(`SELECT workspace_id FROM discord_bot_loans WHERE bot_id = ?`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var wsID int64
		if err := rows.Scan(&wsID); err != nil {
			return nil, err
		}
		out[wsID] = true
	}
	return out, rows.Err()
}

// WorkspaceDiscordBotRecord returns the shared bot lent to workspaceID (if any).
func (s *Store) WorkspaceDiscordBotRecord(workspaceID int64) (*DiscordBotRecord, error) {
	row := s.ro().QueryRow(`SELECT b.id, b.owner_id, `+authorName+`, b.name, b.public_key, length(b.token) > 0,
		(SELECT COUNT(*) FROM discord_bot_loans l2 WHERE l2.bot_id = b.id), b.created_at, b.updated_at
		FROM discord_bot_loans l
		JOIN discord_bots b ON b.id = l.bot_id
		JOIN users u ON u.id = b.owner_id AND u.disabled = 0
		WHERE l.workspace_id = ? AND (u.is_admin = 1 OR EXISTS (SELECT 1 FROM workspace_members wm
			WHERE wm.workspace_id = l.workspace_id AND wm.user_id = b.owner_id))`, workspaceID)
	return scanDiscordBotRecord(row)
}

// LendDiscordBot sets which workspaces a shared bot is lent to. Only workspaces the actor may open
// are accepted; lending a bot to a workspace replaces any previous bot lent to that workspace.
func (s *Store) LendDiscordBot(b *DiscordBotRecord, workspaceIDs []int64, actor *User) error {
	want := map[int64]bool{}
	for _, id := range workspaceIDs {
		ok, err := s.CanOpen(actor, id)
		if err != nil {
			return err
		}
		if ok {
			want[id] = true
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	old := map[int64]bool{}
	rows, err := tx.Query(`SELECT workspace_id FROM discord_bot_loans WHERE bot_id = ?`, b.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var wsID int64
		if err := rows.Scan(&wsID); err != nil {
			rows.Close()
			return err
		}
		old[wsID] = true
	}
	rows.Close()

	for wsID := range old {
		if !want[wsID] {
			if _, err := tx.Exec(`DELETE FROM discord_bot_loans WHERE bot_id = ? AND workspace_id = ?`, b.ID, wsID); err != nil {
				return err
			}
			_ = addEvent(tx, wsID, actor, "unlinked shared Discord bot "+b.Name)
		}
	}
	for wsID := range want {
		if !old[wsID] {
			if _, err := tx.Exec(`DELETE FROM discord_bot_loans WHERE workspace_id = ?`, wsID); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO discord_bot_loans (bot_id, workspace_id) VALUES (?, ?)`, b.ID, wsID); err != nil {
				return err
			}
			// Clear any legacy per-workspace token keys now that this workspace uses a shared bot.
			_, _ = tx.Exec(`DELETE FROM settings WHERE key IN (?, ?)`, discordKey(wsID, "token"), discordKey(wsID, "public_key"))
			_ = addEvent(tx, wsID, actor, "attached shared Discord bot "+b.Name)
		}
	}
	return tx.Commit()
}

// AttachWorkspaceDiscordBot attaches a single shared bot (or botID == 0 to unlink) to ws.
func (s *Store) AttachWorkspaceDiscordBot(ws *Workspace, botID int64, actor *User) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM discord_bot_loans WHERE workspace_id = ?`, ws.ID); err != nil {
		return err
	}
	if botID == 0 {
		if err := addEvent(tx, ws.ID, actor, "unlinked the shared Discord bot"); err != nil {
			return err
		}
		return tx.Commit()
	}
	var name string
	if err := tx.QueryRow(`SELECT name FROM discord_bots WHERE id = ?`, botID).Scan(&name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.Exec(`INSERT INTO discord_bot_loans (bot_id, workspace_id) VALUES (?, ?)`, botID, ws.ID); err != nil {
		return err
	}
	_, _ = tx.Exec(`DELETE FROM settings WHERE key IN (?, ?)`, discordKey(ws.ID, "token"), discordKey(ws.ID, "public_key"))
	if err := addEvent(tx, ws.ID, actor, "attached shared Discord bot "+name); err != nil {
		return err
	}
	return tx.Commit()
}

// MigrateLegacyDiscordBots promotes any legacy per-workspace Discord bot credentials stored in
// settings (discord/<ws>/token) into shared discord_bots rows (deduplicated by public_key),
// owned by the first admin user, and links those workspaces cleanly. Idempotent.
func (s *Store) MigrateLegacyDiscordBots() (int, error) {
	users, err := s.Users()
	if err != nil {
		return 0, err
	}
	var owner *User
	// Prefer the owner of existing active providers (typically the member managing shared resources)
	// before falling back to the first active admin.
	var provOwnerID int64
	if s.ro().QueryRow(`SELECT p.owner_id FROM providers p JOIN users u ON u.id = p.owner_id WHERE u.disabled = 0 GROUP BY p.owner_id ORDER BY COUNT(*) DESC, p.owner_id ASC LIMIT 1`).Scan(&provOwnerID) == nil && provOwnerID != 0 {
		for i := range users {
			if users[i].ID == provOwnerID && !users[i].Disabled {
				owner = &users[i]
				break
			}
		}
	}
	if owner == nil {
		for i := range users {
			if users[i].IsAdmin && !users[i].Disabled {
				owner = &users[i]
				break
			}
		}
	}
	if owner == nil && len(users) > 0 {
		owner = &users[0]
	}
	if owner == nil {
		return 0, nil
	}
	wss, err := s.AllWorkspaces()
	if err != nil {
		return 0, err
	}
	existing, _ := s.DiscordBots(0)
	byPubKey := map[string]*DiscordBotRecord{}
	for _, b := range existing {
		if b.PublicKey != "" {
			byPubKey[strings.ToLower(b.PublicKey)] = b
		}
	}
	migrated := 0
	for i := range wss {
		ws := &wss[i]
		if _, err := s.WorkspaceDiscordBotRecord(ws.ID); err == nil {
			continue // already linked to a shared bot
		}
		tok, pubKey, err := s.legacyDiscordBot(ws.ID)
		if err != nil || tok == "" {
			continue
		}
		lowKey := strings.ToLower(strings.TrimSpace(pubKey))
		bot := byPubKey[lowKey]
		if bot == nil {
			name := "Discord bot"
			if parts := strings.Split(ws.Name, "/"); len(parts) == 2 && parts[1] != "" {
				name = parts[1] + " bot"
			}
			bot, err = s.CreateDiscordBot(name, tok, pubKey, owner)
			if err != nil {
				continue
			}
			if lowKey != "" {
				byPubKey[lowKey] = bot
			}
		}
		if err := s.AttachWorkspaceDiscordBot(ws, bot.ID, owner); err == nil {
			migrated++
		}
	}
	return migrated, nil
}

// SetDiscordBot saves a legacy per-workspace bot (kept for backwards compatibility with existing
// callers & tests). An empty token keeps the saved one.
func (s *Store) SetDiscordBot(ws *Workspace, token, publicKey string, actor *User) error {
	if token = strings.TrimSpace(token); token != "" {
		sealed, err := s.sealWith(discordTokenLabel(ws.ID), token)
		if err != nil {
			return err
		}
		if err := s.SetSetting(discordKey(ws.ID, "token"), base64.StdEncoding.EncodeToString(sealed)); err != nil {
			return err
		}
	}
	if err := s.SetSetting(discordKey(ws.ID, "public_key"), strings.ToLower(strings.TrimSpace(publicKey))); err != nil {
		return err
	}
	return addEvent(s.db, ws.ID, actor, "set up the Discord bot")
}

func (s *Store) legacyDiscordBot(workspaceID int64) (token, publicKey string, err error) {
	v, err := s.Setting(discordKey(workspaceID, "token"))
	if err != nil {
		return "", "", err
	}
	sealed, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return "", "", err
	}
	token, err = s.unsealWith(discordTokenLabel(workspaceID), sealed)
	if errors.Is(err, errUnreadable) {
		return "", "", errors.New("the saved bot token cannot be decrypted with the current key; save it again")
	}
	if err != nil {
		return "", "", err
	}
	publicKey, _ = s.Setting(discordKey(workspaceID, "public_key"))
	return token, publicKey, nil
}

// DiscordBot returns a workspace's effective bot token and public key: checking any shared bot lent
// to workspaceID first, then falling back to legacy per-workspace settings.
func (s *Store) DiscordBot(workspaceID int64) (token, publicKey string, err error) {
	var botID int64
	var sealed []byte
	qerr := s.ro().QueryRow(`SELECT b.id, b.token, b.public_key
		FROM discord_bot_loans l
		JOIN discord_bots b ON b.id = l.bot_id
		JOIN users u ON u.id = b.owner_id AND u.disabled = 0
		WHERE l.workspace_id = ? AND (u.is_admin = 1 OR EXISTS (SELECT 1 FROM workspace_members wm
			WHERE wm.workspace_id = l.workspace_id AND wm.user_id = b.owner_id))`, workspaceID).Scan(&botID, &sealed, &publicKey)
	if qerr == nil {
		tok, uerr := s.unsealWith(sharedDiscordBotLabel(botID), sealed)
		if errors.Is(uerr, errUnreadable) {
			return "", "", errors.New("the saved bot token cannot be decrypted with the current key; save it again")
		}
		if uerr != nil {
			return "", "", uerr
		}
		return tok, publicKey, nil
	}
	return s.legacyDiscordBot(workspaceID)
}

// RemoveDiscordBot unlinks any shared bot and forgets a workspace's legacy bot, forum, and merge channels.
func (s *Store) RemoveDiscordBot(ws *Workspace, actor *User) error {
	_, _ = s.db.Exec(`DELETE FROM discord_bot_loans WHERE workspace_id = ?`, ws.ID)
	_, err := s.db.Exec(`DELETE FROM settings WHERE key IN (?, ?, ?, ?, ?, ?)`,
		discordKey(ws.ID, "token"), discordKey(ws.ID, "public_key"), discordKey(ws.ID, "forum"),
		discordKey(ws.ID, "merge_channel"), discordKey(ws.ID, "merge_archive"), discordKey(ws.ID, "merge_role"))
	if err != nil {
		return err
	}
	return addEvent(s.db, ws.ID, actor, "removed the Discord bot")
}

// SetDiscordForum sets the forum a workspace's cases are posted in ("" for none), with its name to show.
func (s *Store) SetDiscordForum(ws *Workspace, channel, name string, actor *User) error {
	if err := s.SetSetting(discordKey(ws.ID, "forum"), channel+"\t"+name); err != nil {
		return err
	}
	what := "stopped posting to Discord"
	if channel != "" {
		what = "set the Discord forum to #" + name
	}
	return addEvent(s.db, ws.ID, actor, what)
}

// DiscordForum returns the forum a workspace's cases are posted in, or "" for none.
func (s *Store) DiscordForum(workspaceID int64) (channel, name string) {
	v, err := s.Setting(discordKey(workspaceID, "forum"))
	if err != nil {
		return "", ""
	}
	channel, name, _ = strings.Cut(v, "\t")
	return channel, name
}

// SetDiscordMergeChannel sets the action-only Forum channel where Ready-to-Merge PR posts are
// opened (and auto-archived on merge), plus an optional Discord role ID allowed to click Merge /
// Deep Review buttons ("" = Discord server admins only).
func (s *Store) SetDiscordMergeChannel(ws *Workspace, channel, name, roleID string, actor *User) error {
	if err := s.SetSetting(discordKey(ws.ID, "merge_channel"), strings.TrimSpace(channel)+"\t"+strings.TrimSpace(name)); err != nil {
		return err
	}
	if err := s.SetSetting(discordKey(ws.ID, "merge_role"), strings.TrimSpace(roleID)); err != nil {
		return err
	}
	what := "cleared the Discord action-only merge forum"
	if strings.TrimSpace(channel) != "" {
		what = "set the Discord action-only merge forum to #" + strings.TrimSpace(name)
	}
	return addEvent(s.db, ws.ID, actor, what)
}

// DiscordMergeChannel returns the workspace's action-only merge forum ID, name, and optional maintainer role ID.
func (s *Store) DiscordMergeChannel(workspaceID int64) (channel, name, roleID string) {
	if v, err := s.Setting(discordKey(workspaceID, "merge_channel")); err == nil {
		channel, name, _ = strings.Cut(v, "\t")
	}
	roleID, _ = s.Setting(discordKey(workspaceID, "merge_role"))
	return strings.TrimSpace(channel), strings.TrimSpace(name), strings.TrimSpace(roleID)
}
