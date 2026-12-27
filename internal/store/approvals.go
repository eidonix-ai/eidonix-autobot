package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// A Human Approval's question, asked above the buttons; empty for a request made before it existed.
const schemaApprovalQuestion = `
ALTER TABLE approvals ADD COLUMN question TEXT NOT NULL DEFAULT '';
`

// Approval is a Human Approval step's request.
type Approval struct {
	ID        int64
	RunID     int64
	NodeID    string
	Request   string // the details, shown above the question
	Question  string // asked above the buttons; empty for a request made before it existed
	Status    string // pending, approved, denied, timed_out or stopped (its run was stopped)
	Channel   string // where it was posted on Discord, if it was
	Message   string
	DecidedBy string
	DecidedOn string // "Discord" or "Autobot"
	DecidedAt time.Time
	ExpiresAt time.Time
}

// OpenApproval records a step's details and question, or returns the one it already has (a resumed run).
func (s *Store) OpenApproval(run int64, node, request, question string, expires time.Time) (*Approval, error) {
	_, err := s.db.Exec(`INSERT INTO approvals (run_id, node_id, request, question, expires_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO NOTHING`, run, node, request, question, expires.Unix())
	if err != nil {
		return nil, err
	}
	return s.scanApproval(s.db.QueryRow(approvalSelect+` WHERE run_id = ? AND node_id = ?`, run, node))
}

const approvalSelect = `SELECT id, run_id, node_id, request, question, status, channel, message, decided_by, decided_on, decided_at, expires_at FROM approvals`

