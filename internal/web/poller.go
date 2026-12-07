package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// The poller starts workflows by itself. There are no webhooks: every minute it asks GitHub what
// changed in each workspace that has a live workflow, writes what happened down as events on the
// pull request or issue (opened, ready, a comment, a push...), and lets each event node of the
// workflow decide, with workflow.Decide, whether its events call for a run. Each node keeps its own
// place among an item's events, so everything starts a run at most once, and a restart loses nothing.
//
// When a workflow is switched live (or an event node is added to a live one) everything open is
// marked as already seen, so only what happens afterwards is acted on.

const (
	pollEvery        = time.Minute
	maxStarts        = 3 // runs one workspace may start in one round
	maxScanPages     = 5
	maxBasePages     = 20 // 1,000 open items
	maxCIChecks      = 30 // pull requests whose checks are watched in one round
	maxEventText     = 4000
	maxStartTries    = 3
	trustCacheFor    = 10 * time.Minute
	keepEventsFor    = 14 * 24 * time.Hour
	firstBackoff     = 2 * time.Minute
	longestBackoff   = 30 * time.Minute
	noChecksAfter    = 10 * time.Minute // a pull request that still has no checks then is not waiting for any
	scanPullsKey     = "pulls_updated"
	scanIssuesKey    = "issues_updated"
	scanCommentID    = "comment_id"
	scanCommentSince = "comment_since"
)

// poller is what the poller keeps in memory: nothing that matters across a restart.
type poller struct {
	now     func() time.Time
	eastern *time.Location

	mu      sync.Mutex
	roles   map[string]roleSeen // a user's role on a repository, for a while
	trouble map[int64]trouble   // workspaces GitHub is failing for
	notes   map[string]string   // why switching a workflow live did not work, by workspace and kind
	tries   map[string]int      // failed attempts to start a run, by workspace, node and item
}

type roleSeen struct {
	role string
	at   time.Time
}

type trouble struct {
	msg   string
	until time.Time // no new attempt before this
	wait  time.Duration
}

func newPoller() *poller {
	et, err := time.LoadLocation("America/New_York")
	if err != nil {
		et = time.UTC
	}
	return &poller{now: time.Now, eastern: et, roles: map[string]roleSeen{}, trouble: map[int64]trouble{}, notes: map[string]string{}, tries: map[string]int{}}
}

// fail notes that GitHub failed for a workspace and backs off: 2 minutes, doubling to 30.
func (p *poller) fail(ws int64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.trouble[ws]
	t.wait = min(max(t.wait*2, firstBackoff), longestBackoff)
	t.until, t.msg = p.now().Add(t.wait), err.Error()
	p.trouble[ws] = t
}

func (p *poller) ok(ws int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.trouble, ws)
}

// backedOff reports whether a workspace is waiting out an earlier failure.
func (p *poller) backedOff(ws int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.trouble[ws]
	return ok && p.now().Before(t.until)
}

func (p *poller) note(ws int64, kind, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes[fmt.Sprint(ws, kind)] = msg
}

// problem is what the canvas says is wrong with a workspace's polling, or "".
func (p *poller) problem(ws int64, kind string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := p.notes[fmt.Sprint(ws, kind)]; m != "" {
		return m
	}
	if t, ok := p.trouble[ws]; ok {
		return fmt.Sprintf("GitHub did not answer: %s. Trying again after %s.", t.msg, t.until.In(p.eastern).Format("3:04 PM")+" ET")
	}
	return ""
}

// Poll runs a round every minute until ctx ends.
func (s *Server) Poll(ctx context.Context) {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.pollRound(ctx)
		}
	}
}

// pollRound polls every workspace that has a live workflow.
func (s *Server) pollRound(ctx context.Context) {
	live, err := s.st.LiveWorkflows()
	if err != nil {
		log.Printf("poller: %v", err)
		return
	}
	byWS := map[int64][]store.LiveWorkflow{}
	var order []int64
	for _, w := range live {
		if w.Kind == workflow.Discord || w.Kind == workflow.Testing || workflow.IsLFA(w.Kind) {
			continue // Discord uses Gateway; Testing triggers on demand/recommendation; LFA pages are manual Kick Off runs
		}
		if _, ok := byWS[w.WorkspaceID]; !ok {
			order = append(order, w.WorkspaceID)
		}
		byWS[w.WorkspaceID] = append(byWS[w.WorkspaceID], w)
	}
	for _, id := range order {
		if ctx.Err() != nil || s.poll.backedOff(id) {
			continue
		}
		ws, err := s.st.WorkspaceByID(id)
		if err != nil {
			log.Printf("poller: workspace %d: %v", id, err)
			continue
		}
		func() {
			defer survive("poller for "+ws.Name, nil)
			cx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			if err := s.pollWorkspace(cx, ws, byWS[id]); err != nil {
				log.Printf("poller: %s: %v", ws.Name, err)
				s.poll.fail(id, err)
			} else {
				s.poll.ok(id)
			}
		}()
	}
	s.st.PruneEvents(s.poll.now().Add(-keepEventsFor))
}

// pollWS is one workspace's round.
type pollWS struct {
	s      *Server
	ws     *store.Workspace
	token  string
	login  string // Autobot's GitHub user here; what it says itself is never news
	optOut string // the workspace's opt-out tag, for every event block
	now    time.Time
	starts int
	branch string // the repository's default branch, once asked
	wants  struct{ reviews, checks bool }
	nodes  map[string][]workflow.Node // each live kind's event nodes
	graphs map[string]workflow.Graph  // each live kind's graph (to check wired output ports)
}

