package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// PR Backlog and Issue Backlog are canvas event blocks: while their workflow is Live and the
// workspace is idle (0 queued, 0 waiting on approval slots, active PR/Issue runs < IdleSlots),
// they pick open items with no case file and no prior non-dry run, honoring order and filters.
func TestBacklogCatchUpPRAndIssue(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetOptOutTag(ws, "#autobot:ignore", derek); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

	// PR workflow with a PR Backlog event block (newest first, 1 idle slot, skips drafts & bots).
	prEv := workflow.DefaultEvent(workflow.PRBacklog)
	prEv.WaitCI = "no"
	prEv.BacklogOrder = "newest"
	prEv.IdleSlots = 1
	prG := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "evpr", Type: workflow.PRBacklog, Settings: raw(prEv)},
			{ID: "cepr", Type: workflow.CaseEntry, Name: "Note", Settings: raw(workflow.CaseEntrySettings{Entry: "Reviewed #{pr:number}", Finalize: true})},
		},
		Links: []workflow.Link{{From: "evpr", Out: "out", To: "cepr", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(prG)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	// Issue workflow with an Issue Backlog event block (oldest first, 1 idle slot).
	isEv := workflow.DefaultEvent(workflow.IssueBacklog)
	isEv.BacklogOrder = "oldest"
	isEv.IdleSlots = 1
	isG := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "evis", Type: workflow.IssueBacklog, Settings: raw(isEv)},
			{ID: "ceis", Type: workflow.CaseEntry, Name: "Note", Settings: raw(workflow.CaseEntrySettings{Entry: "Triaged #{issue:number}", Finalize: true})},
		},
		Links: []workflow.Link{{From: "evis", Out: "out", To: "ceis", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.Issue, 0, string(raw(isG)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.Issue, true, derek); err != nil {
		t.Fatal(err)
	}

	// Mark the local item index ready and populate open PRs + issues.
	if err := e.st.IndexSet(ws.ID, "backfill_phase", "done"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, it := range []store.Item{
		{Number: 10, Kind: workflow.PR, Title: "Already has case", State: "open", Author: "alice", Base: "main", Updated: now.Add(-5 * time.Hour)},
		{Number: 11, Kind: workflow.PR, Title: "Opted out PR", Body: "please #autobot:ignore", State: "open", Author: "alice", Base: "main", Updated: now.Add(-4 * time.Hour)},
		{Number: 12, Kind: workflow.PR, Title: "Draft PR", State: "open", Draft: true, Author: "alice", Base: "main", Updated: now.Add(-3 * time.Hour)},
		{Number: 13, Kind: workflow.PR, Title: "Bot PR", State: "open", Author: "dependabot[bot]", Base: "main", Updated: now.Add(-2 * time.Hour)},
		{Number: 7, Kind: workflow.PR, Title: "Retry uploads", State: "open", Author: "alice", Base: "main", Updated: now.Add(-1 * time.Hour)},
		{Number: 8, Kind: workflow.Issue, Title: "Uploads hang", State: "open", Author: "bob", Updated: now.Add(-3 * time.Hour)},
	} {
		if err := e.st.SaveItem(ws.ID, it, nil); err != nil {
			t.Fatal(err)
		}
	}
	// #10 already has a real case file -> ineligible.
	if _, _, err := e.st.OpenCase(ws, 10, workflow.PR, "Already has case", "opened"); err != nil {
		t.Fatal(err)
	}
	// #7 has only a prior dry run -> still eligible!
	if _, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "evpr", Item: 7, DryRun: true, Graph: "{}", Status: "done"}, nil, derek); err != nil {
		t.Fatal(err)
	}

	// Verify the PR Backlog settings modal renders and saves via HTTP.
	b := e.signIn("derek")
	if _, form := b.get("/w/o/r/workflows/pr/nodes/evpr"); !strings.Contains(form, `name="backlog_order"`) || !strings.Contains(form, `name="idle_slots"`) {
		t.Fatalf("PR Backlog settings form missing fields:\n%s", form)
	}
	w, _ := e.st.Workflow(ws.ID, workflow.PR)
	if code, _, out := b.post("/w/o/r/workflows/pr/nodes/evpr", url.Values{
		"csrf": {b.csrf()}, "version": {itoa(int64(w.Version))}, "name": {"PR Backlog"},
		"backlog_order": {"newest"}, "idle_slots": {"1"}, "authors": {"skip_bots"}, "over_limit": {"skip"}, "wait_ci": {"no"},
	}); code != http.StatusOK {
		t.Fatalf("save PR Backlog block: %d %s", code, out)
	}

	// Verify low priority: while a PR/Issue run holds a slot (idle_slots=1), backlogRound starts NOTHING.
	e.ui.slots.mu.Lock()
	e.ui.slots.take(999, slotPool{ws: ws.ID})
	e.ui.slots.mu.Unlock()
	e.ui.backlogRound(t.Context())
	if runs, _ := e.st.WorkflowRuns(ws.ID, 20); len(runs) != 1 {
		t.Fatalf("backlog started while workspace was busy: %+v", runs)
	}
	e.ui.slots.mu.Lock()
	delete(e.ui.slots.held, 999)
	e.ui.slots.mu.Unlock()

	// Verify low priority: while a queued PR/Issue run exists, backlogRound starts NOTHING.
	qid, _ := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "evpr", Item: 99, Status: "queued", Graph: "{}"}, nil, derek)
	e.ui.backlogRound(t.Context())
	if runs, _ := e.st.WorkflowRuns(ws.ID, 20); len(runs) != 2 {
		t.Fatalf("backlog started while a run was queued: %+v", runs)
	}
	e.st.StopWorkflowRun(qid, "derek")

	// Round 1 (idle): LiveWorkflows orders by kind ("issue" then "pr"), so Issue #8 starts first.
	e.ui.backlogRound(t.Context())
	waitFor(t, "Issue #8 backlog run to finish", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 20)
		for _, r := range runs {
			if r.Kind == workflow.Issue && r.Item == 8 && !r.DryRun {
				return r.Status == "done"
			}
		}
		return false
	})

	// Round 2 (idle): no more eligible issues -> moves to PR Backlog and starts #7
	// (skipping #10 has case, #11 opt-out, #12 draft, #13 bot).
	e.ui.backlogRound(t.Context())
	var prRunID int64
	waitFor(t, "PR #7 backlog run to finish", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 20)
		for _, r := range runs {
			if r.Kind == workflow.PR && r.Item == 7 && !r.DryRun {
				prRunID = r.ID
				return r.Status == "done"
			}
		}
		return false
	})
	if prRunID == 0 {
		t.Fatal("expected a backlog run for PR #7")
	}
	if _, body := b.get("/w/o/r/workflow-runs"); !strings.Contains(body, "by Backlog") {
		t.Errorf("Runs page should attribute catch-up run to Backlog")
	}

	// Verify #11 (opt-out), #12 (draft), #13 (bot) were NEVER started.
	runs, _ := e.st.WorkflowRuns(ws.ID, 50)
	for _, r := range runs {
		if r.Item == 11 || r.Item == 12 || r.Item == 13 {
			t.Errorf("ineligible PR #%d was started by backlog: %+v", r.Item, r)
		}
	}
}

