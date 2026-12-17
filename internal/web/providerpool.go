package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// providerCooldowns is the exponential backoff applied to a (provider, model) pair after consecutive
// provider-side failures (429, 5xx, timeout, connection error, or donor 401/403/404 misconfiguration).
// A single success resets the streak.
var providerCooldowns = []time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

const defaultPoolWaitCap = 0 // 0 = wait until a concurrency slot frees or ctx is canceled (strict MaxConcurrent)

// isProviderFailoverError reports whether err indicates a provider-side failure where failing over
// to another healthy backend in the pool is safe and appropriate. This covers both transient errors
// (429, 5xx, timeouts, network errors) and downstream/donor configuration failures (e.g. a donor's
// connector rejecting an allowlist with 403 ALLOWED_MODELS, 401 bad local key, or 404 model gone).
// Context cancellations and prompt-level 400 Bad Request errors return false.
func isProviderFailoverError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if agent.IsTransientError(err) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, marker := range []string{
		"answered 401",
		"answered 403",
		"answered 404",
		"answered 405",
		"answered 408",
		"answered 422",
		"allowed_models",
		"not in local",
		"model not found",
		"unknown model",
		"does not exist",
		"local backend unreachable",
		"no tunnel",
		"connector",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

type modelHealthState struct {
	fails     int
	coolUntil time.Time
	lastErr   string
}

type providerState struct {
	inFlight       int
	byModel        map[string]int
	lastSeqByModel map[string]uint64
	modelHealth    map[string]*modelHealthState
}

func (st *providerState) healthFor(model string) *modelHealthState {
	if st.modelHealth == nil {
		return nil
	}
	return st.modelHealth[model]
}

func (st *providerState) ensureHealth(model string) *modelHealthState {
	if st.modelHealth == nil {
		st.modelHealth = map[string]*modelHealthState{}
	}
	h := st.modelHealth[model]
	if h == nil {
		h = &modelHealthState{}
		st.modelHealth[model] = h
	}
	return h
}

// providerSnapshot is a provider's live load and health, shown on the provider settings page.
type providerSnapshot struct {
	InFlight       int
	ByModel        map[string]int
	CoolUntil      time.Time
	ModelCoolUntil map[string]time.Time
	LastErr        string
}

// providerPool tracks in-flight load, per-model round-robin order, and per-model failure cooldowns
// across providers so pooled model refs (Provider == 0) distribute traffic evenly and fail over
// cleanly. Decision-head traffic on one model (e.g. GLM-5.3-Flash) never perturbs load balancing,
// round-robin order, or cooldown health of another model (e.g. deepseek-4.1-flash-1214) on the
// same provider.
type providerPool struct {
	mu      sync.Mutex
	now     func() time.Time
	waitCap time.Duration
	seq     uint64
	byID    map[int64]*providerState
	notify  chan struct{}
}

func newProviderPool() *providerPool {
	return &providerPool{
		now:     time.Now,
		waitCap: defaultPoolWaitCap,
		byID:    map[int64]*providerState{},
		notify:  make(chan struct{}),
	}
}

func (p *providerPool) stateLocked(id int64) *providerState {
	st := p.byID[id]
	if st == nil {
		st = &providerState{}
		p.byID[id] = st
	}
	return st
}

// snapshot returns live load and cooldown info for provider id.
func (p *providerPool) snapshot(id int64) providerSnapshot {
	if p == nil {
		return providerSnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.byID[id]
	if st == nil {
		return providerSnapshot{}
	}
	now := p.now()
	snap := providerSnapshot{InFlight: st.inFlight}
	if len(st.byModel) > 0 {
		snap.ByModel = make(map[string]int, len(st.byModel))
		for k, v := range st.byModel {
			if v > 0 {
				snap.ByModel[k] = v
			}
		}
	}
	for m, h := range st.modelHealth {
		if h != nil && now.Before(h.coolUntil) {
			if snap.ModelCoolUntil == nil {
				snap.ModelCoolUntil = map[string]time.Time{}
			}
			snap.ModelCoolUntil[m] = h.coolUntil
			if snap.CoolUntil.IsZero() || h.coolUntil.After(snap.CoolUntil) {
				snap.CoolUntil = h.coolUntil
				snap.LastErr = h.lastErr
			}
		}
	}
	return snap
}

var errNoEligibleProvider = errors.New("no eligible provider available")

// acquire picks the best eligible provider (healthy first, respecting MaxConcurrent when possible,
// least in-flight for the requested model, per-model round-robin on ties) and returns a release
// callback that updates load and health.
func (p *providerPool) acquire(ctx context.Context, candidates []store.AvailableModel, exclude map[int64]bool) (store.AvailableModel, func(error), error) {
	var eligible []store.AvailableModel
	for _, c := range candidates {
		if !exclude[c.ProviderID] {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return store.AvailableModel{}, nil, errNoEligibleProvider
	}

	var deadline <-chan time.Time
	for {
		p.mu.Lock()
		chosen, ok := p.pickLocked(eligible, false)
		if ok {
			release := p.claimLocked(chosen.ProviderID, chosen.Model)
			p.mu.Unlock()
			return chosen, release, nil
		}
		ch := p.notify
		waitCap := p.waitCap
		p.mu.Unlock()

		if deadline == nil && waitCap > 0 {
			timer := time.NewTimer(waitCap)
			defer timer.Stop()
			deadline = timer.C
		}

		select {
		case <-ctx.Done():
			return store.AvailableModel{}, nil, ctx.Err()
		case <-ch:
			continue
		case <-deadline:
			p.mu.Lock()
			chosen, _ := p.pickLocked(eligible, true)
			release := p.claimLocked(chosen.ProviderID, chosen.Model)
			p.mu.Unlock()
			return chosen, release, nil
		}
	}
}

func (p *providerPool) claimLocked(id int64, model string) func(error) {
	st := p.stateLocked(id)
	st.inFlight++
	if model != "" {
		if st.byModel == nil {
			st.byModel = map[string]int{}
		}
		st.byModel[model]++
	}
	p.seq++
	if st.lastSeqByModel == nil {
		st.lastSeqByModel = map[string]uint64{}
	}
	st.lastSeqByModel[model] = p.seq
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			p.release(id, model, err)
		})
	}
}