func (pw *pollWS) hasPortLink(kind, nodeID, port string) bool {
	for _, l := range pw.graphs[kind].Links {
		if l.From == nodeID && l.Out == port {
			return true
		}
	}
	return false
}

func (s *Server) pollWorkspace(ctx context.Context, ws *store.Workspace, wfs []store.LiveWorkflow) error {
	token, err := s.token(ws)
	if err != nil {
		return err
	}
	pw := &pollWS{s: s, ws: ws, token: token, now: s.poll.now(), nodes: map[string][]workflow.Node{}, graphs: map[string]workflow.Graph{}, optOut: s.optOut(ws)}
	if id, _ := s.identity(ws); id != nil {
		pw.login = id.Login
	}
	for _, w := range wfs {
		var g workflow.Graph
		if err := json.Unmarshal([]byte(w.Graph), &g); err != nil {
			return err
		}
		pw.graphs[w.Kind] = g
		for _, n := range g.Nodes {
			t, _ := workflow.TypeOf(n.Type)
			if !t.Event || workflow.IsBacklogEvent(n.Type) || n.Type == workflow.PRConflict || n.Type == workflow.PRFollowUp || n.Type == workflow.PROwnerDecision {
				continue
			}
			pw.nodes[w.Kind] = append(pw.nodes[w.Kind], n)
			ev, _ := workflow.EventSettingsOf(n)
			if n.Type == "pr_activity" {
				pw.wants.reviews = pw.wants.reviews || ev.HasActivity("reviews")
				pw.wants.checks = pw.wants.checks || ev.HasActivity("checks")
			}
		}
	}
	// A kind that was never baselined (its position is lost) starts over from now, acting on nothing.
	for kind := range pw.nodes {
		key := scanPullsKey
		if kind == workflow.Issue {
			key = scanIssuesKey
		}
		if v, err := s.st.PollScan(ws.ID, key); err != nil {
			return err
		} else if v == "" {
			if err := s.pollBaseline(ctx, ws, kind, pw.nodes[kind]); err != nil {
				return err
			}
		}
	}
	if pw.nodes[workflow.PR] != nil {
		if err := pw.scanItems(ctx, workflow.PR); err != nil {
			return err
		}
	}
	if pw.nodes[workflow.Issue] != nil {
		if err := pw.scanItems(ctx, workflow.Issue); err != nil {
			return err
		}
	}
	if err := pw.scanComments(ctx); err != nil {
		return err
	}
	if pw.wants.checks {
		if err := pw.watchChecks(ctx); err != nil {
			return err
		}
	}
	// A node added to a live workflow starts from here, so it does not run on what was already there.
	for kind, nodes := range pw.nodes {
		known, err := s.st.PollNodes(ws.ID, kind)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if !known[n.ID] {
				if err := s.st.BaselineNode(ws.ID, kind, n.ID); err != nil {
					return err
				}
			}
		}
	}
	for _, kind := range workflow.Kinds {
		for _, n := range pw.nodes[kind] {
			if n.Type == workflow.PRSuperReview {
				continue
			}
			if err := pw.decideNode(ctx, kind, n); err != nil {
				return err
			}
		}
	}
	for _, n := range pw.nodes[workflow.PR] {
		if n.Type != workflow.PRSuperReview {
			continue
		}
		if err := pw.decideSuperReviewNode(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// pollBaseline marks everything open as seen, and sets the event nodes (all of a kind's, or those
// given) to act only on what happens from now on.
func (s *Server) pollBaseline(ctx context.Context, ws *store.Workspace, kind string, nodes []workflow.Node) error {
	token, err := s.token(ws)
	if err != nil {
		return err
	}
	pw := &pollWS{s: s, ws: ws, token: token, now: s.poll.now()}
	if id, _ := s.identity(ws); id != nil {
		pw.login = id.Login
	}
	var newest time.Time
	for page := 1; page <= maxBasePages; page++ {
		items, err := pw.list(ctx, kind, "open", time.Time{}, page)
		if err != nil {
			return err
		}
		for _, l := range items {
			if l.Kind != kind || !l.Open {
				continue
			}
			it := pw.itemOf(l)
			it.CIDone = true // checks already running are not news
			if err := s.st.SavePollItem(ws.ID, it); err != nil {
				return err
			}
			if l.Updated.After(newest) {
				newest = l.Updated
			}
		}
		if len(items) < github.PageSize {
			break
		}
	}
	if newest.IsZero() {
		newest = pw.now.Add(-5 * time.Minute)
	}
	key := scanPullsKey
	if kind == workflow.Issue {
		key = scanIssuesKey
	}
	if err := s.st.SetPollScan(ws.ID, key, newest.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	if err := pw.resetComments(ctx); err != nil {
		return err
	}
	for _, n := range nodes {
		if err := s.st.BaselineNode(ws.ID, kind, n.ID); err != nil {
			return err
		}
	}
	return nil
}

// resetComments puts the comment scan at the newest comment, so older ones are not news.
func (pw *pollWS) resetComments(ctx context.Context) error {
	c, err := pw.s.gh.LatestComment(ctx, pw.token, pw.ws.Name)
	if err != nil {
		return err
	}
	id, since := "0", pw.now.Add(-5*time.Minute)
	if c != nil {
		id, since = fmt.Sprint(c.ID), c.Updated
	}
	if err := pw.s.st.SetPollScan(pw.ws.ID, scanCommentID, id); err != nil {
		return err
	}
	return pw.s.st.SetPollScan(pw.ws.ID, scanCommentSince, since.UTC().Format(time.RFC3339))
}

func (pw *pollWS) list(ctx context.Context, kind, state string, since time.Time, page int) ([]github.Listed, error) {
	if kind == workflow.PR {
		return pw.s.gh.ListPulls(ctx, pw.token, pw.ws.Name, state, page)
	}
	return pw.s.gh.ListIssues(ctx, pw.token, pw.ws.Name, state, since, page)
}

func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// itemOf is the state of a listed item, as kept between rounds.
func (pw *pollWS) itemOf(l github.Listed) store.PollItem {
	labels := slices.Clone(l.Labels)
	slices.Sort(labels)
	it := store.PollItem{Number: l.Number, Kind: l.Kind, Open: l.Open, Author: l.Author, Draft: l.Draft, HeadSHA: l.HeadSHA,
		EditSig: digest(l.Title, l.Body), LabelSig: digest(labels...), Updated: l.Updated, CIDone: true}
	for _, r := range l.Reviewers {
		it.ReviewRequested = it.ReviewRequested || (pw.login != "" && strings.EqualFold(r, pw.login))
	}
	return it
}

// scanItems reads the pull requests or issues updated since the last round and records what
// happened to each.
func (pw *pollWS) scanItems(ctx context.Context, kind string) error {
	key := scanPullsKey
	if kind == workflow.Issue {
		key = scanIssuesKey
	}
	v, err := pw.s.st.PollScan(pw.ws.ID, key)
	if err != nil {
		return err
	}
	since, _ := time.Parse(time.RFC3339, v)
	newest := since
	for page := 1; page <= maxScanPages; page++ {
		items, err := pw.list(ctx, kind, "all", since, page)
		if err != nil {
			return err
		}
		caughtUp := len(items) < github.PageSize
		for _, l := range items {
			if l.Updated.Before(since) {
				caughtUp = true
				break
			}
			if l.Kind != kind {
				continue
			}
			if err := pw.see(ctx, l); err != nil {
				return err
			}
			if l.Updated.After(newest) {
				newest = l.Updated
			}
		}
		if caughtUp {
			break
		}
	}
	if newest.After(since) {
		return pw.s.st.SetPollScan(pw.ws.ID, key, newest.UTC().Format(time.RFC3339))
	}
	return nil
}

// see compares a listed item with what was seen before and records what is new.
func (pw *pollWS) see(ctx context.Context, l github.Listed) error {
	st := pw.s.st
	it := pw.itemOf(l)
	prev, err := st.PollItem(pw.ws.ID, l.Number)
	if errors.Is(err, store.ErrNotFound) {
		it.CIDone = !pw.wants.checks
		if err := st.SavePollItem(pw.ws.ID, it); err != nil || !l.Open {
			return err
		}
		switch {
		case l.Kind == workflow.Issue:
			return pw.event(l.Number, workflow.EvOpened, l.Author, "")
		case l.Draft:
			return pw.event(l.Number, workflow.EvDraft, l.Author, "")
		}
		return pw.event(l.Number, workflow.EvReady, l.Author, "")
	}
	if err != nil {
		return err
	}
	it.CIDone, it.LastEvent = prev.CIDone, prev.LastEvent
	if l.HeadSHA != prev.HeadSHA {
		it.CIDone = !pw.wants.checks
	}
	if err := st.SavePollItem(pw.ws.ID, it); err != nil {
		return err
	}
	if prev.Open && !l.Open {
		pw.stopClosedItem(l.Kind, l.Number, l.Merged)
		return nil
	}
	if !l.Open {
		if l.Kind == workflow.PR {
			if l.Merged {
				_ = st.MarkItemMerged(pw.ws.ID, l.Number)
			} else {
				_ = st.MarkItemClosed(pw.ws.ID, l.Number)
			}
		}
		return nil
	}
	if !prev.Open {
		return nil
	}
	if l.Kind != workflow.PR {
		if it.EditSig != prev.EditSig {
			return pw.event(l.Number, "edits", "", "")
		}
		return nil
	}
	var news []string // kinds of event
	if prev.Draft && !l.Draft {
		news = append(news, workflow.EvReady)
	}
	if it.ReviewRequested && !prev.ReviewRequested {
		news = append(news, workflow.EvReviewRequested)
	}
	if it.HeadSHA != prev.HeadSHA {
		news = append(news, "pushes")
		_ = st.UpdateItemHeadSHA(pw.ws.ID, l.Number, it.HeadSHA)
		if n, serr := st.SupersedeQueuedRunsForHead(pw.ws.ID, l.Number, it.HeadSHA); serr == nil && n > 0 {
			log.Printf("poller: %s #%d: superseded %d stale queued run(s) for older commit", pw.ws.Name, l.Number, n)
		}
	}
	if it.EditSig != prev.EditSig {
		news = append(news, "edits")
	}
	if it.LabelSig != prev.LabelSig {
		news = append(news, "labels")
	}
	for _, kind := range news {
		if err := pw.event(l.Number, kind, "", ""); err != nil {
			return err
		}
	}
	if pw.wants.reviews && l.Updated.After(prev.Updated) {
		who, err := pw.newReview(ctx, l.Number, prev.Updated)
		if err != nil || who == "" {
			return err
		}
		return pw.event(l.Number, "reviews", who, "")
	}
	return nil
}

// stopClosedItem stops any active non-dry-run workflow runs on an item that was just merged or
// closed on GitHub, freeing slots and preventing wasted work or stale comments.
func (pw *pollWS) stopClosedItem(kind string, number int, merged bool) {
	runs, err := pw.s.st.ActiveItemRuns(pw.ws.ID, kind, number)
	if err != nil {
		log.Printf("poller: %s #%d: listing active runs: %v", pw.ws.Name, number, err)
		return
	}
	reason := "closed on GitHub"
	if merged {
		reason = "merged on GitHub"
	}
	for _, r := range runs {
		pw.s.stopWorkflow(r.ID, reason)
		pw.log(kind, number, r.EventNode, "Stopped: "+reason, r.ID)
	}
	if kind == workflow.PR {
		if merged {
			_ = pw.s.st.MarkItemMerged(pw.ws.ID, number)
		} else {
			_ = pw.s.st.MarkItemClosed(pw.ws.ID, number)
		}
		if truns, terr := pw.s.st.ActiveItemRuns(pw.ws.ID, workflow.Testing, number); terr == nil {
			for _, r := range truns {
				pw.s.stopWorkflow(r.ID, reason)
				pw.log(workflow.Testing, number, r.EventNode, "Stopped: "+reason, r.ID)
			}
		}
	}
}

// newReview names the author of a review submitted after a time, other than Autobot's own, or "".
func (pw *pollWS) newReview(ctx context.Context, number int, after time.Time) (string, error) {
	rs, err := pw.s.gh.Reviews(ctx, pw.token, pw.ws.Name, number)
	if err != nil {
		return "", err
	}
	for _, r := range slices.Backward(rs) {
		if r.Submitted.After(after) && !strings.EqualFold(r.Author, pw.login) {
			return r.Author, nil
		}
	}
	return "", nil
}

func (pw *pollWS) event(number int, kind, who, text string) error {
	if len(text) > maxEventText {
		text = strings.ToValidUTF8(text[:maxEventText], "")
	}
	return pw.s.st.AddPollEvent(pw.ws.ID, number, kind, who, text, pw.now)
}

// scanComments records the new comments, from the whole repository in one call. Autobot's own
// are skipped: what it posts must not start the next run.
func (pw *pollWS) scanComments(ctx context.Context) error {
	st := pw.s.st
	idText, err := st.PollScan(pw.ws.ID, scanCommentID)
	if err != nil {
		return err
	}
	sinceText, err := st.PollScan(pw.ws.ID, scanCommentSince)
	if err != nil {
		return err
	}
	var last int64
	fmt.Sscan(idText, &last)
	since, _ := time.Parse(time.RFC3339, sinceText)
	maxID, newest := last, since
	for page := 1; page <= 3; page++ {
		cs, err := pw.s.gh.RepoComments(ctx, pw.token, pw.ws.Name, since, page)
		if err != nil {
			return err
		}
		for _, c := range cs {
			if c.Updated.After(newest) {
				newest = c.Updated
			}
			if c.ID <= last {
				continue
			}
			maxID = max(maxID, c.ID)
			it, err := st.PollItem(pw.ws.ID, c.Number)
			if errors.Is(err, store.ErrNotFound) || (err == nil && !it.Open) || strings.EqualFold(c.Author, pw.login) {
				continue
			}
			if err != nil {
				return err
			}
			if err := pw.event(c.Number, workflow.EvComments, c.Author, c.Body); err != nil {
				return err
			}
		}
		if len(cs) < 100 {
			break
		}
	}
	if maxID == last && !newest.After(since) {
		return nil
	}
	if err := st.SetPollScan(pw.ws.ID, scanCommentID, fmt.Sprint(maxID)); err != nil {
		return err
	}
	return st.SetPollScan(pw.ws.ID, scanCommentSince, newest.UTC().Format(time.RFC3339))
}

// watchChecks looks at the pull requests whose checks have not finished, and records the finish.
func (pw *pollWS) watchChecks(ctx context.Context) error {
	items, err := pw.s.st.PollCIPending(pw.ws.ID, maxCIChecks)
	if err != nil {
		return err
	}
	for _, it := range items {
		state, err := pw.s.gh.CIState(ctx, pw.token, pw.ws.Name, it.HeadSHA)
		if err != nil {
			return err
		}
		if state == "pending" || (state == "none" && pw.now.Sub(it.Updated) < noChecksAfter) {
			continue
		}
		it.CIDone = true
		if err := pw.s.st.SavePollItem(pw.ws.ID, it); err != nil {
			return err
		}
		if state != "none" {
			if err := pw.event(it.Number, "checks", "", state); err != nil {
				return err
			}
		}
	}
	return nil
}

// decideNode lets one event node look at each item with events it has not dealt with.
func (pw *pollWS) decideNode(ctx context.Context, kind string, n workflow.Node) error {
	numbers, err := pw.s.st.PollPending(pw.ws.ID, kind, n.ID)
	if err != nil {
		return err
	}
	for _, num := range numbers {
		if err := pw.decideItem(ctx, kind, n, num); err != nil {
			return err
		}
	}
	return nil
}

func (pw *pollWS) decideItem(ctx context.Context, kind string, n workflow.Node, number int) error {
	st := pw.s.st
	ev, _ := workflow.EventSettingsOf(n)
	ev = ev.WithOptOut(pw.optOut) // the workspace's, whatever the block saved
	it, err := st.PollItem(pw.ws.ID, number)
	if err != nil {
		return err
	}
	after, _, err := st.PollCursor(pw.ws.ID, kind, number, n.ID)
	if err != nil {
		return err
	}
	stored, err := st.PollEvents(pw.ws.ID, number, after)
	if err != nil {
		return err
	}
	done := func() error { return st.SetPollCursor(pw.ws.ID, number, n.ID, max(it.LastEvent, after)) }
	if len(stored) == 0 || !it.Open {
		return done()
	}
	events := make([]workflow.Event, 0, len(stored))
	for _, e := range stored {
		// Comments that match a visible PR Super Review block's super-summon belong to that block
		// and should not also fire a duplicate normal PR review/re-review.
		if kind == workflow.PR && e.Kind == workflow.EvComments && pw.isAnySuperSummon(e.Text) {
			continue
		}
		events = append(events, workflow.Event{ID: e.ID, Kind: e.Kind, Who: e.Who, Text: e.Text, At: e.At})
	}
	if len(events) == 0 {
		return done()
	}
	// The cheap look first: most events call for nothing, and a quiet period only waits.
	trig := workflow.Trigger(ev, n.Type, events, pw.now, false, true)
	switch trig.Outcome {
	case workflow.Idle:
		return done()
	case workflow.Wait:
		return nil
	case workflow.Fire:
		if trig.Port == "code_not_changed" && !pw.hasPortLink(kind, n.ID, "code_not_changed") {
			return done()
		}
	}
	f, err := pw.facts(ctx, kind, n, ev, it, events)
	if errors.Is(err, github.ErrNoRepo) {
		pw.log(kind, number, n.ID, "Skipped: GitHub no longer shows it", 0)
		return done()
	}
	if err != nil {
		return err
	}
	res := workflow.Decide(ev, n.Type, f)
	switch res.Outcome {
	case workflow.Idle:
		return done()
	case workflow.Skip:
		pw.log(kind, number, n.ID, "Skipped: "+res.Why, 0)
		return done()
	case workflow.Fire:
		port := res.Port
		if port == "" {
			port = "out"
		}
		if port == "code_not_changed" {
			if !pw.hasPortLink(kind, n.ID, "code_not_changed") {
				return done()
			}
			active, aerr := st.ItemHasActiveRun(pw.ws.ID, kind, number)
			if aerr != nil {
				return aerr
			}
			if active {
				return done()
			}
			shortSHA := it.HeadSHA[:min(12, len(it.HeadSHA))]
			marker := "code_not_changed@" + shortSHA
			if shortSHA != "" && st.NodeLoggedMarker(pw.ws.ID, number, n.ID, marker) {
				return done()
			}
			why := res.Why
			if shortSHA != "" {
				why += " [" + marker + "]"
			}
			return pw.startPort(ctx, kind, n, number, port, why, it.LastEvent, done)
		}
		// Avoid duplicate reviews of the exact same PR commit:
		// 1) pr_ready racing with pr_backlog (or a prior pr_ready on the same head SHA),
		// 2) pr_activity waking up 90 minutes after a same-tick ready+pushes pair when no new commit landed.
		if kind == workflow.PR && it.HeadSHA != "" && (n.Type == "pr_ready" || (n.Type == "pr_activity" && res.Why == "new activity: pushes")) {
			reviewed, rerr := st.HasReviewedHead(pw.ws.ID, number, it.HeadSHA)
			if rerr != nil {
				return rerr
			}
			if reviewed {
				shortSHA := it.HeadSHA[:min(7, len(it.HeadSHA))]
				pw.log(kind, number, n.ID, "Skipped: commit "+shortSHA+" already reviewed", 0)
				return done()
			}
		}
		return pw.startPort(ctx, kind, n, number, port, res.Why, it.LastEvent, done)
	}
	return nil
}

// startPort starts a run on a specific output port of an event node, unless this node is still
// running on the item or the round's limit is used up; those wait for the next round with nothing lost.
func (pw *pollWS) startPort(ctx context.Context, kind string, n workflow.Node, number int, port, why string, lastEvent int64, done func() error) error {
	running, err := pw.s.st.WorkflowRunning(pw.ws.ID, kind, n.ID, number)
	if err != nil || running || pw.starts >= maxStarts {
		return err
	}
	id, err := pw.s.startWorkflowOnPort(ctx, pw.ws, kind, n.ID, port, number, false, nil)
	if err != nil {
		key := fmt.Sprint(pw.ws.ID, n.ID, number)
		pw.s.poll.mu.Lock()
		pw.s.poll.tries[key]++
		giveUp := pw.s.poll.tries[key] >= maxStartTries
		if giveUp {
			delete(pw.s.poll.tries, key)
		}
		pw.s.poll.mu.Unlock()
		if giveUp {
			pw.log(kind, number, n.ID, "Could not start: "+err.Error(), 0)
			return done()
		}
		return nil
	}
	pw.starts++
	// When pr_ready starts a review, advance pr_activity's cursor past any co-occurring pushes event
	// from the same poll tick so it does not schedule a ghost re-review after the quiet period.
	if kind == workflow.PR && n.Type == "pr_ready" && lastEvent > 0 {
		for _, other := range pw.nodes[workflow.PR] {
			if other.Type == "pr_activity" {
				cur, _, _ := pw.s.st.PollCursor(pw.ws.ID, kind, number, other.ID)
				if lastEvent > cur {
					_ = pw.s.st.SetPollCursor(pw.ws.ID, number, other.ID, lastEvent)
				}
			}
		}
	}
	pw.log(kind, number, n.ID, "Started: "+why, id)
	return done()
}

func (pw *pollWS) log(kind string, number int, node, text string, run int64) {
	e := store.PollLogEntry{Kind: kind, Number: number, Node: node, Text: text, Run: run, At: pw.now}
	if err := pw.s.st.AddPollLog(pw.ws.ID, e); err != nil {
		log.Printf("poller: %v", err)
	}
}

// facts gathers what workflow.Decide needs to know, asking GitHub only for what the node's
// settings make a difference to.
func (pw *pollWS) facts(ctx context.Context, kind string, n workflow.Node, ev workflow.EventSettings, it *store.PollItem, events []workflow.Event) (workflow.Facts, error) {
	g, name := pw.s.gh, pw.ws.Name
	f := workflow.Facts{Now: pw.now, Open: true, Events: events, Author: it.Author, ReviewRequested: it.ReviewRequested}
	if kind == workflow.PR {
		pr, err := g.PullRequest(ctx, pw.token, name, it.Number)
		if err != nil {
			return f, err
		}
		f.Open, f.Draft, f.Body, f.Author, f.Base, f.Lines = pr.State == "open", pr.Draft, pr.Body, pr.Author, pr.Base, pr.Additions+pr.Deletions
		if ev.WaitCI != "no" && ev.WaitCI != "" {
			if f.CI, err = g.CIState(ctx, pw.token, name, pr.HeadSHA); err != nil {
				return f, err
			}
		}
		if strings.TrimSpace(ev.Branches) == "" {
			if f.DefaultBranch, err = pw.defaultBranch(ctx); err != nil {
				return f, err
			}
		}
		if ev.SkipMaintain {
			role, err := pw.role(ctx, pr.Author)
			if err != nil {
				if isCollaboratorPermDenied(err) {
					f.MaintainerKnown, f.AuthorMaintains = true, associationWrites(pr.Association)
				} else {
					return f, err
				}
			} else {
				f.MaintainerKnown, f.AuthorMaintains = true, writes(role)
			}
		}
		if n.Type == "pr_activity" && ev.CaseExists || (n.Type != "pr_activity" && ev.Mode != "summoned") {
			_, err := pw.s.st.CaseByNumber(pw.ws.ID, it.Number)
			f.HasCase = err == nil
		}
		if n.Type != "pr_activity" && ev.Mode != "summoned" && !f.HasCase {
			f.WasOptedOut = pw.s.st.NodeSkippedForOptOut(pw.ws.ID, it.Number, n.ID)
		}
	} else {
		gi, err := g.Item(ctx, pw.token, name, it.Number)
		if err != nil {
			return f, err
		}
		f.Open, f.Body, f.Author = gi.State == "open", gi.Body, gi.Author
		if ev.Mode != "summoned" {
			_, err := pw.s.st.CaseByNumber(pw.ws.ID, it.Number)
			f.HasCase = err == nil
			if !f.HasCase {
				f.WasOptedOut = pw.s.st.NodeSkippedForOptOut(pw.ws.ID, it.Number, n.ID)
			}
		}
	}
	comments, err := g.Comments(ctx, pw.token, name, it.Number)
	if err != nil {
		return f, err
	}
	assocByUser := map[string]string{}
	for _, c := range comments {
		if c.Author != "" && c.Association != "" {
			assocByUser[strings.ToLower(c.Author)] = c.Association
		}
	}
	// Trusted is the item's author, or someone with write access. Only a comment that has the opt-out
	// tag, or the summon phrase where summons are for the trusted only, needs it looked up.
	// When the bot only has Triage permission on a repo, GitHub refuses /collaborators/.../permission
	// ("Must have push access to view collaborator permission"); fall back to author_association.
	trusted := func(who, assoc, text string) (bool, error) {
		if strings.EqualFold(who, f.Author) {
			return true, nil
		}
		if !workflow.Stops(text, ev.StopTag) && !(ev.TrustedOnly && workflow.Summons(text, ev.SummonPhrase, ev.StopTag)) {
			return false, nil
		}
		role, err := pw.role(ctx, who)
		if err != nil && isCollaboratorPermDenied(err) {
			if assoc == "" {
				assoc = assocByUser[strings.ToLower(who)]
			}
			return associationWrites(assoc), nil
		}
		return writes(role), err
	}
	for _, c := range comments {
		if pw.login != "" && strings.EqualFold(c.Author, pw.login) {
			continue // what Autobot says itself is never an opt-out nor a summons
		}
		t, err := trusted(c.Author, c.Association, c.Body)
		if err != nil {
			return f, err
		}
		f.Comments = append(f.Comments, workflow.Comment{Author: c.Author, Body: c.Body, Trusted: t})
	}
	for i, e := range f.Events {
		if e.Kind == workflow.EvComments {
			if f.Events[i].Trusted, err = trusted(e.Who, assocByUser[strings.ToLower(e.Who)], e.Text); err != nil {
				return f, err
			}
		}
	}
	return f, nil
}

func writes(role string) bool { return role == "write" || role == "maintain" || role == "admin" }

// associationWrites reports whether GitHub's author_association identifies a repo maintainer or
// collaborator, used when a Triage-permission bot cannot query /collaborators/{user}/permission.
func associationWrites(assoc string) bool {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// isCollaboratorPermDenied reports whether GitHub refused /collaborators/{user}/permission because
// the workspace's GitHub identity intentionally holds Triage/Read rather than Push access.
func isCollaboratorPermDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "must have push access") || strings.Contains(msg, "view collaborator permission")
}

func (pw *pollWS) defaultBranch(ctx context.Context) (string, error) {
	if pw.branch == "" {
		b, err := pw.s.gh.DefaultBranch(ctx, pw.token, pw.ws.Name)
		if err != nil {
			return "", err
		}
		pw.branch = b
	}
	return pw.branch, nil
}

// role is a user's role on the repository, remembered for ten minutes.
func (pw *pollWS) role(ctx context.Context, user string) (string, error) {
	p, key := pw.s.poll, strings.ToLower(pw.ws.Name+"/"+user)
	p.mu.Lock()
	r, ok := p.roles[key]
	p.mu.Unlock()
	if ok && pw.now.Sub(r.at) < trustCacheFor {
		return r.role, nil
	}
	role, err := pw.s.gh.Role(ctx, pw.token, pw.ws.Name, user)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	p.roles[key] = roleSeen{role, pw.now}
	p.mu.Unlock()
	return role, nil
}

// matchesSuperSummon reports whether text matches a PR Super Review block's summon handle (or
// "@<botLogin>" as a fallback) using flexible syntax.
func (pw *pollWS) matchesSuperSummon(ev workflow.EventSettings, text string) bool {
	h := workflow.SuperSummonHandle(ev.SummonPhrase, pw.login)
	if h != "" && workflow.SuperSummons(text, h, pw.optOut) {
		return true
	}
	if pw.login != "" {
		botHandle := "@" + strings.TrimPrefix(pw.login, "@")
		if !strings.EqualFold(botHandle, h) && workflow.SuperSummons(text, botHandle, pw.optOut) {
			return true
		}
	}
	return false
}

// isAnySuperSummon reports whether text matches any PR Super Review block on the live PR canvas.
func (pw *pollWS) isAnySuperSummon(text string) bool {
	for _, n := range pw.nodes[workflow.PR] {
		if n.Type != workflow.PRSuperReview {
			continue
		}
		ev, err := workflow.EventSettingsOf(n)
		if err != nil {
			continue
		}
		if pw.matchesSuperSummon(ev, text) {
			return true
		}
	}
	return false
}

// decideSuperReviewNode checks pending PR comments for one explicit PR Super Review canvas block,
// verifies caller authorization (PR author / contributor / maintainer per block settings), and
// clones the latest completed review on the PR's current head commit using an allowed model.
func (pw *pollWS) decideSuperReviewNode(ctx context.Context, n workflow.Node) error {
	numbers, err := pw.s.st.PollPending(pw.ws.ID, workflow.PR, n.ID)
	if err != nil {
		return err
	}
	for _, num := range numbers {
		if err := pw.decideSuperReviewItem(ctx, n, num); err != nil {
			return err
		}
	}
	return nil
}

func (pw *pollWS) decideSuperReviewItem(ctx context.Context, n workflow.Node, number int) error {
	st := pw.s.st
	ev, _ := workflow.EventSettingsOf(n)
	ev = ev.WithOptOut(pw.optOut)
	it, err := st.PollItem(pw.ws.ID, number)
	if err != nil {
		return err
	}
	after, _, err := st.PollCursor(pw.ws.ID, workflow.PR, number, n.ID)
	if err != nil {
		return err
	}
	stored, err := st.PollEvents(pw.ws.ID, number, after)
	if err != nil {
		return err
	}
	done := func() error { return st.SetPollCursor(pw.ws.ID, number, n.ID, max(it.LastEvent, after)) }
	if len(stored) == 0 || !it.Open {
		return done()
	}

	var matched []store.PollEvent
	for _, e := range stored {
		if e.Kind == workflow.EvComments && pw.matchesSuperSummon(ev, e.Text) {
			matched = append(matched, e)
		}
	}
	if len(matched) == 0 {
		return done()
	}
	if !ev.AllowAuthor && !ev.AllowContributor && !ev.AllowMaintainer {
		pw.log(workflow.PR, number, n.ID, "Skipped: GitHub triggering is turned off on this block", 0)
		return done()
	}

	pr, err := pw.s.gh.PullRequest(ctx, pw.token, pw.ws.Name, number)
	if errors.Is(err, github.ErrNoRepo) {
		pw.log(workflow.PR, number, n.ID, "Skipped: GitHub no longer shows it", 0)
		return done()
	}
	if err != nil {
		return err
	}
	if pr.State != "open" {
		return done()
	}

	// Lazily fetch PR comments once if we need GitHub author_association for a non-author caller.
	var comments []github.Comment
	commentsLoaded := false
	assocOf := func(who string) (string, error) {
		if !commentsLoaded {
			var cerr error
			comments, cerr = pw.s.gh.Comments(ctx, pw.token, pw.ws.Name, number)
			if cerr != nil {
				return "", cerr
			}
			commentsLoaded = true
		}
		for i := len(comments) - 1; i >= 0; i-- {
			if strings.EqualFold(comments[i].Author, who) && comments[i].Association != "" {
				return strings.ToUpper(comments[i].Association), nil
			}
		}
		return "", nil
	}

	var authorized *store.PollEvent
	var lastDenied string
	for i := range matched {
		e := matched[i]
		ok, aerr := pw.canTriggerSuperReview(ctx, ev, pr.Author, e.Who, assocOf)
		if aerr != nil {
			return aerr
		}
		if ok {
			authorized = &e
			break
		}
		lastDenied = e.Who
	}
	if authorized == nil {
		pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Skipped: SuperAgent summon by @%s ignored (not authorized)", lastDenied), 0)
		return done()
	}

	shortSHA := pr.HeadSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	tok, err := st.LatestSuperReviewToken(pw.ws.ID, number, pr.HeadSHA)
	if errors.Is(err, store.ErrNotFound) {
		active, aerr := st.ItemHasActiveRun(pw.ws.ID, workflow.PR, number)
		if aerr != nil {
			return aerr
		}
		if active {
			// A review on this PR is already running; wait for it to finish and mint its token.
			return nil
		}
		pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Skipped: no eligible review on %s to escalate (requested by @%s)", shortSHA, authorized.Who), 0)
		return done()
	}
	if err != nil {
		return err
	}
	if !tok.UsedAt.IsZero() {
		pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Skipped: SuperAgent review already ran on %s (requested by @%s)", shortSHA, authorized.Who), 0)
		return done()
	}

	liveGraph := pw.graphs[workflow.PR]
	if !liveGraph.ReachableFrom(n.ID)[tok.NodeID] {
		pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Skipped: block is not linked to %s", tok.NodeID), 0)
		return done()
	}
	if pw.starts >= maxStarts {
		return nil
	}

	src, err := st.WorkflowRun(tok.SourceRun)
	if err != nil {
		return err
	}
	var srcGraph workflow.Graph
	if err := json.Unmarshal([]byte(src.Graph), &srcGraph); err != nil {
		return err
	}
	// Resolve allowed models from the live canvas block (falling back to source defaults if unset).
	defs := liveGraph.Defaults
	if !defs.Super.Set() {
		defs.Super = srcGraph.Defaults.Super
	}
	opts, _, defModel := pw.s.allowedSuperReviewModels(pw.ws.ID, workflow.Graph{Defaults: defs}, ev)
	chosen := selectSuperModelFromComment(authorized.Text, opts, defModel)
	if !chosen.Set() {
		pw.log(workflow.PR, number, n.ID, "Skipped: no allowed SuperAgent model configured", 0)
		return done()
	}

	claimed, err := st.ClaimSuperReviewToken(tok.Token)
	if err != nil {
		return err
	}
	if !claimed {
		pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Skipped: SuperAgent review already ran on %s", shortSHA), 0)
		return done()
	}

	newRunID, err := pw.s.launchSuperReview(ctx, pw.ws, src, srcGraph, n.ID, tok.NodeID, chosen, "@"+authorized.Who)
	if err != nil {
		_ = st.ResetSuperReviewToken(tok.Token)
		return err
	}
	_ = st.SetSuperReviewTokenRun(tok.Token, newRunID)
	pw.starts++
	pw.log(workflow.PR, number, n.ID, fmt.Sprintf("Started: SuperAgent review (%s) requested by @%s", chosen.Model, authorized.Who), newRunID)
	return done()
}

// canTriggerSuperReview checks whether commenter satisfies the PR Super Review block's configured
// GitHub caller permissions (PR author, contributor, or maintainer/collaborator).
func (pw *pollWS) canTriggerSuperReview(ctx context.Context, ev workflow.EventSettings, prAuthor, commenter string, assocOf func(string) (string, error)) (bool, error) {
	if ev.AllowAuthor && prAuthor != "" && strings.EqualFold(commenter, prAuthor) {
		return true, nil
	}
	if !ev.AllowContributor && !ev.AllowMaintainer {
		return false, nil
	}
	assoc, err := assocOf(commenter)
	if err != nil {
		return false, err
	}
	if ev.AllowMaintainer {
		switch assoc {
		case "OWNER", "MEMBER", "COLLABORATOR":
			return true, nil
		}
		role, rerr := pw.role(ctx, commenter)
		if rerr != nil {
			if !isCollaboratorPermDenied(rerr) {
				return false, rerr
			}
		} else if writes(role) {
			return true, nil
		}
	}
	if ev.AllowContributor {
		if assoc == "CONTRIBUTOR" || assoc == "OWNER" || assoc == "MEMBER" || assoc == "COLLABORATOR" {
			return true, nil
		}
		if ok, cerr := pw.s.st.HasContributorRecord(pw.ws.ID, commenter); cerr != nil {
			return false, cerr
		} else if ok {
			return true, nil
		}
	}
	return false, nil
}
