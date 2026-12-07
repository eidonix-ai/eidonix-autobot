package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultWriteInterval = 2 * time.Second

// writePacer enforces a strict FIFO queue and minimum inter-request spacing for mutating GitHub API
// calls sharing the same token, preventing GitHub secondary (abuse) rate limits during bursts.
type writePacer struct {
	mu          sync.Mutex
	active      bool
	nextAllowed time.Time
	waiters     []chan struct{}
}

func (c *Client) effectiveWriteInterval() time.Duration {
	if c.WriteInterval > 0 {
		return c.WriteInterval
	}
	if c.WriteInterval < 0 {
		return 0
	}
	if c.BaseURL != "" {
		// Mock/test HTTP servers run unthrottled unless WriteInterval is explicitly configured.
		return 0
	}
	return defaultWriteInterval
}

func tokenPacerKey(token string) string {
	if token == "" {
		return "anon"
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func (c *Client) pacerFor(token string) *writePacer {
	key := tokenPacerKey(token)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writePacers == nil {
		c.writePacers = map[string]*writePacer{}
	}
	p := c.writePacers[key]
	if p == nil {
		p = &writePacer{}
		c.writePacers[key] = p
	}
	return p
}

// acquireWriteSlot blocks in strict FIFO order until it is this caller's turn and the per-token
// spacing window has elapsed. The returned release function MUST be called after the HTTP request
// completes; passing a positive retryAfter pushes back subsequent queued writes cleanly.
func (c *Client) acquireWriteSlot(ctx context.Context, token string) (func(retryAfter time.Duration), error) {
	interval := c.effectiveWriteInterval()
	if interval <= 0 {
		return func(time.Duration) {}, nil
	}
	p := c.pacerFor(token)

	p.mu.Lock()
	if p.active {
		ch := make(chan struct{})
		p.waiters = append(p.waiters, ch)
		p.mu.Unlock()

		select {
		case <-ch:
			// Ownership of p.active was handed directly to us by the previous holder.
		case <-ctx.Done():
			p.mu.Lock()
			removed := false
			for i, w := range p.waiters {
				if w == ch {
					p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
					removed = true
					break
				}
			}
			p.mu.Unlock()
			if !removed {
				// Previous holder already closed ch and transferred ownership to us; pass baton on.
				p.handOff(0)
			}
			return nil, ctx.Err()
		}
	} else {
		p.active = true
		p.mu.Unlock()
	}

	p.mu.Lock()
	wait := time.Until(p.nextAllowed)
	p.mu.Unlock()

	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			p.handOff(0)
			return nil, ctx.Err()
		}
	}

	var once sync.Once
	return func(retryAfter time.Duration) {
		once.Do(func() {
			delay := interval
			if retryAfter > delay {
				delay = retryAfter
			}
			p.handOff(delay)
		})
	}, nil
}

func (p *writePacer) handOff(delay time.Duration) {
	p.mu.Lock()
	if delay > 0 {
		if target := time.Now().Add(delay); target.After(p.nextAllowed) {
			p.nextAllowed = target
		}
	}
	if len(p.waiters) > 0 {
		next := p.waiters[0]
		p.waiters = p.waiters[1:]
		close(next)
	} else {
		p.active = false
	}
	p.mu.Unlock()
}

// parseRetryAfter extracts a Retry-After duration (seconds or HTTP-date) from a GitHub response.
func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(raw); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

func isSecondaryRateLimit(status int, h http.Header, message string) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	if h != nil && (h.Get("X-RateLimit-Remaining") == "0" || strings.TrimSpace(h.Get("Retry-After")) != "") {
		return true
	}
	low := strings.ToLower(message)
	return strings.Contains(low, "secondary rate limit") || strings.Contains(low, "rate limit") || strings.Contains(low, "abuse detection")
}
