package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// HardwareRequest is a self-service test machine donation submitted via /contribute/hardware.
// Its generated abm_ connector token stays inert until a workspace maintainer approves it, at
// which point the exact token hash is moved into machines (and lent to all approved workspaces via
// machine_loans) so the donor's already-configured Docker connector starts checking in automatically.
type HardwareRequest struct {
	ID            int64
	WorkspaceID   int64
	WorkspaceIDs  []int64
	WorkspaceName string
	DonorDiscord  string
	CreditPublic  bool
	Name          string
	TokenPrefix   string
	Notes         string
	Status        string // pending, approved, rejected
	CreatedAt     time.Time
	DecidedBy     int64
	DecidedAt     time.Time
	MachineID     int64
}

// HasWorkspace reports whether wsID is selected on this hardware request.
func (r HardwareRequest) HasWorkspace(wsID int64) bool {
	if len(r.WorkspaceIDs) > 0 {
		return slices.Contains(r.WorkspaceIDs, wsID)
	}
	return r.WorkspaceID > 0 && r.WorkspaceID == wsID
}

const hardwareRequestSelect = `SELECT h.id, h.workspace_id, h.workspace_ids, COALESCE(w.name, ''), h.donor_discord, h.credit_public, h.name,
	h.token_prefix, h.notes, h.status, h.created_at, COALESCE(h.decided_by, 0), h.decided_at, h.machine_id
	FROM hardware_requests h LEFT JOIN workspaces w ON w.id = h.workspace_id`