func (s *Store) scanApproval(row *sql.Row) (*Approval, error) {
	a, err := scanApprovalRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func scanApprovalRow(row interface{ Scan(...any) error }) (*Approval, error) {
	var a Approval
	var decided, expires int64
	err := row.Scan(&a.ID, &a.RunID, &a.NodeID, &a.Request, &a.Question, &a.Status, &a.Channel, &a.Message, &a.DecidedBy, &a.DecidedOn, &decided, &expires)
	if err != nil {
		return nil, err
	}
	if decided != 0 {
		a.DecidedAt = time.Unix(decided, 0)
	}
	a.ExpiresAt = time.Unix(expires, 0)
	return &a, nil
}

// Approval returns one request, or ErrNotFound.
func (s *Store) Approval(id int64) (*Approval, error) {
	return s.scanApproval(s.db.QueryRow(approvalSelect+` WHERE id = ?`, id))
}

// RunApprovals returns a run's requests by node.
func (s *Store) RunApprovals(run int64) (map[string]*Approval, error) {
	rows, err := s.db.Query(`SELECT id FROM approvals WHERE run_id = ?`, run)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	out := map[string]*Approval{}
	for _, id := range ids {
		a, err := s.Approval(id)
		if err != nil {
			return nil, err
		}
		out[a.NodeID] = a
	}
	return out, nil
}

// UpdateApprovalRequest updates the rendered request text of a pending approval.
func (s *Store) UpdateApprovalRequest(id int64, request string) error {
	_, err := s.db.Exec(`UPDATE approvals SET request = ? WHERE id = ? AND status = 'pending'`, request, id)
	return err
}

// SetApprovalMessage records where a request was posted on Discord.
func (s *Store) SetApprovalMessage(id int64, channel, message string) error {
	_, err := s.db.Exec(`UPDATE approvals SET channel = ?, message = ? WHERE id = ?`, channel, message, id)
	return err
}

// Decide answers a pending request and reports whether this answer was the one taken: the first
// answer wins, and a request past its time limit takes none.
func (s *Store) Decide(id int64, status, by, on string) (bool, error) {
	if status != "approved" && status != "denied" && status != "timed_out" {
		return false, errors.New("no such answer")
	}
	cond := ` AND expires_at > ?`
	if status == "timed_out" {
		cond = ` AND expires_at <= ?`
	}
	res, err := s.db.Exec(`UPDATE approvals SET status = ?, decided_by = ?, decided_on = ?, decided_at = ? WHERE id = ? AND status = 'pending'`+cond,
		status, by, on, now(), id, now())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// WaitingRuns are the runs left running with a step waiting for a person: they resume at start.
func (s *Store) WaitingRuns() ([]int64, error) {
	rows, err := s.db.Query(`SELECT DISTINCT r.id FROM workflow_runs r JOIN workflow_steps st ON st.run_id = r.id
		WHERE r.status = 'running' AND st.status = 'waiting'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		out = append(out, id)
	}
	return out, rows.Err()
}

// ApprovalFor returns a step's request, or ErrNotFound when it has not asked yet.
func (s *Store) ApprovalFor(run int64, node string) (*Approval, error) {
	return s.scanApproval(s.db.QueryRow(approvalSelect+` WHERE run_id = ? AND node_id = ?`, run, node))
}

// PendingApprovalItem is an active, unexpired Human Approval step waiting on a maintainer,
// joined with its workflow run, workspace, and PR/issue metadata for the Pending Decisions tab.
type PendingApprovalItem struct {
	ApprovalID    int64
	RunID         int64
	WorkspaceID   int64
	WorkspaceName string
	ItemNumber    int
	ItemKind      string // "pr" or "issue"
	ItemTitle     string
	ItemAuthor    string
	NodeID        string
	NodeName      string
	Request       string
	Question      string
	CaseUUID      string
	ExpiresAt     time.Time
}

// PendingApprovalsForWorkspaces returns all currently pending, unexpired approvals belonging to
// running workflows across workspaceIDs, newest first (read-only pool).
func (s *Store) PendingApprovalsForWorkspaces(workspaceIDs []int64) ([]PendingApprovalItem, error) {
	if len(workspaceIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(workspaceIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(workspaceIDs)+1)
	args = append(args, now())
	for _, id := range workspaceIDs {
		args = append(args, id)
	}
	rows, err := s.ro().Query(`SELECT a.id, a.run_id, r.workspace_id, w.name, r.item, r.kind,
		COALESCE(i.title, ''), COALESCE(i.author, ''), a.node_id, r.graph, a.request, a.question, COALESCE(c.uuid, ''), a.expires_at
		FROM approvals a
		JOIN workflow_runs r ON r.id = a.run_id
		JOIN workspaces w ON w.id = r.workspace_id
		LEFT JOIN items i ON i.workspace_id = r.workspace_id AND i.number = r.item
		LEFT JOIN cases c ON c.workspace_id = r.workspace_id AND c.number = r.item AND c.dry_run_of = 0
		WHERE a.status = 'pending' AND a.expires_at > ? AND r.status = 'running' AND r.dry_run = 0
		  AND r.workspace_id IN (`+placeholders+`)
		ORDER BY a.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingApprovalItem
	for rows.Next() {
		var it PendingApprovalItem
		var graphRaw string
		var exp int64
		if err := rows.Scan(&it.ApprovalID, &it.RunID, &it.WorkspaceID, &it.WorkspaceName, &it.ItemNumber, &it.ItemKind,
			&it.ItemTitle, &it.ItemAuthor, &it.NodeID, &graphRaw, &it.Request, &it.Question, &it.CaseUUID, &exp); err != nil {
			return nil, err
		}
		if exp != 0 {
			it.ExpiresAt = time.Unix(exp, 0)
		}
		it.NodeName = approvalNodeName(graphRaw, it.NodeID)
		out = append(out, it)
	}
	return out, rows.Err()
}

func approvalNodeName(graphRaw, nodeID string) string {
	var g struct {
		Nodes []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"nodes"`
	}
	if json.Unmarshal([]byte(graphRaw), &g) == nil {
		for _, n := range g.Nodes {
			if n.ID == nodeID && strings.TrimSpace(n.Name) != "" {
				return strings.TrimSpace(n.Name)
			}
		}
	}
	return "Approval"
}

// PRRef identifies an open pull request across workspaces.
type PRRef struct {
	WorkspaceID int64
	Number      int
}

// PRApprovalGateState summarizes live Human Approval gate status for an open PR at its current head_sha.
type PRApprovalGateState struct {
	Pending        bool // at least one unexpired pending approval on a running non-dry run
	DeniedOnHead   bool // at least one approval node whose latest decision on head_sha is denied or timed_out
	ApprovedOnHead bool // at least one approved approval on head_sha
}

// PRApprovalGateStates returns per-PR Human Approval gate states for open non-draft PRs across
// workspaceIDs (read-only pool).
func (s *Store) PRApprovalGateStates(workspaceIDs []int64) (map[PRRef]PRApprovalGateState, error) {
	out := map[PRRef]PRApprovalGateState{}
	if len(workspaceIDs) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(workspaceIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(workspaceIDs))
	for _, id := range workspaceIDs {
		args = append(args, id)
	}
	ts := now()
	rows, err := s.ro().Query(`SELECT r.workspace_id, r.item, a.node_id, a.status, a.expires_at, r.status, r.head_sha, i.head_sha
		FROM approvals a
		JOIN workflow_runs r ON r.id = a.run_id
		JOIN items i ON i.workspace_id = r.workspace_id AND i.number = r.item
		WHERE r.workspace_id IN (`+placeholders+`)
		  AND r.kind = 'pr' AND r.dry_run = 0
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		ORDER BY a.id DESC`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	type nodeKey struct {
		ws   int64
		num  int
		node string
	}
	// Because rows are ordered newest-first (a.id DESC), the first decided row we see for a
	// (ws, pr, node) on head_sha is that gate's authoritative latest decision at this commit.
	seenHeadNode := map[nodeKey]bool{}
	for rows.Next() {
		var wsID, exp int64
		var num int
		var nodeID, apStatus, runStatus, runSHA, headSHA string
		if err := rows.Scan(&wsID, &num, &nodeID, &apStatus, &exp, &runStatus, &runSHA, &headSHA); err != nil {
			return out, err
		}
		ref := PRRef{WorkspaceID: wsID, Number: num}
		st := out[ref]
		if apStatus == "pending" && exp > ts && runStatus == "running" {
			st.Pending = true
			out[ref] = st
			continue
		}
		if headSHA != "" && runSHA != "" && strings.EqualFold(strings.TrimSpace(headSHA), strings.TrimSpace(runSHA)) {
			if apStatus == "approved" || apStatus == "denied" || apStatus == "timed_out" {
				nk := nodeKey{ws: wsID, num: num, node: nodeID}
				if !seenHeadNode[nk] {
					seenHeadNode[nk] = true
					if apStatus == "approved" {
						st.ApprovedOnHead = true
					} else {
						st.DeniedOnHead = true
					}
					out[ref] = st
				}
			}
		}
	}
	return out, rows.Err()
}

// PRWorkflowFileTouches returns the sorted list of .github/* paths modified by each open non-draft
// PR across workspaceIDs (read-only pool).
func (s *Store) PRWorkflowFileTouches(workspaceIDs []int64) (map[PRRef][]string, error) {
	out := map[PRRef][]string{}
	if len(workspaceIDs) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(workspaceIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(workspaceIDs))
	for _, id := range workspaceIDs {
		args = append(args, id)
	}
	rows, err := s.ro().Query(`SELECT f.workspace_id, f.number, f.path
		FROM item_files f
		JOIN items i ON i.workspace_id = f.workspace_id AND i.number = f.number
		WHERE f.workspace_id IN (`+placeholders+`)
		  AND i.kind = 'pr' AND i.state = 'open' AND i.draft = 0
		  AND f.path LIKE '.github/%'
		ORDER BY f.workspace_id, f.number, f.path`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var wsID int64
		var num int
		var p string
		if err := rows.Scan(&wsID, &num, &p); err != nil {
			return out, err
		}
		ref := PRRef{WorkspaceID: wsID, Number: num}
		out[ref] = append(out[ref], p)
	}
	return out, rows.Err()
}