func (p *providerPool) release(id int64, model string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(id)
	if st.inFlight > 0 {
		st.inFlight--
	}
	if model != "" && st.byModel[model] > 0 {
		st.byModel[model]--
		if st.byModel[model] == 0 {
			delete(st.byModel, model)
		}
	}
	if err == nil {
		if h := st.healthFor(model); h != nil {
			h.fails = 0
			h.coolUntil = time.Time{}
			h.lastErr = ""
		}
	} else if isProviderFailoverError(err) {
		h := st.ensureHealth(model)
		h.fails++
		idx := min(h.fails-1, len(providerCooldowns)-1)
		h.coolUntil = p.now().Add(providerCooldowns[idx])
		h.lastErr = err.Error()
	}
	close(p.notify)
	p.notify = make(chan struct{})
}

func (p *providerPool) pickLocked(eligible []store.AvailableModel, allowOverCap bool) (store.AvailableModel, bool) {
	now := p.now()
	var healthy, cooling []store.AvailableModel
	for _, c := range eligible {
		st := p.stateLocked(c.ProviderID)
		h := st.healthFor(c.Model)
		if h != nil && now.Before(h.coolUntil) {
			cooling = append(cooling, c)
		} else {
			healthy = append(healthy, c)
		}
	}
	pool := healthy
	allCooling := false
	if len(pool) == 0 {
		pool = cooling
		allCooling = true
	}

	var best store.AvailableModel
	found := false
	for _, c := range pool {
		st := p.stateLocked(c.ProviderID)
		if !allowOverCap && c.MaxConcurrent > 0 && st.inFlight >= c.MaxConcurrent {
			continue
		}
		if !found {
			best, found = c, true
			continue
		}
		bst := p.stateLocked(best.ProviderID)
		if allCooling {
			ch := st.healthFor(c.Model)
			bh := bst.healthFor(best.Model)
			var cCool, bCool time.Time
			if ch != nil {
				cCool = ch.coolUntil
			}
			if bh != nil {
				bCool = bh.coolUntil
			}
			if !cCool.Equal(bCool) {
				if cCool.Before(bCool) {
					best = c
				}
				continue
			}
		}
		// Compare model-specific load and per-model round-robin sequence so decision heads
		// (e.g. GLM-5.3-Flash) on a shared provider never skew routing for another model.
		cModelLoad := st.byModel[c.Model]
		bModelLoad := bst.byModel[best.Model]
		if cModelLoad != bModelLoad {
			if cModelLoad < bModelLoad {
				best = c
			}
			continue
		}
		cSeq := st.lastSeqByModel[c.Model]
		bSeq := bst.lastSeqByModel[best.Model]
		if cSeq != bSeq {
			if cSeq < bSeq {
				best = c
			}
			continue
		}
		if c.ProviderID < best.ProviderID {
			best = c
		}
	}
	return best, found
}

