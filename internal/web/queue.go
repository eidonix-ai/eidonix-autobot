package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// retryBackoffs is the backoff schedule when a workflow run hits a transient GitHub failure
// (5xx, rate limit, or network/timeout error): 1m, 5m, 20m, 60m, then permanently fail.
// Between attempts the run returns to the queue and releases its slot so other runs keep moving.
var retryBackoffs = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	20 * time.Minute,
	60 * time.Minute,
}

func formatRetryWait(d time.Duration) string {
	if d <= 0 {
		return "now"
	}
	if d >= time.Minute {
		return fmt.Sprintf("%dm", int((d+30*time.Second)/time.Minute))
	}
	return d.Round(time.Second).String()
}

// A workspace runs at most so many workflow runs at once (Derek, 2026-11-24: "max jobs"; the
// workspace's Settings say how many, 3 unless changed). A run counts against the limit while it
// goes on, except while its only unfinished work is steps waiting for a person's answer: a
// 24-hour approval does not block other runs. A run over the limit is recorded as queued and does
// not start; queued runs start oldest first as slots free up, when a run ends, is stopped, or
// begins to wait only for approvals, when the limit is raised, and every queueEvery as a safety net.
//
// The slots are kept in memory, by the Server: a restart empties them. Runs that were queued stay
// queued in the database and start once Autobot is up (RunQueue); a run that was waiting for a
// person resumes without a slot and takes one when its answer lets it go on.

// queueEvery is how often the queue is looked at though nothing told it to start.
var queueEvery = 30 * time.Second

// maxDiscordRuns is how many Discord mention runs of one workspace may run at once, in a separate
// pool from the workspace's PR/Issue "Runs at once" limit so quick Discord replies never wait
// behind long PR or Issue reviews.
var maxDiscordRuns = 2

// slotPool identifies one independent concurrency pool: PR/Issue runs vs Discord mention runs.
type slotPool struct {
	ws      int64
	discord bool
}

// slotWaiter is a run that has had a slot and needs one again: its approval was answered.
type slotWaiter struct {
	run  int64
	pool slotPool
	ready chan struct{}
}

// slots are the runs that count against their pool's limit, by run id.
type slots struct {
	mu      sync.Mutex
	held    map[int64]slotPool
	waiters []*slotWaiter // oldest first
}

// used is how many runs in a pool hold a slot. The caller holds the mutex.
func (k *slots) used(p slotPool) int {
	n := 0
	for _, h := range k.held {
		if h == p {
			n++
		}
	}
	return n
}

// take records a run as holding a slot in p. The caller holds the mutex.
func (k *slots) take(run int64, p slotPool) {
	if k.held == nil {
		k.held = map[int64]slotPool{}
	}
	k.held[run] = p
}

// waiting says whether a run in p waits for a slot. The caller holds the mutex.
func (k *slots) waiting(p slotPool) bool {
	return slices.ContainsFunc(k.waiters, func(w *slotWaiter) bool { return w.pool == p })
}

func (s *Server) poolLimit(p slotPool) int {
	if p.discord {
		return maxDiscordRuns
	}
	return s.st.MaxRuns(p.ws)
}

// nodeNeedsSlot reports whether executing node n requires a workspace compute slot.
// Only heavy multi-turn tool-using local agents consume a workspace slot; instant routing/action
// blocks, Classify, Decision, no-tools summaries, ExternalReview, Approval, and machine-bound
// test steps run slot-free (still bounded by providerPool MaxConcurrent and per-machine queues).
func nodeNeedsSlot(n workflow.Node, kind string) bool {
	if n.Type != workflow.Agent {
		return false
	}
	a, err := workflow.AgentSettingsOf(n, kind)
	if err != nil {
		return true
	}
	return !a.UsesAnyHardware() && !a.NoTools
}

