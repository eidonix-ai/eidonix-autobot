package web

import (
	"bytes"
	"context"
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
	tunnelReplyGrace    = 3 * time.Second  // brief reconnect grace while a worker re-enters /poll after replying
	tunnelWorkerLease   = 10 * time.Minute // matches connector proxy localClient timeout so long reasoning turns stay online
	tunnelMaxReqBytes   = 12 << 20         // 12 MiB raw request body (~16 MiB base64 JSON envelope)
	tunnelMaxReplyBytes = 32 << 20         // 32 MiB max inference reply body
	tunnelQueueCap      = 64               // bounded per-provider pending queue (matches max donor concurrency)
)

type tunnelKey struct {
	provID int64
	gen    string
}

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
	key        tunnelKey
	ch         chan *tunnelReply
	taken      bool      // true once an authenticated connector actually claimed this job via /poll
	takenAt    time.Time // when taken by a worker
	replying   bool      // true once a valid reply handler has reserved this job to read the body
}

type tunnelProviderState struct {
	queue         chan *tunnelJob
	done          chan struct{} // closed on Invalidate(provID) to wake active polls & fail callers immediately
	polling       int           // active /poll goroutines
	busy          int           // jobs currently taken by a connector (tracked strictly on worker pickup, never caller enqueue)
	lastReply     time.Time
	windowsProbed bool // true once we have triggered one-shot context-window discovery for this generation
}

// inferenceTunnelHub bridges in-process HTTP calls addressed to
// http://tunnel.autobot.internal/p/<id>/<gen>/v1/* to outbound long-polling autobot-connector
// proxy workers authenticated by per-provider tunnel tokens.
type inferenceTunnelHub struct {
	mu       sync.Mutex
	byKey    map[tunnelKey]*tunnelProviderState
	inflight map[string]*tunnelInflight
}

func newInferenceTunnelHub() *inferenceTunnelHub {
	return &inferenceTunnelHub{
		byKey:    map[tunnelKey]*tunnelProviderState{},
		inflight: map[string]*tunnelInflight{},
	}
}

func (h *inferenceTunnelHub) stateLocked(k tunnelKey) *tunnelProviderState {
	st := h.byKey[k]
	if st == nil {
		st = &tunnelProviderState{
			queue: make(chan *tunnelJob, tunnelQueueCap),
			done:  make(chan struct{}),
		}
		h.byKey[k] = st
	}
	return st
}

// Invalidate immediately closes all active tunnel generations for provID (called on DeleteProvider),
// waking active polls and failing any waiting callers so a deleted provider ID can never leak
// prompts or accept replies for a replacement provider.
func (h *inferenceTunnelHub) Invalidate(provID int64) {
	if h == nil || provID <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, st := range h.byKey {
		if k.provID != provID {
			continue
		}
		select {
		case <-st.done:
		default:
			close(st.done)
		}
		delete(h.byKey, k)
	}
	for jobID, inf := range h.inflight {
		if inf.key.provID != provID {
			continue
		}
		delete(h.inflight, jobID)
		select {
		case inf.ch <- &tunnelReply{
			Status:      http.StatusServiceUnavailable,
			ContentType: "text/plain; charset=utf-8",
			Body:        []byte("inference tunnel provider was deleted"),
		}:
		default:
		}
	}
}

func (h *inferenceTunnelHub) onlineLocked(k tunnelKey, st *tunnelProviderState) bool {
	if st == nil {
		return false
	}
	if st.polling > 0 {
		return true
	}
	if !st.lastReply.IsZero() && time.Since(st.lastReply) < tunnelReplyGrace {
		return true
	}
	if st.busy > 0 {
		now := time.Now()
		for _, inf := range h.inflight {
			if inf.key == k && inf.taken && now.Sub(inf.takenAt) < tunnelWorkerLease {
				return true
			}
		}
	}
	return false
}