// eligibleModels lists the workspace's available providers matching ref (all matching providers when
// ref.Pooled(), or the single pinned provider when ref.Provider > 0).
func (s *Server) eligibleModels(ws *store.Workspace, ref workflow.ModelRef, decisions bool) ([]store.AvailableModel, error) {
	all, err := s.st.AvailableModels(ws.ID)
	if err != nil {
		return nil, err
	}
	var out []store.AvailableModel
	for _, a := range all {
		if a.Model != ref.Model || !usable(a, decisions) {
			continue
		}
		if ref.Pooled() || a.ProviderID == ref.Provider {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		if decisions {
			return nil, errors.New("choose one of this workspace's decision models")
		}
		return nil, errors.New("choose one of this workspace's text models")
	}
	// When pooling across multiple providers:
	// 1. Skip outbound tunnel providers whose connector is offline.
	// 2. Skip any provider whose latest live /v1/models probe failed (e.g. tunnel connector is
	//    still up, but the donor's local GPU server behind it is stopped / returning 502).
	// In both cases, only drop unhealthy candidates when at least one healthy provider remains.
	if ref.Pooled() && len(out) > 1 {
		if s.infTunnel != nil {
			var online []store.AvailableModel
			for _, a := range out {
				if !a.IsTunnel || s.infTunnel.OnlineWorkers(a.ProviderID) > 0 {
					online = append(online, a)
				}
			}
			if len(online) > 0 {
				out = online
			}
		}
		if len(out) > 1 {
			var probeOK []store.AvailableModel
			for _, a := range out {
				probe, ok := s.getLiveModels(a.ProviderID)
				if !ok || probe.Err == "" {
					probeOK = append(probeOK, a)
				}
			}
			if len(probeOK) > 0 {
				out = probeOK
			}
		}
	}
	return out, nil
}

// acquireStepModel chooses a provider for ref (pooled or pinned), acquires a concurrency slot in
// s.pool, and returns the provider, decrypted API key, release callback, and total candidate count.
func (s *Server) acquireStepModel(ctx context.Context, ws *store.Workspace, ref workflow.ModelRef, decisions bool, exclude map[int64]bool, openaiOnly bool) (*store.Provider, string, func(error), int, error) {
	candidates, err := s.eligibleModels(ws, ref, decisions)
	if err != nil {
		return nil, "", nil, 0, err
	}
	if openaiOnly && ref.Pooled() {
		var compat []store.AvailableModel
		for _, c := range candidates {
			if c.Kind == store.KindOpenAI {
				compat = append(compat, c)
			}
		}
		if len(compat) > 0 {
			candidates = compat
		}
	}
	chosen, release, err := s.pool.acquire(ctx, candidates, exclude)
	if err != nil {
		return nil, "", nil, len(candidates), err
	}
	p, err := s.st.Provider(chosen.ProviderID)
	if err != nil {
		release(nil)
		return nil, "", nil, len(candidates), err
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil {
		release(nil)
		return nil, "", nil, len(candidates), err
	}
	return p, key, release, len(candidates), nil
}

// pooledAgentModel wraps an agent.Model so every individual LLM HTTP request (main agent turns,
// closing writer turns, and sub-agent turns) acquires and releases a concurrency slot in pool
// strictly for the duration of the HTTP request — never while idle on GitHub reads, sandboxes, or tools.
// When ref is pooled and the current provider returns a provider-side error (transient 5xx/429/timeout
// OR downstream donor rejection like 403 ALLOWED_MODELS / 502 backend unreachable), pooledAgentModel
// cools down the failing provider and automatically fails over to the next healthy pooled provider.
type pooledAgentModel struct {
	srv        *Server
	ws         *store.Workspace
	ref        workflow.ModelRef
	pool       *providerPool
	mu         sync.Mutex
	cand       store.AvailableModel
	inner      agent.Model
	session    string
	onFailover func(p *store.Provider, recordedModel string)
}

func (s *Server) newPooledAgentModel(ws *store.Workspace, ref workflow.ModelRef, p *store.Provider, key, wireModel, session string) *pooledAgentModel {
	cand := store.AvailableModel{ProviderID: p.ID, ProviderName: p.Name, Model: ref.Model, MaxConcurrent: p.MaxConcurrent}
	return &pooledAgentModel{
		srv:     s,
		ws:      ws,
		ref:     ref,
		pool:    s.pool,
		cand:    cand,
		inner:   &agent.OpenAI{Endpoint: p.Endpoint, Key: key, Model: wireModel, Session: session},
		session: session,
	}
}

func (m *pooledAgentModel) SetSession(session string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.session = session
	if oa, ok := m.inner.(*agent.OpenAI); ok {
		oa.Session = session
	}
}

func (m *pooledAgentModel) SetOnFailover(fn func(p *store.Provider, recordedModel string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onFailover = fn
}

func (m *pooledAgentModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	m.mu.Lock()
	cand := m.cand
	inner := m.inner
	session := m.session
	m.mu.Unlock()

	if m.pool == nil {
		return inner.Complete(ctx, msgs, tools)
	}
	_, release, err := m.pool.acquire(ctx, []store.AvailableModel{cand}, nil)
	if err != nil {
		return agent.Message{}, agent.Usage{}, err
	}
	reply, use, err := inner.Complete(ctx, msgs, tools)
	release(err)
	if err == nil || m.srv == nil || m.ws == nil || !m.ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(err) {
		return reply, use, err
	}

	// Sticky provider failed with a provider-side error; fail over to the next healthy pooled backend.
	exclude := map[int64]bool{cand.ProviderID: true}
	lastErr := err
	for attempt := 0; attempt < 3; attempt++ {
		nextP, nextKey, nextRelease, total, aerr := m.srv.acquireStepModel(ctx, m.ws, m.ref, false, exclude, true)
		if aerr != nil {
			return agent.Message{}, agent.Usage{}, lastErr
		}
		if nextP.Kind != store.KindOpenAI {
			nextRelease(nil)
			exclude[nextP.ID] = true
			continue
		}
		wireModel, recordedModel := m.srv.resolveProviderModel(nextP.ID, m.ref.Model)
		log.Printf("pooled agent (%s): failing over model=%s from provider=%d:%s to provider=%d:%s (%s) after error: %v",
			m.ws.Name, formatModelLog(recordedModel, wireModel), cand.ProviderID, cand.ProviderName, nextP.ID, nextP.Name, nextP.Owner, lastErr)
		nextInner := &agent.OpenAI{Endpoint: nextP.Endpoint, Key: nextKey, Model: wireModel, Session: session}
		reply, use, nextErr := nextInner.Complete(ctx, msgs, tools)
		nextRelease(nextErr)
		if nextErr == nil {
			nextCand := store.AvailableModel{ProviderID: nextP.ID, ProviderName: nextP.Name, Model: m.ref.Model, MaxConcurrent: nextP.MaxConcurrent}
			m.mu.Lock()
			m.cand = nextCand
			m.inner = nextInner
			cb := m.onFailover
			m.mu.Unlock()
			if cb != nil {
				cb(nextP, recordedModel)
			}
			return reply, use, nil
		}
		lastErr = nextErr
		log.Printf("pooled agent (%s): failover provider=%d:%s failed: %v", m.ws.Name, nextP.ID, nextP.Name, nextErr)
		if ctx.Err() != nil || !isProviderFailoverError(nextErr) || len(exclude)+1 >= total {
			return agent.Message{}, agent.Usage{}, lastErr
		}
		exclude[nextP.ID] = true
	}
	return agent.Message{}, agent.Usage{}, lastErr
}

// runDecisionWithFailover executes a decision/classify/verify call against ref, automatically
// failing over to up to 3 distinct healthy providers on provider-side errors when ref is pooled.
func (s *Server) runDecisionWithFailover(ctx context.Context, ws *store.Workspace, ref workflow.ModelRef, op string, call func(p *store.Provider, key, wireModel string) error) (*store.Provider, error) {
	exclude := map[int64]bool{}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		p, key, release, total, err := s.acquireStepModel(ctx, ws, ref, true, exclude, false)
		if err != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, err
		}
		wireModel, recordedModel := s.resolveProviderModel(p.ID, ref.Model)
		err = call(p, key, wireModel)
		release(err)
		if err == nil {
			log.Printf("%s (%s): model=%s provider=%d:%s (%s)", op, ws.Name, formatModelLog(recordedModel, wireModel), p.ID, p.Name, p.Owner)
			return p, nil
		}
		lastErr = err
		log.Printf("%s (%s): model=%s provider=%d:%s (%s) failed: %v", op, ws.Name, formatModelLog(recordedModel, wireModel), p.ID, p.Name, p.Owner, err)
		if !ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(err) || attempt+1 >= total {
			return p, err
		}
		exclude[p.ID] = true
		log.Printf("%s (%s): failing over pooled model=%s after provider=%d:%s error", op, ws.Name, ref.Model, p.ID, p.Name)
	}
	return nil, fmt.Errorf("all pooled providers failed: %w", lastErr)
}
