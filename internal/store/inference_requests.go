package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// TunnelHost is the reserved internal host for providers backed by an outbound autobot-connector
// inference tunnel. It is intercepted in-process by netguard and never dialed on the network.
const TunnelHost = "tunnel.autobot.internal"

// TunnelEndpoint returns the canonical virtual endpoint URL for a tunnel-backed provider.
func TunnelEndpoint(providerID int64) string {
	return fmt.Sprintf("http://%s/p/%d/v1", TunnelHost, providerID)
}

// IsTunnelEndpoint reports whether raw points at the reserved internal inference tunnel host.
func IsTunnelEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), TunnelHost)
}

// InferenceRequest is a public donation submitted via /contribute/inference that waits in the
// maintainer approval queue until approved (creating a live provider) or rejected.
type InferenceRequest struct {
	ID            int64
	Mode          string // "direct" (HTTPS endpoint + optional API key) or "tunnel" (autobot-connector proxy)
	DonorDiscord  string
	Name          string
	Endpoint      string
	HasKey        bool
	TokenPrefix   string
	Models        string
	ModelList     []string
	MaxConcurrent int
	WorkspaceIDs  []int64
	WorkspaceName string
	Note          string
	Status        string // "pending", "approved", "rejected"
	CreatedAt     time.Time
	DecidedBy     int64
	DecidedAt     time.Time
	ProviderID    int64
}

// HasWorkspace reports whether wsID is selected on this request.
func (r InferenceRequest) HasWorkspace(wsID int64) bool {
	return len(r.WorkspaceIDs) == 0 || slices.Contains(r.WorkspaceIDs, wsID)
}

func inferenceRequestKeyLabel(id int64) []byte {
	return []byte("autobot inference request api key " + strconv.FormatInt(id, 10))
}

// ParseModelList parses a comma/newline-separated list of model IDs, deduplicating and sorting.
func ParseModelList(raw string) ([]string, error) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\n", ",")
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		m := strings.TrimSpace(part)
		if m == "" {
			continue
		}
		if !ValidModelID(m) {
			return nil, invalid("%q is not a valid model ID (use 1–200 characters with no spaces).", m)
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, invalid("List at least one model ID (e.g. deepseek-4.1-flash-1017).")
	}
	if len(out) > 25 {
		return nil, invalid("List at most 25 model IDs per submission.")
	}
	sort.Strings(out)
	return out, nil
}

// CheckPublicInferenceEndpoint validates a publicly submitted direct inference endpoint URL:
// must be HTTPS, no credentials/query/fragment, not localhost/private/link-local IP literal, and
// not the reserved tunnel host.
func CheckPublicInferenceEndpoint(raw string) (string, error) {
	norm, err := NormalizeEndpoint(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(norm)
	if err != nil {
		return "", invalid("Enter a valid HTTPS endpoint URL.")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", invalid("Direct public endpoints must use https:// (for local LAN servers behind NAT, use the Outbound Tunnel option instead).")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") || host == TunnelHost {
		return "", invalid("Direct endpoints must be publicly reachable HTTPS hosts (use the Outbound Tunnel option for local or LAN hosts).")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return "", invalid("Private or loopback IP addresses are not allowed for direct endpoints (use the Outbound Tunnel option instead).")
		}
	}
	return norm, nil
}

const inferenceRequestSelect = `SELECT id, mode, donor_discord, name, endpoint, COALESCE(length(key_box), 0) > 0, token_prefix,
	models, max_concurrent, workspace_ids, note, status, created_at, COALESCE(decided_by, 0), decided_at, provider_id
	FROM inference_requests`

