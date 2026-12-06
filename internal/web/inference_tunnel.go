package web

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	tunnelPollTimeout   = 25 * time.Second
	tunnelReplyGrace    = 3 * time.Second // brief reconnect grace while worker re-enters /poll
	tunnelMaxReqBytes   = 16 << 20        // 16 MiB max inference request body
	tunnelMaxReplyBytes = 32 << 20        // 32 MiB max inference reply body
)

// tunnelJob is a single HTTP request dispatched across the outbound inference tunnel.
type tunnelJob struct {
	ID          string `json:"id"`
	Method      string `json:"method"`
	Path        string `json:"path"` // strict allowlist: /models, /chat/completions, /decisions, /systemone
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
}

type tunnelReply struct {
	Status      int
	ContentType string
	Body        []byte
}

type tunnelInflight struct {
	providerID int64
	ch         chan *tunnelReply
}

type tunnelProviderState struct {
	queue     chan *tunnelJob
	polling   int
	inflight  int
	lastReply time.Time
}

// inferenceTunnelHub bridges in-process HTTP calls addressed to http://tunnel.autobot.internal/p/<id>/v1/*
// to outbound long-polling autobot-connector proxy workers authenticated by per-provider tunnel tokens.
type inferenceTunnelHub struct {
	mu       sync.Mutex
	byProv   map[int64]*tunnelProviderState
	inflight map[string]*tunnelInflight
}

func newInferenceTunnelHub() *inferenceTunnelHub {
	return &inferenceTunnelHub{
		byProv:   map[int64]*tunnelProviderState{},
		inflight: map[string]*tunnelInflight{},
	}
}

func (h *inferenceTunnelHub) stateLocked(provID int64) *tunnelProviderState {
	st := h.byProv[provID]
	if st == nil {
		st = &tunnelProviderState{queue: make(chan *tunnelJob, 32)}
		h.byProv[provID] = st
	}
	return st
}

// OnlineWorkers returns the number of currently active (polling or mid-request) connector workers
// for provID, or 0 if the tunnel is offline.
func (h *inferenceTunnelHub) OnlineWorkers(provID int64) int {
	if h == nil || provID <= 0 {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.byProv[provID]
	if st == nil {
		return 0
	}
	if n := st.polling + st.inflight; n > 0 {
		return n
	}
	if !st.lastReply.IsZero() && time.Since(st.lastReply) < tunnelReplyGrace {
		return 1
	}
	return 0
}

// allowedTunnelPath restricts tunneled requests strictly to OpenAI/Autobot inference routes.
func allowedTunnelPath(p string) bool {
	switch p {
	case "/models", "/chat/completions", "/decisions", "/systemone":
		return true
	}
	return false
}

// parseTunnelRequestPath parses "/p/<providerID>/v1<subpath>" and validates subpath against the allowlist.
func parseTunnelRequestPath(rawPath string) (int64, string, error) {
	if !strings.HasPrefix(rawPath, "/p/") {
		return 0, "", errors.New("invalid tunnel path")
	}
	rest := strings.TrimPrefix(rawPath, "/p/")
	idStr, after, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, "", errors.New("invalid tunnel path")
	}
	provID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || provID <= 0 {
		return 0, "", errors.New("invalid tunnel provider id")
	}
	sub := "/" + after
	if strings.HasPrefix(sub, "/v1/") {
		sub = strings.TrimPrefix(sub, "/v1")
	} else if sub == "/v1" {
		return 0, "", errors.New("missing tunnel route")
	}
	if !allowedTunnelPath(sub) {
		return 0, "", fmt.Errorf("tunnel route %q is not permitted", sub)
	}
	return provID, sub, nil
}

