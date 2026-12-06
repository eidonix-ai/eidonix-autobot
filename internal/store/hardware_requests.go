package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// HardwareRequest is a self-service test machine donation submitted via /contribute/hardware.
// Its generated abm_ connector token stays inert until a workspace maintainer approves it, at
// which point the exact token hash is moved into machines so the donor's already-configured
// Docker connector starts checking in automatically.
type HardwareRequest struct {
	ID            int64
	WorkspaceID   int64
	WorkspaceName string
	DonorDiscord  string
	Name          string
	TokenPrefix   string
	Notes         string
	Status        string // pending, approved, rejected
	CreatedAt     time.Time
	DecidedBy     int64
	DecidedAt     time.Time
	MachineID     int64
}

const hardwareRequestSelect = `SELECT h.id, h.workspace_id, COALESCE(w.name, ''), h.donor_discord, h.name,
	h.token_prefix, h.notes, h.status, h.created_at, COALESCE(h.decided_by, 0), h.decided_at, h.machine_id
	FROM hardware_requests h LEFT JOIN workspaces w ON w.id = h.workspace_id`

func scanHardwareRequest(row scanner) (*HardwareRequest, error) {
	var r HardwareRequest
	var created, decided int64
	err := row.Scan(
		&r.ID, &r.WorkspaceID, &r.WorkspaceName, &r.DonorDiscord, &r.Name,
		&r.TokenPrefix, &r.Notes, &r.Status, &created, &r.DecidedBy, &decided, &r.MachineID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt = time.Unix(created, 0)
	if decided != 0 {
		r.DecidedAt = time.Unix(decided, 0)
	}
	return &r, nil
}

// CreateHardwareRequest generates a pending abm_ machine token (returned once) and queues the
// machine donation for workspace maintainer approval.
func (s *Store) CreateHardwareRequest(wsID int64, discord, name, notes string) (*HardwareRequest, string, error) {
	if wsID <= 0 {
		return nil, "", invalid("Choose the repository this test machine will serve.")
	}
	discord = strings.TrimPrefix(strings.TrimSpace(discord), "@")
	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, unicode.IsControl) {
		return nil, "", invalid("Enter your Discord username (1–64 characters).")
	}
	name = strings.TrimSpace(name)
	if !machineNameRE.MatchString(name) {
		return nil, "", invalid("Name the machine with 1 to 64 letters, digits, dots, dashes or underscores (e.g. lab-rtx6000-1).")
	}
	notes = strings.TrimSpace(notes)
	if utf8.RuneCountInString(notes) > 400 || strings.ContainsFunc(notes, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
		return nil, "", invalid("Hardware notes must be at most 400 characters.")
	}

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, "", err
	}
	rawToken := "abm_" + hex.EncodeToString(b)
	tokHash := hashToken64(rawToken)
	tokPrefix := rawToken[:12]

	res, err := s.db.Exec(`INSERT INTO hardware_requests
		(workspace_id, donor_discord, name, token_hash, token_prefix, notes, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`,
		wsID, discord, name, tokHash, tokPrefix, notes, now())
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	req, err := scanHardwareRequest(s.ro().QueryRow(hardwareRequestSelect+` WHERE h.id = ?`, id))
	if err != nil {
		return nil, "", err
	}
	return req, rawToken, nil
}

// PendingHardwareRequests lists pending test machine donations visible to a maintainer.
func (s *Store) PendingHardwareRequests(allowedWSIDs []int64, isAdmin bool) ([]HardwareRequest, error) {
	rows, err := s.ro().Query(hardwareRequestSelect + ` WHERE h.status = 'pending' ORDER BY h.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allowed := map[int64]bool{}
	for _, id := range allowedWSIDs {
		allowed[id] = true
	}
	var out []HardwareRequest
	for rows.Next() {
		r, err := scanHardwareRequest(rows)
		if err != nil {
			return nil, err
		}
		if !isAdmin && !allowed[r.WorkspaceID] {
			continue
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// IsPendingHardwareToken reports whether token matches a still-pending public hardware donation.
func (s *Store) IsPendingHardwareToken(token string) bool {
	if !strings.HasPrefix(token, "abm_") {
		return false
	}
	var n int
	_ = s.ro().QueryRow(`SELECT count(*) FROM hardware_requests WHERE token_hash = ? AND status = 'pending'`, hashToken64(token)).Scan(&n)
	return n > 0
}

// ApproveHardwareRequest atomically promotes a pending hardware request into an active machine
// row with the exact same connector token hash, so the donor's connector begins checking in
// automatically with zero extra steps.
func (s *Store) ApproveHardwareRequest(id int64, approver *User, wsID int64) (*Machine, error) {
	if approver == nil {
		return nil, invalid("Maintainer account required.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var reqWS int64
	var discord, name, tokHash, notes, status string
	err = tx.QueryRow(`SELECT workspace_id, donor_discord, name, token_hash, notes, status FROM hardware_requests WHERE id = ?`, id).
		Scan(&reqWS, &discord, &name, &tokHash, &notes, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("This hardware donation request has already been %s.", status)
	}
	if wsID <= 0 {
		wsID = reqWS
	}
	if !approver.IsAdmin {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wsID, approver.ID).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, invalid("You are not a member of that workspace.")
		}
	}

	// Ensure unique active machine name in target workspace.
	machName := name
	var taken bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM machines WHERE workspace_id = ? AND name = ? AND revoked = 0)`, wsID, machName).Scan(&taken); err != nil {
		return nil, err
	}
	if taken {
		machName = fmt.Sprintf("%s-%d", name, id)
		if len(machName) > 64 {
			machName = fmt.Sprintf("donor-%d", id)
		}
	}

	fullNotes := strings.TrimSpace(notes)
	donorTag := "Donor: @" + discord
	if fullNotes == "" {
		fullNotes = donorTag
	} else if !strings.Contains(strings.ToLower(fullNotes), strings.ToLower(discord)) {
		fullNotes = donorTag + " — " + fullNotes
	}

	ts := now()
	res, err := tx.Exec(`INSERT INTO machines (workspace_id, name, token_hash, notes, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		wsID, machName, tokHash, fullNotes, approver.ID, ts)
	if err != nil {
		return nil, err
	}
	machID, _ := res.LastInsertId()
	if err := addEvent(tx, wsID, approver, "approved donated machine "+machName+" (@"+discord+")"); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE hardware_requests SET status = 'approved', token_hash = '', decided_by = ?, decided_at = ?, machine_id = ? WHERE id = ?`,
		approver.ID, ts, machID, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Machine(machID)
}

// RejectHardwareRequest marks a pending hardware request rejected and wipes its token hash.
func (s *Store) RejectHardwareRequest(id int64, reviewer *User) error {
	if reviewer == nil {
		return invalid("Maintainer account required.")
	}
	res, err := s.db.Exec(`UPDATE hardware_requests SET status = 'rejected', token_hash = '', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		reviewer.ID, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
