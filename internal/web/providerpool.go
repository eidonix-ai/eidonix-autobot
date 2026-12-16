package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// providerCooldowns is the exponential backoff applied to a provider after consecutive transient
// failures (429, 5xx, timeout, connection error). A single success resets the streak.
var providerCooldowns = []time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

const defaultPoolWaitCap = 0 // 0 = wait until a concurrency slot frees or ctx is canceled (strict MaxConcurrent)

type providerState struct {
	inFlight  int
	byModel   map[string]int
	lastSeq   uint64
	fails     int
	coolUntil time.Time
	lastErr   string
}

// providerSnapshot is a provider's live load and health, shown on the provider settings page.
type providerSnapshot struct {
	InFlight  int
	ByModel   map[string]int
	CoolUntil time.Time
	LastErr   string
}

// providerPool tracks in-flight load, round-robin order, and transient-failure cooldowns across
// providers so pooled model refs (Provider == 0) distribute traffic evenly and fail over cleanly.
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
	snap := providerSnapshot{InFlight: st.inFlight}
	if len(st.byModel) > 0 {
		snap.ByModel = make(map[string]int, len(st.byModel))
		for k, v := range st.byModel {
			if v > 0 {
				snap.ByModel[k] = v
			}
		}
	}
	if p.now().Before(st.coolUntil) {
		snap.CoolUntil = st.coolUntil
		snap.LastErr = st.lastErr
	}
	return snap
}

var errNoEligibleProvider = errors.New("no eligible provider available")

// acquire picks the best eligible provider (healthy first, respecting MaxConcurrent when possible,
// least in-flight, round-robin on ties) and returns a release callback that updates load and health.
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
	st.lastSeq = p.seq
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
		st.fails = 0
		st.coolUntil = time.Time{}
		st.lastErr = ""
	} else if agent.IsTransientError(err) {
		st.fails++
		idx := min(st.fails-1, len(providerCooldowns)-1)
		st.coolUntil = p.now().Add(providerCooldowns[idx])
		st.lastErr = err.Error()
	}
	close(p.notify)
	p.notify = make(chan struct{})
}

func (p *providerPool) pickLocked(eligible []store.AvailableModel, allowOverCap bool) (store.AvailableModel, bool) {
	now := p.now()
	var healthy, cooling []store.AvailableModel
	for _, c := range eligible {
		st := p.stateLocked(c.ProviderID)
		if now.Before(st.coolUntil) {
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
		if allCooling && !st.coolUntil.Equal(bst.coolUntil) {
			if st.coolUntil.Before(bst.coolUntil) {
				best = c
			}
			continue
		}
		if st.inFlight != bst.inFlight {
			if st.inFlight < bst.inFlight {
				best = c
			}
			continue
		}
		if st.lastSeq != bst.lastSeq {
			if st.lastSeq < bst.lastSeq {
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
	// When pooling across multiple providers, skip outbound tunnel providers whose connector is
	// currently offline so stopping a donor server fails over instantaneously with zero 503s.
	if ref.Pooled() && s.infTunnel != nil && len(out) > 1 {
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
type pooledAgentModel struct {
	pool  *providerPool
	cand  store.AvailableModel
	inner agent.Model
}

func (m *pooledAgentModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	if m.pool == nil {
		return m.inner.Complete(ctx, msgs, tools)
	}
	_, release, err := m.pool.acquire(ctx, []store.AvailableModel{m.cand}, nil)
	if err != nil {
		return agent.Message{}, agent.Usage{}, err
	}
	reply, use, err := m.inner.Complete(ctx, msgs, tools)
	release(err)
	return reply, use, err
}

// runDecisionWithFailover executes a decision/classify/verify call against ref, automatically
// failing over to up to 3 distinct healthy providers on transient errors when ref is pooled.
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
		if !ref.Pooled() || ctx.Err() != nil || !agent.IsTransientError(err) || attempt+1 >= total {
			return p, err
		}
		exclude[p.ID] = true
		log.Printf("%s (%s): failing over pooled model=%s after provider=%d:%s error", op, ws.Name, ref.Model, p.ID, p.Name)
	}
	return nil, fmt.Errorf("all pooled providers failed: %w", lastErr)
}
