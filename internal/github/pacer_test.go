package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestWritePacerFIFOAndSpacing(t *testing.T) {
	var mu sync.Mutex
	var order []string
	var times []time.Time

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		order = append(order, body["body"])
		times = append(times, time.Now())
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"html_url":"https://github.com/o/r/pull/1#issuecomment-1"}`))
	}))
	defer srv.Close()

	const interval = 50 * time.Millisecond
	c := &Client{BaseURL: srv.URL, WriteInterval: interval}
	p := c.pacerFor("tok-shared")

	// Queue 4 writes sequentially so their FIFO arrival order is deterministic (1 -> 2 -> 3 -> 4).
	var wg sync.WaitGroup
	for i := 1; i <= 4; i++ {
		wg.Add(1)
		label := fmt.Sprintf("msg-%d", i)
		go func() {
			defer wg.Done()
			if _, _, err := c.Comment(context.Background(), "tok-shared", "o/r", 1, label); err != nil {
				t.Errorf("%s: %v", label, err)
			}
		}()
		// Wait until this goroutine has entered the pacer (either active for i==1 or appended to waiters for i>1).
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			p.mu.Lock()
			inQueue := p.active && (i == 1 || len(p.waiters) >= i-1)
			p.mu.Unlock()
			if inQueue {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 4 {
		t.Fatalf("expected 4 requests, got %d (%v)", len(order), order)
	}
	for i, want := range []string{"msg-1", "msg-2", "msg-3", "msg-4"} {
		if order[i] != want {
			t.Fatalf("FIFO violated: got %v, want [msg-1 msg-2 msg-3 msg-4]", order)
		}
	}
	for i := 1; i < len(times); i++ {
		gap := times[i].Sub(times[i-1])
		if gap < interval-10*time.Millisecond {
			t.Fatalf("write %d fired too soon after write %d: gap=%v want>=%v", i+1, i, gap, interval)
		}
	}
}

func TestWritePacerCancelWhileQueuedDoesNotWedge(t *testing.T) {
	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var got []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["body"] == "first" {
			close(startedFirst)
			<-releaseFirst
		}
		mu.Lock()
		got = append(got, body["body"])
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"html_url":"https://github.com/o/r/pull/1#issuecomment-1"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, WriteInterval: 20 * time.Millisecond}
	p := c.pacerFor("tok-cancel")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = c.Comment(context.Background(), "tok-cancel", "o/r", 1, "first")
	}()
	<-startedFirst

	// Enqueue second (will cancel) then third (must still complete).
	ctx2, cancel2 := context.WithCancel(context.Background())
	err2Ch := make(chan error, 1)
	go func() {
		_, _, err := c.Comment(ctx2, "tok-cancel", "o/r", 1, "second")
		err2Ch <- err
	}()
	for {
		p.mu.Lock()
		n := len(p.waiters)
		p.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	err3Ch := make(chan error, 1)
	go func() {
		_, _, err := c.Comment(context.Background(), "tok-cancel", "o/r", 1, "third")
		err3Ch <- err
	}()
	for {
		p.mu.Lock()
		n := len(p.waiters)
		p.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	cancel2()
	if err := <-err2Ch; err != context.Canceled {
		t.Fatalf("expected context.Canceled for canceled waiter, got %v", err)
	}
	close(releaseFirst)
	wg.Wait()
	if err := <-err3Ch; err != nil {
		t.Fatalf("third waiter failed after second canceled: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "first" || got[1] != "third" {
		t.Fatalf("expected [first third], got %v", got)
	}
}

func TestSecondaryRateLimit403IsTransientAndHonorsRetryAfter(t *testing.T) {
	calls := 0
	var t1, t2 time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			t1 = time.Now()
			w.Header().Set("X-RateLimit-Remaining", "4500")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
			return
		}
		t2 = time.Now()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":2,"html_url":"https://github.com/o/r/pull/1#issuecomment-2"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, WriteInterval: 20 * time.Millisecond}
	_, _, err := c.Comment(context.Background(), "tok-rl", "o/r", 1, "one")
	if err == nil || !IsTransient(err) {
		t.Fatalf("expected transient error on 403 secondary rate limit, got %v", err)
	}
	if _, _, err := c.Comment(context.Background(), "tok-rl", "o/r", 1, "two"); err != nil {
		t.Fatalf("second write failed: %v", err)
	}
	if gap := t2.Sub(t1); gap < 900*time.Millisecond {
		t.Fatalf("expected Retry-After=1s pushback between writes, got %v", gap)
	}
}