func TestBacklogPriorityOrderAndIntakeLabelEligibility(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

	isEv := workflow.DefaultEvent(workflow.IssueBacklog)
	isEv.BacklogOrder = "priority"
	isEv.IdleSlots = 1
	isG := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "evopen", Type: "issue_opened"},
			{ID: "evis", Type: workflow.IssueBacklog, Settings: raw(isEv)},
			{ID: "ceis", Type: workflow.CaseEntry, Name: "Note", Settings: raw(workflow.CaseEntrySettings{Entry: "Resolved #{issue:number}", Finalize: true})},
		},
		Links: []workflow.Link{{From: "evis", Out: "out", To: "ceis", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.Issue, 0, string(raw(isG)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.Issue, true, derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.IndexSet(ws.ID, "backfill_phase", "done"); err != nil {
		t.Fatal(err)
	}

	// Verify UI renders and saves backlog_order="priority".
	b := e.signIn("derek")
	if _, form := b.get("/w/o/r/workflows/issue/nodes/evis"); !strings.Contains(form, `value="priority"`) {
		t.Fatalf("Issue Backlog form missing priority option:\n%s", form)
	}
	w, _ := e.st.Workflow(ws.ID, workflow.Issue)
	if code, _, out := b.post("/w/o/r/workflows/issue/nodes/evis", url.Values{
		"csrf": {b.csrf()}, "version": {itoa(int64(w.Version))}, "name": {"Issue Backlog"},
		"backlog_order": {"priority"}, "idle_slots": {"1"},
	}); code != http.StatusOK {
		t.Fatalf("save priority order: %d %s", code, out)
	}

	now := time.Now().UTC().Truncate(time.Second)
	seed := []struct {
		num    int
		labels []string
	}{
		{101, []string{"priority:P2", "performance"}},
		{102, []string{"priority:P1", "enhancement"}},
		{103, []string{"priority:P1", "bug"}},
		{104, []string{"priority:P0", "bug"}},
		{105, []string{"priority:P1", "bug", "triage:design-review"}}, // deferred -> skipped
		{106, []string{"priority:P0", "duplicate"}},                  // non-actionable -> skipped
		{107, nil},                                                   // unlabeled -> last
	}
	for _, s := range seed {
		it := store.Item{Number: s.num, Kind: workflow.Issue, Title: "Issue", State: "open", Author: "alice", Labels: s.labels, Updated: now}
		if err := e.st.SaveItem(ws.ID, it, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Issue #104 already ran a labeling-only issue_opened run (no case file created, status="done"):
	// it must STILL be the #1 candidate for Issue Backlog!
	if _, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.Issue, EventNode: "evopen", Item: 104, Graph: "{}", Status: "done",
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	cands, err := e.st.BacklogCandidates(ws.ID, workflow.Issue, "evis", "priority", 20)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, c := range cands {
		got = append(got, c.Number)
	}
	want := []int{104, 103, 102, 101, 107}
	if len(got) != len(want) {
		t.Fatalf("priority candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("priority candidates = %v, want %v", got, want)
		}
	}
}

func TestBacklogIncludesDraftLabelOnlyPRs(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, num := range []int{201, 202, 203} {
		if err := e.st.SaveItem(ws.ID, store.Item{
			Number: num, Kind: workflow.PR, Title: "PR", State: "open", Author: "alice", Base: "main", Updated: now,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// #201: draft-label-only case -> MUST remain eligible for PR Backlog!
	c201, _, err := e.st.OpenCase(ws, 201, workflow.PR, "PR", "Opened by draft labeler")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetCaseValue(c201.UUID, "classify_draft", "enhancement", "opt2clsdrf01")
	_ = e.st.SetCaseValue(c201.UUID, "classify_draft.report", "Selected: enhancement", "opt2clsdrf01")
	_ = e.st.SetCaseValue(c201.UUID, "apply_draft_labels", "Added: enhancement", "opt2appdrf01")
	_, _ = e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "opt2prdrft01", Item: 201, Graph: "{}", Status: "done",
	}, nil, nil)

	// #202: reviewed case (has value_proposition.report) -> ineligible.
	c202, _, err := e.st.OpenCase(ws, 202, workflow.PR, "PR", "Reviewed")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetCaseValue(c202.UUID, "classify_draft", "enhancement", "opt2clsdrf01")
	_ = e.st.SetCaseValue(c202.UUID, "value_proposition.report", "Strong fit", "k9k6c0o8s4zf")

	// #203: manually opened case (no case_values) -> ineligible.
	if _, _, err := e.st.OpenCase(ws, 203, workflow.PR, "PR", "Manual case"); err != nil {
		t.Fatal(err)
	}

	cands, err := e.st.BacklogCandidates(ws.ID, workflow.PR, "xfxxbn22tlob", "newest", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].Number != 201 {
		t.Fatalf("BacklogCandidates = %+v, want only PR #201", cands)
	}
	cnt, err := e.st.BacklogCount(ws.ID, workflow.PR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("BacklogCount = %d, want 1", cnt)
	}

	// Custom canvas-configured SkipLabels and PriorityLabels must override built-in defaults.
	for _, s := range []struct {
		num    int
		labels []string
	}{
		{301, []string{"custom:low"}},
		{302, []string{"custom:urgent"}},
		{303, []string{"custom:skipme"}},
	} {
		_ = e.st.SaveItem(ws.ID, store.Item{Number: s.num, Kind: workflow.Issue, Title: "Issue", State: "open", Author: "alice", Labels: s.labels, Updated: now}, nil)
	}
	customCands, err := e.st.BacklogCandidates(ws.ID, workflow.Issue, "evis", "priority", 20, store.BacklogOptions{
		SkipLabels:     []string{"custom:skipme"},
		PriorityLabels: []string{"custom:urgent", "custom:low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(customCands) != 2 || customCands[0].Number != 302 || customCands[1].Number != 301 {
		t.Fatalf("custom backlog candidates = %+v, want [302, 301]", customCands)
	}
}

type countingBacklogGH struct {
	fakeGitHub
	prCalls atomic.Int32
}

func (g *countingBacklogGH) PullRequest(ctx context.Context, token, name string, number int) (*github.PullRequest, error) {
	g.prCalls.Add(1)
	return g.fakeGitHub.PullRequest(ctx, token, name, number)
}

func TestBacklogReviewedHeadCachesSkipWithoutRequeryingGitHub(t *testing.T) {
	e := newEnv(t)
	cg := &countingBacklogGH{}
	e.ui.gh = cg
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	prEv := workflow.DefaultEvent(workflow.PRBacklog)
	prEv.WaitCI = "no"
	prEv.BacklogOrder = "newest"
	prEv.IdleSlots = 2
	prG := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "evpr", Type: workflow.PRBacklog, Settings: raw(prEv)},
			{ID: "cepr", Type: workflow.CaseEntry, Name: "Note", Settings: raw(workflow.CaseEntrySettings{Entry: "Reviewed #{pr:number}", Finalize: true})},
		},
		Links: []workflow.Link{{From: "evpr", Out: "out", To: "cepr", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(prG)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.IndexSet(ws.ID, "backfill_phase", "done"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := e.st.SaveItem(ws.ID, store.Item{
		Number: 7, Kind: workflow.PR, Title: "Already has head_sha run", State: "open", Author: "alice", Base: "main", Updated: now,
	}, nil); err != nil {
		t.Fatal(err)
	}
	prInfo, err := cg.fakeGitHub.PullRequest(t.Context(), "tok-good", "o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	// Prior non-backlog done run on the same HeadSHA (e.g., draft classifier) makes HasReviewedHead return true.
	if _, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "opt2prdrft01", Item: 7, HeadSHA: prInfo.HeadSHA, Graph: "{}", Status: "done",
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	// First tick fetches #42 once and records it in backlog skipped cache.
	e.ui.backlogRound(t.Context())
	if got := cg.prCalls.Load(); got != 1 {
		t.Fatalf("first backlogRound made %d PullRequest calls, want 1", got)
	}
	// Second and third ticks must NOT re-query GitHub while UpdatedAt has not changed.
	e.ui.backlogRound(t.Context())
	e.ui.backlogRound(t.Context())
	if got := cg.prCalls.Load(); got != 1 {
		t.Fatalf("subsequent backlogRounds re-queried GitHub (total %d PullRequest calls, want 1)", got)
	}
}