// graphNeedsSlot reports whether any node reachable from eventNode in graphJSON requires a
// workspace compute slot. Lightweight zero-slot runs (e.g., PR Conflict, PR Draft) skip the
// heavy-review queue entirely so they never stall behind multi-minute reviews.
func graphNeedsSlot(graphJSON, eventNode, kind string) bool {
	if strings.TrimSpace(graphJSON) == "" {
		return true
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(graphJSON), &g); err != nil {
		return true
	}
	byID := make(map[string]workflow.Node, len(g.Nodes))
	for _, n := range g.Nodes {
		byID[n.ID] = n
	}
	if eventNode == "" {
		for _, n := range g.Nodes {
			if nodeNeedsSlot(n, kind) {
				return true
			}
		}
		return false
	}
	adj := map[string][]string{}
	for _, l := range g.Links {
		adj[l.From] = append(adj[l.From], l.To)
	}
	seen := map[string]bool{eventNode: true}
	queue := []string{eventNode}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if n, ok := byID[cur]; ok && nodeNeedsSlot(n, kind) {
			return true
		}
		for _, nxt := range adj[cur] {
			if !seen[nxt] {
				seen[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return false
}

// admit records a new run: running, with a slot, when its pool has one free and nothing waits
// for it; otherwise queued. Runs whose reachable subgraph contains no heavy tool-using agent
// start immediately without consuming a workspace slot (unless maintenance mode is active).
func (s *Server) admit(r store.WorkflowRun, nodes []string, by *store.User) (id int64, queued bool, err error) {
	p := slotPool{ws: r.WorkspaceID, discord: r.Kind == workflow.Discord}
	needsSlot := graphNeedsSlot(r.Graph, r.EventNode, r.Kind)
	k := &s.slots
	k.mu.Lock()
	defer k.mu.Unlock()
	paused := s.st.MaintenanceMode(p.ws)
	if !needsSlot && !paused {
		if id, err = s.st.StartWorkflowRun(r, nodes, by); err != nil {
			return 0, false, err
		}
		return id, false, nil
	}
	ahead, err := s.st.QueuedRunsFor(p.ws, p.discord)
	free := !paused && err == nil && len(ahead) == 0 && !k.waiting(p) && k.used(p) < s.poolLimit(p)
	if !free {
		r.Status = "queued"
	}
	if id, err = s.st.StartWorkflowRun(r, nodes, by); err != nil {
		return 0, false, err
	}
	if free {
		k.take(id, p)
	}
	return id, !free, nil
}

// holdsSlot says whether a run holds a slot.
func (s *Server) holdsSlot(run int64) bool {
	s.slots.mu.Lock()
	defer s.slots.mu.Unlock()
	_, ok := s.slots.held[run]
	return ok
}

// prSlotUsage returns how many PR/Issue compute slots are held, the workspace cap, and how many
// resumed runs are currently waiting for a compute slot.
func (s *Server) prSlotUsage(ws int64) (used, limit, waiting int) {
	p := slotPool{ws: ws, discord: false}
	s.slots.mu.Lock()
	used = s.slots.used(p)
	for _, w := range s.slots.waiters {
		if w.pool == p {
			waiting++
		}
	}
	s.slots.mu.Unlock()
	limit = s.st.MaxRuns(ws)
	return used, limit, waiting
}

// releaseSlot gives a run's slot back, if it holds one, and starts what that lets start.
func (s *Server) releaseSlot(run int64) {
	k := &s.slots
	k.mu.Lock()
	p, ok := k.held[run]
	delete(k.held, run)
	k.mu.Unlock()
	if ok {
		s.dispatchPool(p)
	}
}

// acquireSlot waits until a run that gave its slot up (it was waiting for approvals) may hold one
// again. It reports false when the run's context ended first.
func (s *Server) acquireSlot(ctx context.Context, ws int64, kind string, run int64) bool {
	p := slotPool{ws: ws, discord: kind == workflow.Discord}
	k := &s.slots
	k.mu.Lock()
	if _, ok := k.held[run]; ok {
		k.mu.Unlock()
		return true
	}
	if !k.waiting(p) && k.used(p) < s.poolLimit(p) {
		k.take(run, p)
		k.mu.Unlock()
		return true
	}
	w := &slotWaiter{run: run, pool: p, ready: make(chan struct{})}
	k.waiters = append(k.waiters, w)
	k.mu.Unlock()
	select {
	case <-w.ready:
		return true
	case <-ctx.Done():
		k.mu.Lock()
		k.waiters = slices.DeleteFunc(k.waiters, func(o *slotWaiter) bool { return o == w })
		k.mu.Unlock() // a slot granted at the same moment is given back when the run ends
		return false
	}
}

// dispatch starts queued runs in both the workspace's PR/Issue pool and its Discord pool.
func (s *Server) dispatch(ws int64) {
	s.dispatchPool(slotPool{ws: ws, discord: false})
	s.dispatchPool(slotPool{ws: ws, discord: true})
}

// dispatchPool gives a pool's free slots to those waiting for one, then to its queued runs,
// oldest first, and starts those.
func (s *Server) dispatchPool(p slotPool) {
	k := &s.slots
	var start []int64
	k.mu.Lock()
	limit := s.poolLimit(p)
fill:
	for k.used(p) < limit {
		for i, w := range k.waiters {
			if w.pool == p {
				k.waiters = slices.Delete(k.waiters, i, i+1)
				k.take(w.run, p)
				close(w.ready)
				continue fill
			}
		}
		if s.st.MaintenanceMode(p.ws) {
			break
		}
		queued, err := s.st.QueuedRunsFor(p.ws, p.discord)
		if err != nil {
			log.Printf("workflow queue: %v", err)
			break
		}
		for _, id := range queued {
			claimed, err := s.st.ClaimQueuedRun(id) // not one a person has just stopped
			if err != nil {
				log.Printf("workflow queue: run %d: %v", id, err)
				break fill
			}
			if claimed {
				k.take(id, p)
				start = append(start, id)
				continue fill
			}
		}
		break
	}
	k.mu.Unlock()
	for _, id := range start {
		go s.startQueued(id)
	}
}

// startQueued starts a run that has been given a slot, from the state it was queued in.
// Fresh (non-dry-run, non-retry) queued runs automatically adopt the workspace's latest live canvas
// if it changed while they waited in the queue (and still contains their trigger event node).
func (s *Server) startQueued(id int64) {
	defer survive(fmt.Sprintf("starting workflow run %d", id), func(string) {
		s.st.FinishWorkflowRun(id, "failed")
		s.releaseSlot(id)
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if run, rerr := s.st.WorkflowRun(id); rerr == nil && !run.DryRun && run.RetryCount == 0 {
		if ws, werr := s.st.WorkspaceByID(run.WorkspaceID); werr == nil {
			if wf, g, lerr := s.loadWorkflow(ws, run.Kind); lerr == nil && wf != nil && wf.Live && wf.Graph != "" && wf.Graph != run.Graph {
				hasEvent := false
				nodeIDs := make([]string, 0, len(g.Nodes))
				for _, n := range g.Nodes {
					nodeIDs = append(nodeIDs, n.ID)
					if n.ID == run.EventNode {
						hasEvent = true
					}
				}
				if hasEvent {
					if updated, uerr := s.st.RefreshQueuedRunGraph(id, wf.Graph, nodeIDs); uerr == nil && updated {
						log.Printf("workflow run %d: adopted latest live %s workflow v%d before start", id, run.Kind, wf.Version)
					}
				}
			}
		}
	}
	rs, err := s.runState(ctx, id)
	if err != nil {
		log.Printf("workflow run %d: could not start: %v", id, err)
		if run, rerr := s.st.WorkflowRun(id); rerr == nil {
			if !run.DryRun && github.IsTransient(err) && run.RetryCount < len(retryBackoffs) {
				delay := retryBackoffs[run.RetryCount]
				nextCount := run.RetryCount + 1
				msg := fmt.Sprintf("Could not start: %s — queued retry %d/%d in %s", err.Error(), nextCount, len(retryBackoffs), formatRetryWait(delay))
				if qerr := s.st.RequeueStartRetry(id, run.EventNode, nextCount, time.Now().Add(delay), msg); qerr == nil {
					log.Printf("workflow run %d: transient start error; requeued retry %d/%d in %s", id, nextCount, len(retryBackoffs), delay)
					s.releaseSlot(id)
					return
				}
			}
			s.st.FailStart(id, run.EventNode, "Could not start: "+err.Error())
		}
		s.releaseSlot(id)
		return
	}
	if !rs.run.DryRun && rs.run.StartedByID == 0 && (workflow.IsPRKind(rs.run.Kind) || rs.run.Kind == workflow.Issue) {
		if rs.it != nil && rs.it.state != "open" {
			reason := "closed on GitHub"
			if rs.it.pr != nil && rs.it.pr.Merged {
				reason = "merged on GitHub"
			}
			log.Printf("workflow run %d: stopped before start (%s)", id, reason)
			s.markStopped(id, reason)
			s.releaseSlot(id)
			return
		}
		if by := s.optedOutBy(ctx, rs.ws, rs.g, rs.run.EventNode, rs.it); by != "" {
			log.Printf("workflow run %d: stopped before start (%s)", id, by)
			s.st.StopWorkflowRun(id, by)
			s.releaseSlot(id)
			return
		}
		if workflow.IsPRKind(rs.run.Kind) && rs.run.HeadSHA != "" && rs.it != nil && rs.it.pr != nil && rs.it.pr.HeadSHA != "" {
			if dup, derr := s.st.HasOtherReviewedHead(rs.ws.ID, rs.run.Item, rs.it.pr.HeadSHA, id); derr == nil && dup {
				log.Printf("workflow run %d: stopped before start (already reviewed current commit)", id)
				s.markStopped(id, "already reviewed current commit")
				s.releaseSlot(id)
				return
			}
		}
	}
	s.launch(rs)
}

// RunQueue starts the queued runs that fit, then runs low-priority backlog catch-up when a
// workspace is idle, at start and then every queueEvery.
func (s *Server) RunQueue(ctx context.Context) {
	for {
		s.dispatchAll()
		s.backlogRound(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(queueEvery):
		}
	}
}

// dispatchAll looks at every workspace that has a queued run or a run waiting for a slot.
func (s *Server) dispatchAll() {
	ids, err := s.st.WorkspacesWithQueue()
	if err != nil {
		log.Printf("workflow queue: %v", err)
	}
	s.slots.mu.Lock()
	for _, w := range s.slots.waiters {
		if !slices.Contains(ids, w.pool.ws) {
			ids = append(ids, w.pool.ws)
		}
	}
	s.slots.mu.Unlock()
	for _, id := range ids {
		s.dispatch(id)
	}
}

// ordinal writes 1 as "1st", 2 as "2nd", 11 as "11th".
func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// saveMaxRuns sets how many workflow runs of the workspace may go at once.
func (s *Server) saveMaxRuns(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	typed := strings.TrimSpace(r.PostForm.Get("max_runs"))
	n, err := strconv.Atoi(typed)
	if err != nil {
		err = inputf("Runs at once is a whole number from %d to %d.", store.MinMaxRuns, store.MaxMaxRuns)
	} else {
		err = s.st.SetMaxRuns(ws, n, me(r))
	}
	if msg, ok := inputError(err); ok {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"MaxRunsError": msg, "MaxRunsTyped": typed})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.dispatch(ws.ID) // a raised limit starts what was queued
	http.Redirect(w, r, ws.Path()+"/settings?saved=1#max-runs", http.StatusSeeOther)
}

// liveJobs summarizes active executing work for a workspace's maintenance/deploy countdown.
type liveJobs struct {
	Workflows int // workflow runs actively holding an execution slot (not idle approval waiters)
	Tests     int // running standalone canvas tests
	Machine   int // queued or running machine test runs
	Queued    int // queued workflow runs waiting for maintenance mode to end or a slot to free
}

func (j liveJobs) Active() int { return j.Workflows + j.Tests + j.Machine }

func (s *Server) liveJobSummary(wsID int64) liveJobs {
	s.slots.mu.Lock()
	wf := s.slots.used(slotPool{ws: wsID, discord: false}) + s.slots.used(slotPool{ws: wsID, discord: true})
	s.slots.mu.Unlock()

	tests := 0
	if ct, err := s.st.CanvasTests(wsID, canvasTests); err == nil {
		for _, t := range ct {
			if t.Status == "running" {
				tests++
			}
		}
	}
	return liveJobs{
		Workflows: wf,
		Tests:     tests,
		Machine:   s.st.ActiveTestRunCount(wsID),
		Queued:    s.st.QueuedRunCount(wsID),
	}
}

// saveMaintenanceMode toggles maintenance mode for a workspace: when on, in-flight runs continue
// and finish while new work stays queued; when off, queued runs start dispatching immediately.
func (s *Server) saveMaintenanceMode(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	on := r.PostForm.Get("maintenance") == "on"
	if err := s.st.SetMaintenanceMode(ws, on, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	if !on {
		s.dispatch(ws.ID)
	}
	back := strings.TrimSpace(r.PostForm.Get("from"))
	if back == "" || !strings.HasPrefix(back, ws.Path()) || strings.Contains(back, "://") {
		back = ws.Path() + "/workflow-runs"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// queuePlaces are the places of a workspace's queued runs in their own queue (PR/Issue vs Discord),
// by run id: the first to start is 1.
func (s *Server) queuePlaces(ws int64) map[int64]int {
	places := map[int64]int{}
	for _, discord := range []bool{false, true} {
		ids, err := s.st.QueuedRunsFor(ws, discord)
		if err != nil {
			continue
		}
		for i, id := range ids {
			places[id] = i + 1
		}
	}
	return places
}

// bypassWorkflowRun starts a queued run immediately, bypassing its pool's concurrency limit.
// The run still takes a slot while it executes so remaining queued runs continue waiting until
// active runs drop below the limit.
func (s *Server) bypassWorkflowRun(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	run, err := s.st.WorkflowRun(id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && run.WorkspaceID != ws.ID) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if run.Status == "queued" {
		p := slotPool{ws: ws.ID, discord: run.Kind == workflow.Discord}
		s.slots.mu.Lock()
		claimed, cerr := s.st.ClaimQueuedRun(run.ID)
		if cerr == nil && claimed {
			s.slots.take(run.ID, p)
		}
		s.slots.mu.Unlock()
		if cerr != nil {
			s.fail(w, cerr)
			return
		}
		if claimed {
			go s.startQueued(run.ID)
		}
	}
	if r.FormValue("from") == "list" {
		http.Redirect(w, r, ws.Path()+"/workflow-runs", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), run.ID), http.StatusSeeOther)
}

// resumeWorkflowRun puts a failed or stopped non-dry run back into the queue, preserving all
// already-completed steps and resetting only failed/stopped steps and their downstream skipped
// dependents back to pending.
func (s *Server) resumeWorkflowRun(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	run, err := s.st.WorkflowRun(id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && run.WorkspaceID != ws.ID) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if !run.DryRun && (run.Status == "failed" || run.Status == "stopped") {
		steps, serr := s.st.WorkflowSteps(run.ID)
		if serr != nil {
			s.fail(w, serr)
			return
		}
		var g workflow.Graph
		_ = json.Unmarshal([]byte(run.Graph), &g)
		resetSet := map[string]bool{}
		for nid, st := range steps {
			if st.Status == "failed" || st.Status == "stopped" || st.Status == "running" {
				resetSet[nid] = true
				for rid := range g.ReachableFrom(nid) {
					if rid != nid && steps[rid].Status == "skipped" {
						resetSet[rid] = true
					}
				}
			}
		}
		var resetNodes []string
		for nid := range resetSet {
			resetNodes = append(resetNodes, nid)
		}
		updatedGraph := ""
		if wf, liveG, lerr := s.loadWorkflow(ws, run.Kind); lerr == nil && wf != nil && wf.Live {
			liveNodes := make(map[string]workflow.Node, len(liveG.Nodes))
			for _, ln := range liveG.Nodes {
				liveNodes[ln.ID] = ln
			}
			changed := false
			if g.Defaults != liveG.Defaults {
				g.Defaults = liveG.Defaults
				changed = true
			}
			for i, n := range g.Nodes {
				if !resetSet[n.ID] && steps[n.ID].Status != "pending" {
					continue
				}
				if ln, ok := liveNodes[n.ID]; ok && ln.Type == n.Type {
					if string(ln.Settings) != string(n.Settings) || ln.Name != n.Name {
						g.Nodes[i].Settings = ln.Settings
						g.Nodes[i].Name = ln.Name
						changed = true
					}
				}
			}
			if changed {
				if b, merr := json.Marshal(g); merr == nil {
					updatedGraph = string(b)
				}
			}
		}
		resumed, rerr := s.st.ResumeFailedRunWithGraph(run.ID, resetNodes, updatedGraph)
		if rerr != nil {
			s.fail(w, rerr)
			return
		}
		if resumed {
			s.dispatch(ws.ID)
		}
	}
	if r.FormValue("from") == "list" {
		http.Redirect(w, r, ws.Path()+"/workflow-runs", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), run.ID), http.StatusSeeOther)
}
