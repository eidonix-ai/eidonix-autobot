package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestMaintenanceModeQueuesNewWorkAllowsInFlightAndCountsActiveJobs(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}
	b := e.signIn("derek")
	tok := b.csrf()

	// Default: off, Runs page shows Maintenance mode button and 0 active jobs.
	if e.st.MaintenanceMode(ws.ID) {
		t.Fatal("maintenance mode should default to off")
	}
	code, body := b.get(ws.Path() + "/workflow-runs")
	if code != http.StatusOK || !strings.Contains(body, "Maintenance mode") || !strings.Contains(body, "0 active jobs") {
		t.Fatalf("runs page off: code=%d body=%.400s", code, body)
	}

	// Simulate one in-flight workflow holding a slot.
	p := slotPool{ws: ws.ID, discord: false}
	e.ui.slots.mu.Lock()
	e.ui.slots.take(9001, p)
	e.ui.slots.mu.Unlock()

	// Turn maintenance mode ON via HTTP POST.
	code, loc, _ := b.post(ws.Path()+"/maintenance", url.Values{
		"csrf":        {tok},
		"from":        {ws.Path() + "/workflow-runs"},
		"maintenance": {"on"},
	})
	if code != http.StatusSeeOther || loc != ws.Path()+"/workflow-runs" {
		t.Fatalf("POST maintenance on: code=%d loc=%q", code, loc)
	}
	if !e.st.MaintenanceMode(ws.ID) {
		t.Fatal("maintenance mode should be on")
	}
	if e.ui.backlogIdleFor(ws.ID, 1) {
		t.Fatal("backlogIdleFor must be false in maintenance mode")
	}

	// New runs must be queued even though free slots exist (1/3 used).
	id, queued, err := e.ui.admit(store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.PR,
		EventNode:   "ev",
		Item:        42,
		Graph:       `{"nodes":[{"id":"ev","type":"pr_ready"}]}`,
	}, []string{"ev"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	if !queued {
		t.Fatal("expected newly admitted run to be queued in maintenance mode")
	}

	// Runs page must show 1 active job still running and 1 queued.
	code, body = b.get(ws.Path() + "/workflow-runs")
	if code != http.StatusOK || !strings.Contains(body, "1 active job still running") || !strings.Contains(body, "1 queued") {
		t.Fatalf("runs page draining: code=%d body=%.600s", code, body)
	}

	// An in-flight approval waiter must still be granted a slot while maintenance mode is on,
	// while the newly queued run remains queued.
	waiterDone := make(chan bool, 1)
	go func() {
		waiterDone <- e.ui.acquireSlot(context.Background(), ws.ID, workflow.PR, 9002)
	}()
	select {
	case ok := <-waiterDone:
		if !ok {
			t.Fatal("in-flight approval waiter failed to reclaim slot during maintenance mode")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight approval waiter blocked during maintenance mode")
	}
	e.ui.dispatch(ws.ID)
	if r, _ := e.st.WorkflowRun(id); r.Status != "queued" {
		t.Fatalf("queued run started during maintenance mode: status=%q", r.Status)
	}

	// Release both in-flight slots -> banner must report 0 active jobs (safe to deploy) and still keep queued run held.
	e.ui.releaseSlot(9001)
	e.ui.releaseSlot(9002)
	if r, _ := e.st.WorkflowRun(id); r.Status != "queued" {
		t.Fatalf("queued run started when slots drained during maintenance mode: status=%q", r.Status)
	}
	code, body = b.get(ws.Path() + "/workflow-runs")
	if code != http.StatusOK || !strings.Contains(body, "0 active jobs (safe to deploy)") {
		t.Fatalf("runs page drained: code=%d body=%.600s", code, body)
	}

	// Exit maintenance mode -> queued run must immediately be claimed/dispatched.
	code, loc, _ = b.post(ws.Path()+"/maintenance", url.Values{
		"csrf":        {tok},
		"from":        {ws.Path() + "/workflow-runs"},
		"maintenance": {"off"},
	})
	if code != http.StatusSeeOther || loc != ws.Path()+"/workflow-runs" {
		t.Fatalf("POST maintenance off: code=%d loc=%q", code, loc)
	}
	if e.st.MaintenanceMode(ws.ID) {
		t.Fatal("maintenance mode should be off")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := e.st.WorkflowRun(id)
		if r != nil && r.Status != "queued" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("queued run did not dispatch after exiting maintenance mode")
}
