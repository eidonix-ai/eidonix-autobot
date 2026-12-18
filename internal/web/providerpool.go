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
// A single healthy success resets the streak.
var providerCooldowns = []time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

// slowProviderCooldowns is the progressive backoff applied when a (provider, model) pair is
// actively crawling (< slowTokPerSec on multi-second calls) or causes an agent wall-clock timeout.
var slowProviderCooldowns = []time.Duration{
	2 * time.Minute,
	5 * time.Minute,
	10 * time.Minute,
}

// pooledTurnTimeout bounds a single LLM turn on a pooled provider when at least one other peer
// exists, so a hung donor aborts and fails over mid-turn before the step's wall-clock deadline dies.
var pooledTurnTimeout = 150 * time.Second

const (
	defaultPoolWaitCap = 0 // 0 = wait until a concurrency slot frees or ctx is canceled (strict MaxConcurrent)

	healthWindowSize     = 16               // rolling window of recent outcomes per (provider, model)
	healthPriorOK        = 2                // Bayesian prior so brand-new providers start at 100 and tolerate 1 blip
	healthDegradedThresh = 70               // score < 70 demotes provider into Tier 2 (avoided while healthy peers exist)
	canaryMaxLatency     = 10 * time.Second // max acceptable latency for a 16-token inference canary to restore a degraded provider
	canaryRetryCooldown  = 5 * time.Minute  // cooldown extension when a quarantined provider fails its inference canary
	minTPSTokens         = 40               // minimum output tokens for a meaningful tok/s measurement
	minTPSElapsed        = 2 * time.Second  // minimum turn duration for a meaningful tok/s measurement
	slowTurnMinElapsed   = 30 * time.Second // turn duration above which < slowTokPerSec triggers slow-provider degradation
	slowTokPerSec        = 12.0             // output tok/s below which a multi-second turn is considered crawling
	fastTokPerSec        = 25.0             // output tok/s at or above which speed earns full 30/30 points
	floorTokPerSec       = 5.0              // output tok/s at or below which speed earns 0/30 points
	tpsEWMAAlpha         = 0.35
)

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
	fails      int
	slowStreak int
	coolUntil  time.Time
	lastErr    string
	lastBadAt  time.Time
	tpsEWMA    float64
	tpsSamples int
	outcomes   []uint8 // rolling window of recent outcomes: 1 = healthy, 0 = bad (error / slow crawl / timeout)
}

func (h *modelHealthState) pushOutcome(ok bool, now time.Time) {
	v := uint8(0)
	if ok {
		v = 1
	} else {
		h.lastBadAt = now
	}
	if len(h.outcomes) >= healthWindowSize {
		copy(h.outcomes, h.outcomes[1:])
		h.outcomes[len(h.outcomes)-1] = v
	} else {
		h.outcomes = append(h.outcomes, v)
	}
}

