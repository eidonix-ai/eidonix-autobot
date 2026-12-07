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

// TunnelEndpoint returns the canonical virtual endpoint URL for a tunnel-backed provider bound to
// its immutable generation token gen (so SQLite rowid reuse can never route prompts to an old connector).
func TunnelEndpoint(providerID int64, gen string) string {
	if gen == "" {
		return fmt.Sprintf("http://%s/p/%d/v1", TunnelHost, providerID)
	}
	return fmt.Sprintf("http://%s/p/%d/%s/v1", TunnelHost, providerID, gen)
}

// IsTunnelEndpoint reports whether raw points at the reserved internal inference tunnel host.
func IsTunnelEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), TunnelHost)
}

// endpointOrigin returns canonical "scheme://host[:port]" (lowercased) for donated-key origin binding.
func endpointOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// InferenceRequest is a public donation submitted via /contribute/inference that waits in the
// maintainer approval queue until approved (creating a live provider) or rejected.
type InferenceRequest struct {
	ID            int64
	Mode          string // "direct" (HTTPS endpoint + optional API key) or "tunnel" (autobot-connector proxy)
	DonorDiscord  string
	CreditPublic  bool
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
	return slices.Contains(r.WorkspaceIDs, wsID)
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

const inferenceRequestSelect = `SELECT id, mode, donor_discord, credit_public, name, endpoint, COALESCE(length(key_box), 0) > 0, token_prefix,
	models, max_concurrent, workspace_ids, note, status, created_at, COALESCE(decided_by, 0), decided_at, provider_id
	FROM inference_requests`

func scanInferenceRequest(row scanner) (*InferenceRequest, error) {
	var r InferenceRequest
	var created, decided int64
	var wsIDsRaw string
	err := row.Scan(
		&r.ID, &r.Mode, &r.DonorDiscord, &r.CreditPublic, &r.Name, &r.Endpoint, &r.HasKey, &r.TokenPrefix,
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

// CreateInferenceRequest records a public inference donation request with public credit enabled.
func (s *Store) CreateInferenceRequest(mode string, wsIDs []int64, discord, name, endpoint, apiKey, models string, maxConcurrent int, note string) (*InferenceRequest, string, error) {
	return s.CreateInferenceRequestWithCredit(mode, wsIDs, discord, name, endpoint, apiKey, models, maxConcurrent, note, true)
}

// CreateInferenceRequestWithCredit records a public inference donation request atomically enforcing
// workspace existence, key size limits, and the global pending queue cap inside a single transaction.
func (s *Store) CreateInferenceRequestWithCredit(mode string, wsIDs []int64, discord, name, endpoint, apiKey, models string, maxConcurrent int, note string, creditPublic bool) (*InferenceRequest, string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "direct" && mode != "tunnel" {
		return nil, "", invalid("Choose either Direct HTTPS Endpoint or Outbound Tunnel.")
	}
	discord = strings.TrimPrefix(strings.TrimSpace(discord), "@")
	if discord == "" || utf8.RuneCountInString(discord) > 64 || strings.ContainsFunc(discord, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return nil, "", invalid("Enter your Discord username (1–64 characters, no spaces).")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Community inference"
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
	if maxConcurrent > 64 {
		return nil, "", invalid("Max concurrent requests must be between 1 and 64.")
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 200 || strings.ContainsFunc(note, unicode.IsControl) {
		return nil, "", invalid("Note must be at most 200 characters.")
	}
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
		return nil, "", invalid("Select at least one repository you would like to support.")
	}

	var normEndpoint string
	apiKey = strings.TrimSpace(apiKey)
	var rawToken, tokHash, tokPrefix string
	if mode == "direct" {
		normEndpoint, err = CheckPublicInferenceEndpoint(endpoint)
		if err != nil {
			return nil, "", err
		}
		if len(apiKey) > 512 {
			return nil, "", invalid("The API key must be at most 512 characters.")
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

	wsIDsStr := formatWorkspaceIDList(cleanIDs)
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
	if err := tx.QueryRow(`SELECT COUNT(*) FROM inference_requests WHERE status = 'pending'`).Scan(&pendingCount); err != nil {
		return nil, "", err
	}
	if pendingCount >= 50 {
		return nil, "", invalid("Too many pending inference requests are waiting for approval; please ping a maintainer in Discord.")
	}

	res, err := tx.Exec(`INSERT INTO inference_requests
		(mode, donor_discord, credit_public, name, endpoint, token_hash, token_prefix, models, max_concurrent, workspace_ids, note, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		mode, discord, creditPublic, name, normEndpoint, tokHash, tokPrefix, modelsNorm, maxConcurrent, wsIDsStr, note, now())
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
	req, err := scanInferenceRequest(tx.QueryRow(inferenceRequestSelect+` WHERE id = ?`, id))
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

// PendingInferenceRequests lists pending inference donations visible to a maintainer.
func (s *Store) PendingInferenceRequests(allowedWSIDs []int64, isAdmin bool) ([]InferenceRequest, error) {
	rows, err := s.ro().Query(inferenceRequestSelect + ` WHERE status = 'pending' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	allowed := map[int64]bool{}
	for _, id := range allowedWSIDs {
		allowed[id] = true
	}
	var out []InferenceRequest
	for rows.Next() {
		r, err := scanInferenceRequest(rows)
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

// ApproveInferenceRequest atomically turns a pending inference donation into a live OpenAI-compatible
// provider owned by approver, enables its requested models, lends it to the chosen workspaces (strictly
// within the requested scope and approver's membership), enforces the donor's maxConcurrent ceiling,
// binds donated direct keys to their approved origin, and wipes temporary secrets.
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
	var creditPublic bool
	var keyBox []byte
	err = tx.QueryRow(`SELECT mode, donor_discord, credit_public, name, endpoint, key_box, token_hash, models, max_concurrent, workspace_ids, status
		FROM inference_requests WHERE id = ?`, id).Scan(
		&mode, &discord, &creditPublic, &name, &endpoint, &keyBox, &tokHash, &modelsRaw, &reqMaxConc, &wsIDsRaw, &status,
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
	reqWS := parseWorkspaceIDList(wsIDsRaw)
	if len(reqWS) == 0 && !approver.IsAdmin {
		return nil, invalid("Only an admin can approve an unscoped request.")
	}
	// Deduplicate target workspaces; require non-empty subset of requested workspaces.
	var targetWS []int64
	seen := map[int64]bool{}
	for _, wid := range wsIDs {
		if wid > 0 && !seen[wid] {
			seen[wid] = true
			targetWS = append(targetWS, wid)
		}
	}
	if len(targetWS) == 0 {
		return nil, invalid("Select at least one workspace to lend this inference provider to.")
	}
	for _, wid := range targetWS {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = ?)`, wid).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, invalid("One of the selected workspaces does not exist.")
		}
		if len(reqWS) > 0 && !slices.Contains(reqWS, wid) {
			return nil, invalid("Approved workspaces must be within the repositories requested by the donor.")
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
		for _, wid := range reqWS {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, approver.ID).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, invalid("You do not have access to all repositories requested by this donor.")
			}
		}
	}

	// Never exceed the donor's advertised concurrency ceiling (maintainers may keep or lower it).
	if reqMaxConc <= 0 {
		reqMaxConc = 2
	}
	if maxConcurrent <= 0 || maxConcurrent > reqMaxConc {
		maxConcurrent = reqMaxConc
	}
	modelList, err := ParseModelList(modelsRaw)
	if err != nil {
		return nil, err
	}

	provName := strings.TrimSpace(name)
	if creditPublic && !strings.Contains(strings.ToLower(provName), strings.ToLower(discord)) {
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
			provName = fmt.Sprintf("Community Inference #%d", id)
		}
	}

	ts := now()
	provEndpoint := endpoint
	var tunnelGen, donatedOrigin string
	if mode == "tunnel" {
		var genBuf [12]byte
		if _, err := rand.Read(genBuf[:]); err != nil {
			return nil, err
		}
		tunnelGen = hex.EncodeToString(genBuf[:])
		provEndpoint = "http://" + TunnelHost + "/pending"
	} else if len(keyBox) > 0 {
		donatedOrigin = endpointOrigin(endpoint)
	}
	res, err := tx.Exec(`INSERT INTO providers (name, kind, endpoint, owner_id, updated_at, max_concurrent, tunnel_token_hash, tunnel_gen, donated_origin)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		provName, KindOpenAI, provEndpoint, approver.ID, ts, maxConcurrent, tokHash, tunnelGen, donatedOrigin)
	if err != nil {
		return nil, err
	}
	provID, _ := res.LastInsertId()

	if mode == "tunnel" {
		if _, err := tx.Exec(`UPDATE providers SET endpoint = ? WHERE id = ?`, TunnelEndpoint(provID, tunnelGen), provID); err != nil {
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
// Non-admins must be a member of every requested workspace.
func (s *Store) RejectInferenceRequest(id int64, reviewer *User) error {
	if reviewer == nil {
		return invalid("Maintainer account required.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var wsIDsRaw, status string
	err = tx.QueryRow(`SELECT workspace_ids, status FROM inference_requests WHERE id = ?`, id).Scan(&wsIDsRaw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "pending" {
		return invalid("This inference donation request has already been %s.", status)
	}
	reqWS := parseWorkspaceIDList(wsIDsRaw)
	if !reviewer.IsAdmin {
		if len(reqWS) == 0 {
			return invalid("Only an admin can reject an unscoped request.")
		}
		for _, wid := range reqWS {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wid, reviewer.ID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return invalid("You do not have access to all repositories on this request.")
			}
		}
	}
	res, err := tx.Exec(`UPDATE inference_requests SET status = 'rejected', key_box = NULL, token_hash = '', decided_by = ?, decided_at = ? WHERE id = ? AND status = 'pending'`,
		reviewer.ID, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// LookupInferenceTunnelToken checks a bearer token presented by autobot-connector proxy.
// Returns (providerID, tunnelGen, false, nil) for an approved tunnel provider, (0, "", true, nil) if still pending
// maintainer approval, or ErrNotFound if invalid/revoked.
func (s *Store) LookupInferenceTunnelToken(rawToken string) (int64, string, bool, error) {
	rawToken = strings.TrimSpace(rawToken)
	if !strings.HasPrefix(rawToken, "ab_inf_") {
		return 0, "", false, ErrNotFound
	}
	h := hashToken(rawToken)
	var provID int64
	var gen string
	err := s.ro().QueryRow(`SELECT id, tunnel_gen FROM providers WHERE tunnel_token_hash = ? AND tunnel_token_hash != ''`, h).Scan(&provID, &gen)
	if err == nil && provID > 0 {
		return provID, gen, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, err
	}
	var reqID int64
	err = s.ro().QueryRow(`SELECT id FROM inference_requests WHERE token_hash = ? AND token_hash != '' AND status = 'pending'`, h).Scan(&reqID)
	if err == nil && reqID > 0 {
		return 0, "", true, nil
	}
	return 0, "", false, ErrNotFound
}