// OnlineWorkers returns the number of active connector workers for provID (across its current generation).
func (h *inferenceTunnelHub) OnlineWorkers(provID int64) int {
	if h == nil || provID <= 0 {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	total := 0
	now := time.Now()
	for k, st := range h.byKey {
		if k.provID != provID {
			continue
		}
		liveBusy := 0
		if st.busy > 0 {
			for _, inf := range h.inflight {
				if inf.key == k && inf.taken && now.Sub(inf.takenAt) < tunnelWorkerLease {
					liveBusy++
				}
			}
		}
		n := st.polling + liveBusy
		if n == 0 && !st.lastReply.IsZero() && now.Sub(st.lastReply) < tunnelReplyGrace {
			n = 1
		}
		total += n
	}
	return total
}

// allowedTunnelPath restricts tunneled requests strictly to OpenAI/Autobot inference routes.
func allowedTunnelPath(p string) bool {
	switch p {
	case "/models", "/chat/completions", "/decisions", "/systemone":
		return true
	}
	return false
}

// parseTunnelRequestPath parses "/p/<providerID>/<gen>/v1<subpath>" (or legacy "/p/<providerID>/v1<subpath>")
// and validates subpath against the allowlist.
func parseTunnelRequestPath(rawPath string) (tunnelKey, string, error) {
	if !strings.HasPrefix(rawPath, "/p/") {
		return tunnelKey{}, "", errors.New("invalid tunnel path")
	}
	rest := strings.TrimPrefix(rawPath, "/p/")
	idStr, after, ok := strings.Cut(rest, "/")
	if !ok {
		return tunnelKey{}, "", errors.New("invalid tunnel path")
	}
	provID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || provID <= 0 {
		return tunnelKey{}, "", errors.New("invalid tunnel provider id")
	}
	var gen string
	sub := "/" + after
	if !strings.HasPrefix(sub, "/v1/") {
		// Expect "<gen>/v1/<route>"
		g, afterGen, hasGen := strings.Cut(after, "/")
		if !hasGen || g == "" || !strings.HasPrefix("/"+afterGen, "/v1/") {
			return tunnelKey{}, "", errors.New("invalid tunnel generation path")
		}
		gen = g
		sub = "/" + afterGen
	}
	sub = strings.TrimPrefix(sub, "/v1")
	if !allowedTunnelPath(sub) {
		return tunnelKey{}, "", fmt.Errorf("tunnel route %q is not permitted", sub)
	}
	return tunnelKey{provID: provID, gen: gen}, sub, nil
}

// RoundTrip implements http.RoundTripper for requests addressed to tunnel.autobot.internal.
func (h *inferenceTunnelHub) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("nil tunnel request")
	}
	if req.URL.RawQuery != "" {
		return nil, errors.New("query strings are not permitted on inference tunnel routes")
	}
	key, subPath, err := parseTunnelRequestPath(req.URL.Path)
	if err != nil {
		return nil, err
	}
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		return nil, fmt.Errorf("method %s is not permitted on inference tunnel", req.Method)
	}

	// Fast admission check BEFORE reading up to 12 MiB of request body!
	h.mu.Lock()
	st := h.byKey[key]
	if !h.onlineLocked(key, st) {
		h.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel connector is offline")),
			Request:    req,
		}, nil
	}
	if len(st.queue) >= cap(st.queue) {
		h.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel queue is full")),
			Request:    req,
		}, nil
	}
	h.mu.Unlock()

	var bodyBytes []byte
	if req.Body != nil {
		defer req.Body.Close()
		b, rerr := io.ReadAll(io.LimitReader(req.Body, tunnelMaxReqBytes+1))
		if rerr != nil {
			return nil, rerr
		}
		if len(b) > tunnelMaxReqBytes {
			return nil, errors.New("inference tunnel request exceeds 12 MiB limit")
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
	st = h.byKey[key]
	if !h.onlineLocked(key, st) {
		h.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel connector is offline")),
			Request:    req,
		}, nil
	}
	job := &tunnelJob{
		ID:          jobID,
		Method:      req.Method,
		Path:        subPath,
		ContentType: req.Header.Get("Content-Type"),
		Body:        bodyBytes,
	}
	select {
	case st.queue <- job:
	default:
		h.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel queue is full")),
			Request:    req,
		}, nil
	}
	h.inflight[jobID] = &tunnelInflight{key: key, ch: replyCh}
	doneCh := st.done
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		if inf, ok := h.inflight[jobID]; ok {
			if inf.taken {
				if s := h.byKey[key]; s != nil && s.busy > 0 {
					s.busy--
				}
			}
			delete(h.inflight, jobID)
		}
		h.mu.Unlock()
	}()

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
	case <-doneCh:
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("inference tunnel was closed")),
			Request:    req,
		}, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

