package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ContributeInvite is a shareable public invite link that scopes /contribute* pages to a specific
// pre-selected subset of repositories (hiding unrelated repositories hosted on the same instance).
type ContributeInvite struct {
	ID            int64
	Slug          string
	Label         string
	WorkspaceIDs  []int64
	WorkspaceName string
	CreatedBy     int64
	CreatedAt     time.Time
	RevokedAt     time.Time
}

// AllowsWorkspace reports whether wsID is included in this invite's scope.
func (c ContributeInvite) AllowsWorkspace(wsID int64) bool {
	return slices.Contains(c.WorkspaceIDs, wsID)
}

func scanContributeInvite(row scanner) (*ContributeInvite, error) {
	var c ContributeInvite
	var wsIDsRaw string
	var created, revoked int64
	err := row.Scan(&c.ID, &c.Slug, &c.Label, &wsIDsRaw, &c.CreatedBy, &created, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.WorkspaceIDs = parseWorkspaceIDList(wsIDsRaw)
	c.CreatedAt = time.Unix(created, 0)
	if revoked != 0 {
		c.RevokedAt = time.Unix(revoked, 0)
	}
	return &c, nil
}

// CreateContributeInvite creates a shareable repo-scoped invite link for creator.
func (s *Store) CreateContributeInvite(creator *User, label string, wsIDs []int64) (*ContributeInvite, error) {
	if creator == nil {
		return nil, invalid("Sign in to create a contribute link.")
	}
	label = strings.TrimSpace(label)
	if utf8.RuneCountInString(label) > 80 || strings.ContainsFunc(label, unicode.IsControl) {
		return nil, invalid("Label must be at most 80 printable characters.")
	}
	var cleanIDs []int64
	seen := map[int64]bool{}
	for _, id := range wsIDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			cleanIDs = append(cleanIDs, id)
		}
	}
	if len(cleanIDs) == 0 {
		return nil, invalid("Select at least one repository for this shareable link.")
	}

	var slugBuf [12]byte
	if _, err := rand.Read(slugBuf[:]); err != nil {
		return nil, err
	}
	slug := hex.EncodeToString(slugBuf[:])

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	for _, wid := range cleanIDs {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = ?)`, wid).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, invalid("One of the selected workspaces does not exist.")
		}
		if !creator.IsAdmin {
			var member bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id = ? AND user_id = ?)`, wid, creator.ID).Scan(&member); err != nil {
				return nil, err
			}
			if !member {
				return nil, invalid("You do not have access to all selected workspaces.")
			}
		}
	}

	res, err := tx.Exec(`INSERT INTO contribute_invites (slug, label, workspace_ids, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
		slug, label, formatWorkspaceIDList(cleanIDs), creator.ID, now())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	inv, err := scanContributeInvite(tx.QueryRow(`SELECT id, slug, label, workspace_ids, created_by, created_at, revoked_at FROM contribute_invites WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	inv.WorkspaceName = formatWorkspaceNames(inv.WorkspaceIDs, s.workspaceNameMap())
	return inv, nil
}

// ContributeInvites lists active shareable contribute links created by userID (or all if isAdmin).
func (s *Store) ContributeInvites(userID int64, isAdmin bool) ([]ContributeInvite, error) {
	q := `SELECT id, slug, label, workspace_ids, created_by, created_at, revoked_at FROM contribute_invites WHERE revoked_at = 0`
	var args []any
	if !isAdmin {
		q += ` AND created_by = ?`
		args = append(args, userID)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.ro().Query(q, args...)
	if err != nil {
		return nil, err
	}
	var out []ContributeInvite
	for rows.Next() {
		c, err := scanContributeInvite(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, *c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	names := s.workspaceNameMap()
	for i := range out {
		out[i].WorkspaceName = formatWorkspaceNames(out[i].WorkspaceIDs, names)
	}
	return out, nil
}

// LookupContributeInvite resolves an active invite slug.
func (s *Store) LookupContributeInvite(slug string) (*ContributeInvite, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" || len(slug) > 64 {
		return nil, ErrNotFound
	}
	c, err := scanContributeInvite(s.ro().QueryRow(`SELECT id, slug, label, workspace_ids, created_by, created_at, revoked_at FROM contribute_invites WHERE slug = ? AND revoked_at = 0`, slug))
	if err != nil {
		return nil, err
	}
	c.WorkspaceName = formatWorkspaceNames(c.WorkspaceIDs, s.workspaceNameMap())
	return c, nil
}

// RevokeContributeInvite revokes an invite link (owner or admin only).
func (s *Store) RevokeContributeInvite(id int64, actor *User) error {
	if actor == nil {
		return invalid("Sign in to revoke contribute links.")
	}
	q := `UPDATE contribute_invites SET revoked_at = ? WHERE id = ? AND revoked_at = 0`
	args := []any{now(), id}
	if !actor.IsAdmin {
		q += ` AND created_by = ?`
		args = append(args, actor.ID)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