func scanHardwareRequest(row scanner) (*HardwareRequest, error) {
	var r HardwareRequest
	var created, decided int64
	var wsIDsRaw string
	err := row.Scan(
		&r.ID, &r.WorkspaceID, &wsIDsRaw, &r.WorkspaceName, &r.DonorDiscord, &r.CreditPublic, &r.Name,
		&r.TokenPrefix, &r.Notes, &r.Status, &created, &r.DecidedBy, &decided, &r.MachineID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.WorkspaceIDs = parseWorkspaceIDList(wsIDsRaw)
	if len(r.WorkspaceIDs) == 0 && r.WorkspaceID > 0 {
		r.WorkspaceIDs = []int64{r.WorkspaceID}
	}
	r.CreatedAt = time.Unix(created, 0)
	if decided != 0 {
		r.DecidedAt = time.Unix(decided, 0)
	}
	return &r, nil
}

// CreateHardwareRequest generates a pending abm_ machine token for a single workspace with public credit.
func (s *Store) CreateHardwareRequest(wsID int64, discord, name, notes string) (*HardwareRequest, string, error) {
	return s.CreateHardwareRequestMulti([]int64{wsID}, discord, name, notes, true)
}

// CreateHardwareRequestWithCredit generates a pending abm_ machine token for a single workspace.
func (s *Store) CreateHardwareRequestWithCredit(wsID int64, discord, name, notes string, creditPublic bool) (*HardwareRequest, string, error) {
	return s.CreateHardwareRequestMulti([]int64{wsID}, discord, name, notes, creditPublic)
}

// CreateHardwareRequestMulti generates a pending abm_ machine token (returned once) scoped to one
// or more workspaces, atomically verifying workspace existence and the pending queue cap.
func (s *Store) CreateHardwareRequestMulti(wsIDs []int64, discord, name, notes string, creditPublic bool) (*HardwareRequest, string, error) {
	var cleanIDs []int64
	seen := map[int64]bool{}
	for _, id := range wsIDs {
		if id <= 0 {
			return nil, "", invalid("Choose valid repositories.")
		}
		if !seen[id] {
			seen[id] = true
			cleanIDs = append(cleanIDs, id)
		}
	}
	if len(cleanIDs) == 0 {
		return nil, "", invalid("Select at least one repository this test machine will serve.")
	}
	discord = strings.TrimPrefix(strings.TrimSpace(discord), "@")
	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return nil, "", invalid("Enter your Discord username (1–64 characters, no spaces).")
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

	tx, err := s.db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	for _, wid := range cleanIDs {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = ?)`, wid).Scan(&exists); err != nil {
			return nil, "", err
		}
		if !exists {
			return nil, "", invalid("One of the selected repositories does not exist.")
		}
	}
	var pendingCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM hardware_requests WHERE status = 'pending'`).Scan(&pendingCount); err != nil {
		return nil, "", err
	}
	if pendingCount >= 50 {
		return nil, "", invalid("Too many pending hardware requests are waiting for approval; please ping a maintainer in Discord.")
	}
	res, err := tx.Exec(`INSERT INTO hardware_requests
		(workspace_id, workspace_ids, donor_discord, credit_public, name, token_hash, token_prefix, notes, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		cleanIDs[0], formatWorkspaceIDList(cleanIDs), discord, creditPublic, name, tokHash, tokPrefix, notes, now())
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	req, err := scanHardwareRequest(tx.QueryRow(hardwareRequestSelect+` WHERE h.id = ?`, id))
	if err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	if label := formatWorkspaceNames(req.WorkspaceIDs, s.workspaceNameMap()); label != "" {
		req.WorkspaceName = label
	}
	return req, rawToken, nil
}

// PendingHardwareRequests lists pending test machine donations visible to a maintainer.
func (s *Store) PendingHardwareRequests(allowedWSIDs []int64, isAdmin bool) ([]HardwareRequest, error) {
	rows, err := s.ro().Query(hardwareRequestSelect + ` WHERE h.status = 'pending' ORDER BY h.created_at DESC`)
	if err != nil {
		return nil, err
	}
	allowed := map[int64]bool{}
	for _, id := range allowedWSIDs {
		allowed[id] = true
	}
	var out []HardwareRequest
	for rows.Next() {
		r, err := scanHardwareRequest(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if !isAdmin {
			if len(r.WorkspaceIDs) == 0 {
				continue
			}
			ok := true
			for _, wid := range r.WorkspaceIDs {
				if !allowed[wid] {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, *r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	names := s.workspaceNameMap()
	for i := range out {
		if label := formatWorkspaceNames(out[i].WorkspaceIDs, names); label != "" {
			out[i].WorkspaceName = label
		}
	}
	return out, nil
}

// IsPendingHardwareToken reports whether token matches a still-pending public hardware donation.
func (s *Store) IsPendingHardwareToken(token string) bool {
	if !strings.HasPrefix(token, "abm_") {
		return false
	}
	var n int
	_ = s.ro().QueryRow(`SELECT count(*) FROM hardware_requests WHERE token_hash = ? AND token_hash != '' AND status = 'pending'`, hashToken64(token)).Scan(&n)
	return n > 0
}

// ApproveHardwareRequest promotes a pending hardware request into its stored workspace(s).
func (s *Store) ApproveHardwareRequest(id int64, approver *User, wsID int64) (*Machine, error) {
	var ids []int64
	if wsID > 0 {
		ids = []int64{wsID}
	}
	return s.ApproveHardwareRequestMulti(id, approver, ids)
}

// ApproveHardwareRequestMulti atomically promotes a pending hardware request into an active machine
// row (and machine_loans for all approved workspaces), strictly within the request's persisted
// workspace scope and approver membership.
func (s *Store) ApproveHardwareRequestMulti(id int64, approver *User, wsIDs []int64) (*Machine, error) {
	if approver == nil {
		return nil, invalid("Maintainer account required.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var reqWS int64
	var wsIDsRaw, discord, name, tokHash, notes, status string
	var creditPublic bool
	err = tx.QueryRow(`SELECT workspace_id, workspace_ids, donor_discord, credit_public, name, token_hash, notes, status FROM hardware_requests WHERE id = ?`, id).
		Scan(&reqWS, &wsIDsRaw, &discord, &creditPublic, &name, &tokHash, &notes, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("This hardware donation request has already been %s.", status)
	}
	reqIDs := parseWorkspaceIDList(wsIDsRaw)
	if len(reqIDs) == 0 && reqWS > 0 {
		reqIDs = []int64{reqWS}
	}
	if len(reqIDs) == 0 {
		return nil, invalid("Hardware request has no target repositories.")
	}

	var targetWS []int64
	seen := map[int64]bool{}
	for _, wid := range wsIDs {
		if wid > 0 && !seen[wid] {
			seen[wid] = true
			targetWS = append(targetWS, wid)
		}
	}
	if len(targetWS) == 0 {
		targetWS = reqIDs
	}
	for _, wid := range targetWS {
		if !slices.Contains(reqIDs, wid) {
			return nil, invalid("Approved repositories must be within the repositories requested by the donor.")
		}
		if !approver.IsAdmin {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, approver.ID).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, invalid("You are not a member of one of the selected workspaces.")
			}
		}
	}
	if !approver.IsAdmin {
		for _, wid := range reqIDs {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, approver.ID).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, invalid("You do not have access to all repositories requested by this donor.")
			}
		}
	}

	homeWS := targetWS[0]
	machName := name
	var taken bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM machines WHERE workspace_id = ? AND name = ? AND revoked = 0)`, homeWS, machName).Scan(&taken); err != nil {
		return nil, err
	}
	if taken {
		machName = fmt.Sprintf("%s-%d", name, id)
		if len(machName) > 64 {
			machName = fmt.Sprintf("donor-%d", id)
		}
	}

	fullNotes := strings.TrimSpace(notes)
	if creditPublic {
		donorTag := "Donor: @" + discord
		if fullNotes == "" {
			fullNotes = donorTag
		} else if !strings.Contains(strings.ToLower(fullNotes), strings.ToLower(discord)) {
			fullNotes = donorTag + " — " + fullNotes
		}
	}

	ts := now()
	res, err := tx.Exec(`INSERT INTO machines (workspace_id, name, token_hash, notes, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		homeWS, machName, tokHash, fullNotes, approver.ID, ts)
	if err != nil {
		return nil, err
	}
	machID, _ := res.LastInsertId()
	for _, wid := range targetWS {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO machine_loans (machine_id, workspace_id) VALUES (?, ?)`, machID, wid); err != nil {
			return nil, err
		}
		auditMsg := "approved donated machine " + machName
		if creditPublic {
			auditMsg += " (@" + discord + ")"
		}
		if err := addEvent(tx, wid, approver, auditMsg); err != nil {
			return nil, err
		}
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
// Non-admins must be a member of every requested workspace.
func (s *Store) RejectHardwareRequest(id int64, reviewer *User) error {
	if reviewer == nil {
		return invalid("Maintainer account required.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var reqWS int64
	var wsIDsRaw, status string
	err = tx.QueryRow(`SELECT workspace_id, workspace_ids, status FROM hardware_requests WHERE id = ?`, id).Scan(&reqWS, &wsIDsRaw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "pending" {
		return invalid("This hardware donation request has already been %s.", status)
	}
	reqIDs := parseWorkspaceIDList(wsIDsRaw)
	if len(reqIDs) == 0 && reqWS > 0 {
		reqIDs = []int64{reqWS}
	}
	if !reviewer.IsAdmin {
		if len(reqIDs) == 0 {
			return invalid("Only an admin can reject an unscoped request.")
		}
		for _, wid := range reqIDs {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, reviewer.ID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return invalid("You do not have access to all repositories on this request.")
			}
		}
	}
	res, err := tx.Exec(`UPDATE hardware_requests SET status = 'rejected', token_hash = '', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		reviewer.ID, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}