// score returns the 0..100 health score for this (provider, model) pair.
// Reliability accounts for up to 70 points (Bayesian smoothed over recent outcomes) and measured
// output throughput accounts for up to 30 points (25+ tok/s = 30, <=5 tok/s = 0).
// Degraded providers do NOT blindly decay back into Tier 1 on a timer; they stay quarantined
// until they pass a live inference canary (see recordCanary) or complete a fast turn.
func (h *modelHealthState) score(now time.Time) int {
	if h == nil {
		return 100
	}
	okCount := healthPriorOK
	total := healthPriorOK
	for _, v := range h.outcomes {
		total++
		if v == 1 {
			okCount++
		}
	}
	relPts := 70.0 * float64(okCount) / float64(total)

	speedPts := 30.0
	if h.tpsSamples > 0 {
		switch {
		case h.tpsEWMA >= fastTokPerSec:
			speedPts = 30.0
		case h.tpsEWMA <= floorTokPerSec:
			speedPts = 0.0
		default:
			speedPts = 30.0 * (h.tpsEWMA - floorTokPerSec) / (fastTokPerSec - floorTokPerSec)
		}
	}
	sc := int(relPts + speedPts + 0.5)
	if sc < 0 {
		sc = 0
	}
	if sc > 100 {
		sc = 100
	}
	if now.Before(h.coolUntil) && sc > 40 {
		sc = 40
	}
	return sc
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

// modelHealthSnapshot is the live health telemetry for one (provider, model) pair.
type modelHealthSnapshot struct {
	Score      int
	TokPerSec  float64
	TPSSamples int
	Samples    int
	Successes  int
	CoolUntil  time.Time
	Degraded   bool
	LastErr    string
}

// providerSnapshot is a provider's live load and health, shown on the provider settings page.
type providerSnapshot struct {
	InFlight       int
	ByModel        map[string]int
	CoolUntil      time.Time
	ModelCoolUntil map[string]time.Time
	ModelHealth    map[string]modelHealthSnapshot
	HealthScore    int     // worst active model score (0..100, default 100)
	TokPerSec      float64 // representative measured tok/s (lowest degraded or latest active)
	HasMetrics     bool    // true once any outcome or throughput sample has been recorded
	Degraded       bool
	LastErr        string
}

// providerPool tracks in-flight load, per-model round-robin order, per-model health scores,
// output throughput (tok/s EWMA), and failure/slowdown cooldowns across providers so pooled model
// refs (Provider == 0) automatically prefer fast, reliable backends and isolate degraded donors.
// Decision-head traffic on one model (e.g. GLM-5.3-Flash) never perturbs load balancing,
// round-robin order, or health/cooldown state of another model (e.g. deepseek-4.1-flash-1214)
// on the same provider.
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

// snapshot returns live load, health score, throughput, and cooldown info for provider id.
func (p *providerPool) snapshot(id int64) providerSnapshot {
	if p == nil {
		return providerSnapshot{HealthScore: 100}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.byID[id]
	if st == nil {
		return providerSnapshot{HealthScore: 100}
	}
	now := p.now()
	snap := providerSnapshot{InFlight: st.inFlight, HealthScore: 100}
	if len(st.byModel) > 0 {
		snap.ByModel = make(map[string]int, len(st.byModel))
		for k, v := range st.byModel {
			if v > 0 {
				snap.ByModel[k] = v
			}
		}
	}
	for m, h := range st.modelHealth {
		if h == nil {
			continue
		}
		sc := h.score(now)
		cooling := now.Before(h.coolUntil)
		degraded := cooling || sc < healthDegradedThresh
		okCnt := 0
		for _, v := range h.outcomes {
			if v == 1 {
				okCnt++
			}
		}
		ms := modelHealthSnapshot{
			Score:      sc,
			TokPerSec:  h.tpsEWMA,
			TPSSamples: h.tpsSamples,
			Samples:    len(h.outcomes),
			Successes:  okCnt,
			Degraded:   degraded,
		}
		if cooling {
			ms.CoolUntil = h.coolUntil
			ms.LastErr = h.lastErr
			if snap.ModelCoolUntil == nil {
				snap.ModelCoolUntil = map[string]time.Time{}
			}
			snap.ModelCoolUntil[m] = h.coolUntil
			if snap.CoolUntil.IsZero() || h.coolUntil.After(snap.CoolUntil) {
				snap.CoolUntil = h.coolUntil
				snap.LastErr = h.lastErr
			}
		} else if degraded && h.lastErr != "" {
			ms.LastErr = h.lastErr
			if snap.LastErr == "" {
				snap.LastErr = h.lastErr
			}
		}
		if len(h.outcomes) > 0 || h.tpsSamples > 0 || cooling {
			if snap.ModelHealth == nil {
				snap.ModelHealth = map[string]modelHealthSnapshot{}
			}
			snap.ModelHealth[m] = ms
			snap.HasMetrics = true
			if sc < snap.HealthScore {
				snap.HealthScore = sc
				if h.tpsSamples > 0 {
					snap.TokPerSec = h.tpsEWMA
				}
			} else if snap.TokPerSec == 0 && h.tpsSamples > 0 {
				snap.TokPerSec = h.tpsEWMA
			}
			if degraded {
				snap.Degraded = true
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
	now := p.now()
	if err == nil {
		if h := st.healthFor(model); h != nil {
			h.fails = 0
			if h.slowStreak == 0 {
				h.coolUntil = time.Time{}
				h.lastErr = ""
			}
		}
	} else if isProviderFailoverError(err) {
		h := st.ensureHealth(model)
		h.fails++
		h.pushOutcome(false, now)
		idx := min(h.fails-1, len(providerCooldowns)-1)
		cool := now.Add(providerCooldowns[idx])
		if cool.After(h.coolUntil) {
			h.coolUntil = cool
		}
		h.lastErr = err.Error()
	}
	close(p.notify)
	p.notify = make(chan struct{})
}

// recordTurn updates per-(provider, model) throughput EWMA and rolling health outcomes after a
// completed LLM turn. Returns slowDegraded=true when a multi-second turn crawled below slowTokPerSec,
// triggering a progressive slow-provider cooldown so healthy peers take over.
func (p *providerPool) recordTurn(id int64, model string, outTokens int, elapsed time.Duration, err error) bool {
	if p == nil || id == 0 || model == "" || err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	h := p.stateLocked(id).ensureHealth(model)

	measuredTPS := false
	var tps float64
	if elapsed >= minTPSElapsed && outTokens >= minTPSTokens {
		tps = float64(outTokens) / elapsed.Seconds()
		measuredTPS = true
	} else if elapsed >= slowTurnMinElapsed && outTokens > 0 {
		tps = float64(outTokens) / elapsed.Seconds()
		measuredTPS = true
	}
	if measuredTPS {
		if h.tpsSamples == 0 {
			h.tpsEWMA = tps
		} else {
			h.tpsEWMA = tpsEWMAAlpha*tps + (1-tpsEWMAAlpha)*h.tpsEWMA
		}
		h.tpsSamples++
		if elapsed >= slowTurnMinElapsed && tps < slowTokPerSec {
			h.pushOutcome(false, now)
			h.slowStreak++
			idx := min(h.slowStreak-1, len(slowProviderCooldowns)-1)
			cool := now.Add(slowProviderCooldowns[idx])
			if cool.After(h.coolUntil) {
				h.coolUntil = cool
			}
			h.lastErr = fmt.Sprintf("slow output (%.1f tok/s over %s)", tps, elapsed.Round(time.Second))
			return true
		}
		h.pushOutcome(true, now)
		h.slowStreak = 0
		h.coolUntil = time.Time{}
		h.lastErr = ""
		return false
	}
	h.pushOutcome(true, now)
	return false
}

// recordRunOutcome records an agent run's final health outcome (e.g. Met vs wall-clock Budget
// timeout) for (provider, model). A wall-clock timeout or provider failure immediately penalizes
// the provider's health score and applies slow-provider cooldown so retries land on a healthy peer.
func (p *providerPool) recordRunOutcome(id int64, model string, ok bool, reason string) {
	if p == nil || id == 0 || model == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	h := p.stateLocked(id).ensureHealth(model)
	h.pushOutcome(ok, now)
	if ok {
		if h.tpsSamples == 0 || h.tpsEWMA >= slowTokPerSec {
			h.slowStreak = 0
		}
		return
	}
	h.slowStreak++
	idx := min(h.slowStreak-1, len(slowProviderCooldowns)-1)
	cool := now.Add(slowProviderCooldowns[idx])
	if cool.After(h.coolUntil) {
		h.coolUntil = cool
	}
	if reason != "" {
		h.lastErr = reason
	}
}

// seedOutcome replays a recent historical run outcome (from SQLite on startup) into the rolling
// health window so restarts never erase a bad donor's degradation history.
func (p *providerPool) seedOutcome(id int64, model string, ok bool, at time.Time, reason string) {
	if p == nil || id == 0 || model == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.stateLocked(id).ensureHealth(model)
	h.pushOutcome(ok, at)
	if !ok && reason != "" {
		h.lastErr = reason
	}
}

// canaryTargets returns models on provider id that are currently degraded (score < threshold)
// and whose cooldown has elapsed, making them eligible for a live inference canary probe.
func (p *providerPool) canaryTargets(id int64) []string {
	if p == nil || id == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.byID[id]
	if st == nil {
		return nil
	}
	now := p.now()
	var out []string
	for m, h := range st.modelHealth {
		if h == nil || now.Before(h.coolUntil) {
			continue
		}
		if h.score(now) < healthDegradedThresh {
			out = append(out, m)
		}
	}
	return out
}

// recordCanary updates health for (provider, model) after a live inference canary probe.
// Passing in < canaryMaxLatency restores the model to healthy Tier 1; failing keeps it
// quarantined for canaryRetryCooldown so degraded donors never touch real PR traffic.
func (p *providerPool) recordCanary(id int64, model string, ok bool, elapsed time.Duration, reason string) {
	if p == nil || id == 0 || model == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	h := p.stateLocked(id).ensureHealth(model)
	if ok && elapsed < canaryMaxLatency {
		h.outcomes = nil
		h.fails = 0
		h.slowStreak = 0
		h.coolUntil = time.Time{}
		h.lastErr = ""
		h.lastBadAt = time.Time{}
		if h.tpsSamples > 0 && h.tpsEWMA < fastTokPerSec {
			h.tpsEWMA = 0
			h.tpsSamples = 0
		}
		return
	}
	h.pushOutcome(false, now)
	h.coolUntil = now.Add(canaryRetryCooldown)
	if !ok && reason != "" {
		h.lastErr = "canary failed: " + reason
	} else {
		h.lastErr = fmt.Sprintf("canary too slow (%s)", elapsed.Round(100*time.Millisecond))
	}
}

func (p *providerPool) pickLocked(eligible []store.AvailableModel, allowOverCap bool) (store.AvailableModel, bool) {
	now := p.now()
	var healthy, degraded, cooling []store.AvailableModel
	for _, c := range eligible {
		st := p.stateLocked(c.ProviderID)
		h := st.healthFor(c.Model)
		if h != nil && now.Before(h.coolUntil) {
			cooling = append(cooling, c)
		} else if h != nil && h.score(now) < healthDegradedThresh {
			degraded = append(degraded, c)
		} else {
			healthy = append(healthy, c)
		}
	}
	// Select from the highest non-empty health tier (healthy -> degraded -> cooling) so work
	// waits briefly for a healthy provider slot instead of spilling into a degraded/cooling tar pit.
	var pool []store.AvailableModel
	allDegraded, allCooling := false, false
	switch {
	case len(healthy) > 0:
		pool = healthy
	case len(degraded) > 0:
		pool = degraded
		allDegraded = true
	default:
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
		if allDegraded {
			cScore := st.healthFor(c.Model).score(now)
			bScore := bst.healthFor(best.Model).score(now)
			if cScore != bScore {
				if cScore > bScore {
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

func (m *pooledAgentModel) hasOtherCandidate(excludeID int64) bool {
	if m.srv == nil || m.ws == nil || !m.ref.Pooled() {
		return false
	}
	cands, err := m.srv.eligibleModels(m.ws, m.ref, false)
	if err != nil {
		return false
	}
	for _, c := range cands {
		if c.ProviderID != excludeID && c.Kind == store.KindOpenAI {
			return true
		}
	}
	return false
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
	turnCtx := ctx
	var turnCancel context.CancelFunc
	if pooledTurnTimeout > 0 && m.hasOtherCandidate(cand.ProviderID) {
		turnCtx, turnCancel = context.WithTimeout(ctx, pooledTurnTimeout)
	}
	start := m.pool.now()
	reply, use, err := inner.Complete(turnCtx, msgs, tools)
	elapsed := m.pool.now().Sub(start)
	turnTimedOut := turnCancel != nil && turnCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	if turnCancel != nil {
		turnCancel()
	}
	if err != nil && turnTimedOut {
		err = fmt.Errorf("provider %s timed out on turn after %s", cand.ProviderName, pooledTurnTimeout)
	}
	release(err)
	slowDegraded := m.pool.recordTurn(cand.ProviderID, cand.Model, use.Out, elapsed, err)
	if err == nil {
		if slowDegraded && m.srv != nil && m.ws != nil && m.ref.Pooled() && ctx.Err() == nil {
			m.maybeSwitchSlowProvider(ctx, cand, session, use.Out, elapsed)
		}
		return reply, use, nil
	}
	if m.srv == nil || m.ws == nil || !m.ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(err) {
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
		fCtx := ctx
		var fCancel context.CancelFunc
		if pooledTurnTimeout > 0 && len(exclude)+1 < total {
			fCtx, fCancel = context.WithTimeout(ctx, pooledTurnTimeout)
		}
		fStart := m.pool.now()
		reply, use, nextErr := nextInner.Complete(fCtx, msgs, tools)
		fElapsed := m.pool.now().Sub(fStart)
		fTimedOut := fCancel != nil && fCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		if fCancel != nil {
			fCancel()
		}
		if nextErr != nil && fTimedOut {
			nextErr = fmt.Errorf("provider %s timed out on turn after %s", nextP.Name, pooledTurnTimeout)
		}
		nextRelease(nextErr)
		m.pool.recordTurn(nextP.ID, m.ref.Model, use.Out, fElapsed, nextErr)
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

// maybeSwitchSlowProvider moves subsequent turns of an in-flight agent run off a crawling donor
// onto a healthy pooled peer so a slow node cannot run out the step's wall-clock budget.
func (m *pooledAgentModel) maybeSwitchSlowProvider(ctx context.Context, prev store.AvailableModel, session string, outTokens int, elapsed time.Duration) {
	exclude := map[int64]bool{prev.ProviderID: true}
	nextP, nextKey, nextRelease, _, err := m.srv.acquireStepModel(ctx, m.ws, m.ref, false, exclude, true)
	if err != nil {
		return
	}
	nextRelease(nil)
	if nextP.Kind != store.KindOpenAI {
		return
	}
	wireModel, recordedModel := m.srv.resolveProviderModel(nextP.ID, m.ref.Model)
	tps := 0.0
	if elapsed > 0 {
		tps = float64(outTokens) / elapsed.Seconds()
	}
	log.Printf("pooled agent (%s): switching subsequent turns of model=%s from slow provider=%d:%s (%.1f tok/s over %s) to provider=%d:%s (%s)",
		m.ws.Name, formatModelLog(recordedModel, wireModel), prev.ProviderID, prev.ProviderName, tps, elapsed.Round(time.Second), nextP.ID, nextP.Name, nextP.Owner)
	nextCand := store.AvailableModel{ProviderID: nextP.ID, ProviderName: nextP.Name, Model: m.ref.Model, MaxConcurrent: nextP.MaxConcurrent}
	nextInner := &agent.OpenAI{Endpoint: nextP.Endpoint, Key: nextKey, Model: wireModel, Session: session}
	m.mu.Lock()
	m.cand = nextCand
	m.inner = nextInner
	cb := m.onFailover
	m.mu.Unlock()
	if cb != nil {
		cb(nextP, recordedModel)
	}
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