func scanInferenceRequest(row scanner) (*InferenceRequest, error) {
	var r InferenceRequest
	var created, decided int64
	var wsIDsRaw string
	err := row.Scan(
		&r.ID, &r.Mode, &r.DonorDiscord, &r.Name, &r.Endpoint, &r.HasKey, &r.TokenPrefix,
		&r.Models, &r.MaxConcurrent, &wsIDsRaw, &r.Note, &r.Status, &created, &r.DecidedBy, &decided, &r.ProviderID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.WorkspaceIDs = parseWorkspaceIDList(wsIDsRaw)
	if ml, merr := ParseModelList(r.Models); merr == nil {
		r.ModelList = ml
	}
	r.CreatedAt = time.Unix(created, 0)
	if decided != 0 {
		r.DecidedAt = time.Unix(decided, 0)
	}
	return &r, nil
}

func (s *Store) fillInferenceWorkspaceLabel(r *InferenceRequest) {
	if len(r.WorkspaceIDs) == 0 {
		r.WorkspaceName = "All workspaces"
		return
	}
	var names []string
	for _, wid := range r.WorkspaceIDs {
		var name string
		if err := s.ro().QueryRow(`SELECT name FROM workspaces WHERE id = ?`, wid).Scan(&name); err == nil && name != "" {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		r.WorkspaceName = strings.Join(names, ", ")
	}
}

// CreateInferenceRequest records a public inference donation request. For mode=="direct", apiKey
// is encrypted at rest with a row-bound AAD label. For mode=="tunnel", a one-time ab_inf_ token
// is returned while only its SHA-256 hash is stored (remaining inert until approved).
func (s *Store) CreateInferenceRequest(mode string, wsIDs []int64, discord, name, endpoint, apiKey, models string, maxConcurrent int, note string) (*InferenceRequest, string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "direct" && mode != "tunnel" {
		return nil, "", invalid("Choose either Direct HTTPS Endpoint or Outbound Tunnel.")
	}
	discord = strings.TrimPrefix(strings.TrimSpace(discord), "@")
	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, unicode.IsControl) {
		return nil, "", invalid("Enter your Discord username (1–64 characters).")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = discord + " inference"
	}
	if utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		return nil, "", invalid("Provider name must be 1–80 printable characters.")
	}
	modelList, err := ParseModelList(models)
	if err != nil {
		return nil, "", err
	}
	modelsNorm := strings.Join(modelList, ", ")
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	if maxConcurrent > 32 {
		return nil, "", invalid("Max concurrent requests must be between 1 and 32.")
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 200 || strings.ContainsFunc(note, unicode.IsControl) {
		return nil, "", invalid("Note must be at most 200 characters.")
	}

	var normEndpoint string
	apiKey = strings.TrimSpace(apiKey)
	var rawToken, tokHash, tokPrefix string
	if mode == "direct" {
		normEndpoint, err = CheckPublicInferenceEndpoint(endpoint)
		if err != nil {
			return nil, "", err
		}
		if strings.ContainsFunc(apiKey, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, "", invalid("The API key cannot contain spaces or line breaks.")
		}
	} else {
		var buf [24]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, "", err
		}
		rawToken = "ab_inf_" + hex.EncodeToString(buf[:])
		tokHash = hashToken(rawToken)
		tokPrefix = rawToken[:14]
		apiKey = ""
	}

	wsIDsStr := formatWorkspaceIDList(wsIDs)
	tx, err := s.db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`INSERT INTO inference_requests
		(mode, donor_discord, name, endpoint, token_hash, token_prefix, models, max_concurrent, workspace_ids, note, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		mode, discord, name, normEndpoint, tokHash, tokPrefix, modelsNorm, maxConcurrent, wsIDsStr, note, now())
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	if mode == "direct" && apiKey != "" {
		sealed, err := s.sealWith(inferenceRequestKeyLabel(id), apiKey)
		if err != nil {
			return nil, "", err
		}
		if _, err := tx.Exec(`UPDATE inference_requests SET key_box = ? WHERE id = ?`, sealed, id); err != nil {
			return nil, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	req, err := scanInferenceRequest(s.ro().QueryRow(inferenceRequestSelect+` WHERE id = ?`, id))
	if err != nil {
		return nil, "", err
	}
	s.fillInferenceWorkspaceLabel(req)
	return req, rawToken, nil
}

// PendingInferenceRequests lists pending inference donations visible to a maintainer.
func (s *Store) PendingInferenceRequests(allowedWSIDs []int64, isAdmin bool) ([]InferenceRequest, error) {
	rows, err := s.ro().Query(inferenceRequestSelect + ` WHERE status = 'pending' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allowed := map[int64]bool{}
	for _, id := range allowedWSIDs {
		allowed[id] = true
	}
	var out []InferenceRequest
	for rows.Next() {
		r, err := scanInferenceRequest(rows)
		if err != nil {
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
		s.fillInferenceWorkspaceLabel(r)
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ApproveInferenceRequest atomically turns a pending inference donation into a live OpenAI-compatible
// provider owned by approver, enables its requested models, lends it to the chosen workspaces, and
// wipes temporary secrets from inference_requests.
func (s *Store) ApproveInferenceRequest(id int64, approver *User, wsIDs []int64, maxConcurrent int) (*Provider, error) {
	if approver == nil {
		return nil, invalid("Maintainer account required.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var mode, discord, name, endpoint, tokHash, modelsRaw, wsIDsRaw, status string
	var reqMaxConc int
	var keyBox []byte
	err = tx.QueryRow(`SELECT mode, donor_discord, name, endpoint, key_box, token_hash, models, max_concurrent, workspace_ids, status
		FROM inference_requests WHERE id = ?`, id).Scan(
		&mode, &discord, &name, &endpoint, &keyBox, &tokHash, &modelsRaw, &reqMaxConc, &wsIDsRaw, &status,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "pending" {
		return nil, invalid("This inference donation request has already been %s.", status)
	}
	targetWS := wsIDs
	if len(targetWS) == 0 {
		targetWS = parseWorkspaceIDList(wsIDsRaw)
	}
	if len(targetWS) == 0 {
		return nil, invalid("Select at least one workspace to lend this inference provider to.")
	}
	// Verify approver has access to every target workspace.
	if !approver.IsAdmin {
		for _, wid := range targetWS {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, approver.ID).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, invalid("You are not a member of one of the selected workspaces.")
			}
		}
	}
	if maxConcurrent <= 0 {
		maxConcurrent = reqMaxConc
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	if maxConcurrent > 100 {
		return nil, invalid("Max concurrent requests must be between 1 and 100.")
	}
	modelList, err := ParseModelList(modelsRaw)
	if err != nil {
		return nil, err
	}

	// Ensure unique provider name for approver (suffix with @discord or #id if colliding).
	provName := strings.TrimSpace(name)
	if !strings.Contains(strings.ToLower(provName), strings.ToLower(discord)) {
		cand := provName + " (@" + discord + ")"
		if utf8.RuneCountInString(cand) <= 100 {
			provName = cand
		}
	}
	if taken, err := nameTaken(tx, approver.ID, provName, 0); err != nil {
		return nil, err
	} else if taken {
		provName = fmt.Sprintf("%s #%d", provName, id)
		if utf8.RuneCountInString(provName) > 100 {
			provName = fmt.Sprintf("Donor @%s #%d", discord, id)
		}
	}

	ts := now()
	provEndpoint := endpoint
	if mode == "tunnel" {
		provEndpoint = "http://" + TunnelHost + "/pending"
	}
	res, err := tx.Exec(`INSERT INTO providers (name, kind, endpoint, owner_id, updated_at, max_concurrent, tunnel_token_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		provName, KindOpenAI, provEndpoint, approver.ID, ts, maxConcurrent, tokHash)
	if err != nil {
		return nil, err
	}
	provID, _ := res.LastInsertId()

	if mode == "tunnel" {
		if _, err := tx.Exec(`UPDATE providers SET endpoint = ? WHERE id = ?`, TunnelEndpoint(provID), provID); err != nil {
			return nil, err
		}
	} else if len(keyBox) > 0 {
		plainKey, err := s.unsealWith(inferenceRequestKeyLabel(id), keyBox)
		if err != nil {
			return nil, ErrKeyUnreadable
		}
		if err := s.saveProviderKey(tx, provID, plainKey); err != nil {
			return nil, err
		}
	}

	for _, m := range modelList {
		if _, err := tx.Exec(`INSERT INTO provider_models (provider_id, model_id, context_window) VALUES (?, ?, 0)`, provID, m); err != nil {
			return nil, err
		}
	}
	for _, wid := range targetWS {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO provider_loans (provider_id, workspace_id) VALUES (?, ?)`, provID, wid); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE inference_requests SET status = 'approved', key_box = NULL, token_hash = '', decided_by = ?, decided_at = ?, provider_id = ? WHERE id = ?`,
		approver.ID, ts, provID, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Provider(provID)
}

// RejectInferenceRequest marks a pending request rejected and immediately wipes any stored key/token hash.
func (s *Store) RejectInferenceRequest(id int64, reviewer *User) error {
	if reviewer == nil {
		return invalid("Maintainer account required.")
	}
	res, err := s.db.Exec(`UPDATE inference_requests SET status = 'rejected', key_box = NULL, token_hash = '', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		reviewer.ID, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// LookupInferenceTunnelToken checks a bearer token presented by autobot-connector proxy.
// Returns (providerID, false, nil) for an approved tunnel provider, (0, true, nil) if still pending
// maintainer approval, or ErrNotFound if invalid/revoked.
func (s *Store) LookupInferenceTunnelToken(rawToken string) (int64, bool, error) {
	rawToken = strings.TrimSpace(rawToken)
	if !strings.HasPrefix(rawToken, "ab_inf_") {
		return 0, false, ErrNotFound
	}
	h := hashToken(rawToken)
	var provID int64
	err := s.ro().QueryRow(`SELECT id FROM providers WHERE tunnel_token_hash = ?`, h).Scan(&provID)
	if err == nil && provID > 0 {
		return provID, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	var reqID int64
	err = s.ro().QueryRow(`SELECT id FROM inference_requests WHERE token_hash = ? AND status = 'pending'`, h).Scan(&reqID)
	if err == nil && reqID > 0 {
		return 0, true, nil
	}
	return 0, false, ErrNotFound
}