// RoundTrip implements http.RoundTripper for requests addressed to tunnel.autobot.internal.
func (h *inferenceTunnelHub) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("nil tunnel request")
	}
	if req.URL.RawQuery != "" {
		return nil, errors.New("query strings are not permitted on inference tunnel routes")
	}
	provID, subPath, err := parseTunnelRequestPath(req.URL.Path)
	if err != nil {
		return nil, err
	}
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		return nil, fmt.Errorf("method %s is not permitted on inference tunnel", req.Method)
	}
	var bodyBytes []byte
	if req.Body != nil {
		defer req.Body.Close()
		b, rerr := io.ReadAll(io.LimitReader(req.Body, tunnelMaxReqBytes+1))
		if rerr != nil {
			return nil, rerr
		}
		if len(b) > tunnelMaxReqBytes {
			return nil, errors.New("inference tunnel request exceeds 16 MiB limit")
		}
		bodyBytes = b
	}

	var idBuf [12]byte
	if _, err := rand.Read(idBuf[:]); err != nil {
		return nil, err
	}
	jobID := hex.EncodeToString(idBuf[:])
	replyCh := make(chan *tunnelReply, 1)

	h.mu.Lock()
	st := h.stateLocked(provID)
	online := st.polling > 0 || st.inflight > 0 || (!st.lastReply.IsZero() && time.Since(st.lastReply) < tunnelReplyGrace)
	if !online {
		h.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel connector is offline")),
			Request:    req,
		}, nil
	}
	h.inflight[jobID] = &tunnelInflight{providerID: provID, ch: replyCh}
	st.inflight++
	q := st.queue
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		if _, ok := h.inflight[jobID]; ok {
			delete(h.inflight, jobID)
			if s := h.byProv[provID]; s != nil && s.inflight > 0 {
				s.inflight--
			}
		}
		h.mu.Unlock()
	}()

	job := &tunnelJob{
		ID:          jobID,
		Method:      req.Method,
		Path:        subPath,
		ContentType: req.Header.Get("Content-Type"),
		Body:        bodyBytes,
	}

	select {
	case q <- job:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}

	select {
	case rep := <-replyCh:
		status := rep.Status
		if status < 100 || status > 599 {
			status = http.StatusBadGateway
		}
		ct := rep.ContentType
		if ct == "" {
			ct = "application/json"
		}
		return &http.Response{
			StatusCode:    status,
			Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header:        http.Header{"Content-Type": []string{ct}},
			Body:          io.NopCloser(bytes.NewReader(rep.Body)),
			ContentLength: int64(len(rep.Body)),
			Request:       req,
		}, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

func (s *Server) authInferenceTunnel(w http.ResponseWriter, r *http.Request) (int64, bool) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(hdr, "Bearer ") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"missing bearer inference tunnel token"}`))
		return 0, false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
	provID, pending, err := s.st.LookupInferenceTunnelToken(tok)
	if pending {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"inference tunnel token is pending maintainer approval"}`))
		return 0, false
	}
	if err != nil || provID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid or revoked inference tunnel token"}`))
		return 0, false
	}
	return provID, true
}

// inferenceTunnelPoll holds an outbound request from autobot-connector proxy until a request
// arrives for its provider (200 JSON) or the poll timeout elapses (204 No Content).
func (s *Server) inferenceTunnelPoll(w http.ResponseWriter, r *http.Request) {
	provID, ok := s.authInferenceTunnel(w, r)
	if !ok {
		return
	}
	h := s.infTunnel
	h.mu.Lock()
	st := h.stateLocked(provID)
	st.polling++
	q := st.queue
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		if s := h.byProv[provID]; s != nil && s.polling > 0 {
			s.polling--
		}
		h.mu.Unlock()
	}()

	timer := time.NewTimer(tunnelPollTimeout)
	defer timer.Stop()

	for {
		select {
		case job := <-q:
			// Skip jobs whose HTTP caller already timed out/cancelled while queued.
			h.mu.Lock()
			_, stillWaiting := h.inflight[job.ID]
			h.mu.Unlock()
			if !stillWaiting {
				continue
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(job)
			return
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// inferenceTunnelReply receives the local backend's HTTP response for an in-flight tunneled job.
func (s *Server) inferenceTunnelReply(w http.ResponseWriter, r *http.Request) {
	provID, ok := s.authInferenceTunnel(w, r)
	if !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	if jobID == "" {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, tunnelMaxReplyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "reply too large or unreadable", http.StatusBadRequest)
		return
	}
	status := http.StatusOK
	if raw := strings.TrimSpace(r.Header.Get("X-Tunnel-Status")); raw != "" {
		if n, perr := strconv.Atoi(raw); perr == nil && n >= 100 && n <= 599 {
			status = n
		}
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))

	h := s.infTunnel
	h.mu.Lock()
	inf, exists := h.inflight[jobID]
	if !exists || inf.providerID != provID {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	delete(h.inflight, jobID)
	if st := h.byProv[provID]; st != nil {
		if st.inflight > 0 {
			st.inflight--
		}
		st.lastReply = time.Now()
	}
	h.mu.Unlock()

	select {
	case inf.ch <- &tunnelReply{Status: status, ContentType: ct, Body: body}:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}