func (s *Server) authInferenceTunnel(w http.ResponseWriter, r *http.Request) (tunnelKey, bool) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(hdr, "Bearer ") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"missing bearer inference tunnel token"}`))
		return tunnelKey{}, false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
	provID, gen, pending, err := s.st.LookupInferenceTunnelToken(tok)
	if pending {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"inference tunnel token is pending maintainer approval"}`))
		return tunnelKey{}, false
	}
	if err != nil || provID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid or revoked inference tunnel token"}`))
		return tunnelKey{}, false
	}
	return tunnelKey{provID: provID, gen: gen}, true
}

// inferenceTunnelPoll holds an outbound request from autobot-connector proxy until a request
// arrives for its (providerID, generation) or the poll timeout elapses (204 No Content).
func (s *Server) inferenceTunnelPoll(w http.ResponseWriter, r *http.Request) {
	key, ok := s.authInferenceTunnel(w, r)
	if !ok {
		return
	}
	// Extend per-request write deadline beyond the 25s long-poll timeout so the HTTP server's
	// global 30s WriteTimeout never aborts an active connector poll under load.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(45 * time.Second))
	h := s.infTunnel
	h.mu.Lock()
	st := h.stateLocked(key)
	st.polling++
	shouldProbe := !st.windowsProbed
	st.windowsProbed = true
	q := st.queue
	doneCh := st.done
	h.mu.Unlock()
	if shouldProbe {
		go s.probeTunnelWindows(key.provID)
	}

	defer func() {
		h.mu.Lock()
		if cur := h.byKey[key]; cur != nil && cur.polling > 0 {
			cur.polling--
		}
		h.mu.Unlock()
	}()

	timer := time.NewTimer(tunnelPollTimeout)
	defer timer.Stop()

	for {
		select {
		case job := <-q:
			// Verify the caller is still waiting and mark worker pickup atomically.
			h.mu.Lock()
			inf, stillWaiting := h.inflight[job.ID]
			if stillWaiting && inf.key == key {
				inf.taken = true
				inf.takenAt = time.Now()
				if cur := h.byKey[key]; cur != nil {
					cur.busy++
				}
			} else {
				stillWaiting = false
			}
			h.mu.Unlock()
			if !stillWaiting {
				continue
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(job)
			return
		case <-doneCh:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"inference tunnel provider was revoked"}`))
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
// Ownership and job reservation are checked BEFORE reading the response body to prevent memory DoS.
func (s *Server) inferenceTunnelReply(w http.ResponseWriter, r *http.Request) {
	key, ok := s.authInferenceTunnel(w, r)
	if !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	if jobID == "" {
		http.NotFound(w, r)
		return
	}

	h := s.infTunnel
	h.mu.Lock()
	inf, exists := h.inflight[jobID]
	if !exists || inf.key != key || inf.replying {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	// Reserve this job atomically BEFORE reading up to 32 MiB from the wire.
	inf.replying = true
	h.mu.Unlock()

	// Allow up to 2 minutes to upload large inference replies over WAN links.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, tunnelMaxReplyBytes)
	body, err := io.ReadAll(r.Body)

	h.mu.Lock()
	curInf, stillThere := h.inflight[jobID]
	if stillThere && curInf == inf {
		delete(h.inflight, jobID)
		if st := h.byKey[key]; st != nil {
			if inf.taken && st.busy > 0 {
				st.busy--
			}
			st.lastReply = time.Now()
		}
	}
	h.mu.Unlock()

	if err != nil {
		if stillThere && curInf == inf {
			select {
			case inf.ch <- &tunnelReply{
				Status:      http.StatusBadGateway,
				ContentType: "text/plain; charset=utf-8",
				Body:        []byte("tunnel reply unreadable or exceeded 32 MiB limit"),
			}:
			default:
			}
		}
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

	if stillThere && curInf == inf {
		select {
		case inf.ch <- &tunnelReply{Status: status, ContentType: ct, Body: body}:
		default:
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// probeTunnelWindows runs one-shot context-window discovery when a tunnel provider's first worker
// connects so newly approved donated rigs immediately pick up max_model_len (e.g. 1M context)
// without requiring a restart or manual admin re-check.
func (s *Server) probeTunnelWindows(provID int64) {
	p, err := s.st.Provider(provID)
	if err != nil || p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = s.fillWindows(ctx, p)
}
