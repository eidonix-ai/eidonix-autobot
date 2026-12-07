package web

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// A deploy does not kill the runs in progress (Derek, 2026-11-24): a step that only computes (an Agent,
// a Decision, a Condition, a Node) and was cut off starts again, its run going back to the queue with
// what had finished kept; a Post, a Case Entry, a Test Run and an Approval never run twice; a dry run's
// steps are never started again (its values were only in memory).
func TestRestartRequeuesWhatMayRunAgain(t *testing.T) {
	old := queueEvery
	queueEvery = 50 * time.Millisecond
	t.Cleanup(func() { queueEvery = old })
	e := newGateEnv(t, 2)
	e.gate.openAll()
	post, _ := json.Marshal(workflow.PostSettings{Message: "hello", GitHub: true, Trial: true})
	e.saveGraph([]workflow.Node{events[0], e.gateAgent("A", "First"), e.gateAgent("B", "Second"), {ID: "P", Type: workflow.Post, Name: "Post", Settings: post}},
		[2]string{"ev1", "A"}, [2]string{"A", "B"})
	// cut makes a run as a process that died would leave it: the event finished, these steps running.
	cut := func(dry bool, running ...string) int64 {
		t.Helper()
		w, _ := e.st.Workflow(e.ws.ID, workflow.PR)
		id, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: e.ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: e.item(), DryRun: dry, Graph: w.Graph},
			[]string{"ev1", "A", "B", "P"}, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "ev1", Status: "done", Port: "out", Output: "PR First Ready", StartedAt: time.Unix(1000, 0), FinishedAt: time.Unix(1000, 0)})
		e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "ev2", Status: "skipped"})
		for _, n := range running {
			e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: n, Status: "running", StartedAt: time.Now()})
		}
		return id
	}
	agent, posting, dry := cut(false, "A"), cut(false, "P"), cut(true, "A")
	if err := e.st.StopOrphanWorkflows(workflow.Restartable); err != nil {
		t.Fatal(err)
	}
	if got := e.statuses(agent, posting, dry); got != "queued failed failed" {
		t.Fatalf("after the restart: %s", got)
	}
	if steps, _ := e.st.WorkflowSteps(posting); steps["P"].Status != "failed" {
		t.Fatalf("the Post was not failed: %+v", steps["P"])
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.ui.RunQueue(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	e.waitStatus(agent, "done")
	steps, _ := e.st.WorkflowSteps(agent)
	if steps["A"].Status != "done" || steps["B"].Status != "done" || !steps["ev1"].StartedAt.Equal(time.Unix(1000, 0)) {
		t.Fatalf("the run went on from where it was: %+v", steps)
	}
}

// A non-dry run caught cleanly between steps (e.g. waiting for a workspace slot right after an
// ExternalReview completed) must be requeued on restart so its pending downstream steps still run.
func TestRestartRequeuesRunWaitingBetweenSteps(t *testing.T) {
	old := queueEvery
	queueEvery = 50 * time.Millisecond
	t.Cleanup(func() { queueEvery = old })
	e := newGateEnv(t, 2)
	e.gate.openAll()
	e.saveGraph([]workflow.Node{events[0], e.gateAgent("A", "First"), e.gateAgent("B", "Second")},
		[2]string{"ev1", "A"}, [2]string{"A", "B"})
	w, _ := e.st.Workflow(e.ws.ID, workflow.PR)
	id, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: e.ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: e.item(), Graph: w.Graph},
		[]string{"ev1", "A", "B"}, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	// ev1 and A finished; B is still pending (as when waiting on acquireSlot after ExternalReview).
	e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "ev1", Status: "done", Port: "out", Output: "PR First Ready", StartedAt: time.Unix(1000, 0), FinishedAt: time.Unix(1000, 0)})
	e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "A", Status: "done", Port: "out", Output: "review done", StartedAt: time.Unix(1010, 0), FinishedAt: time.Unix(1020, 0)})
	if err := e.st.StopOrphanWorkflows(workflow.Restartable); err != nil {
		t.Fatal(err)
	}
	if got := e.statuses(id); got != "queued" {
		t.Fatalf("between-steps run after restart: got %q, want queued", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.ui.RunQueue(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	e.waitStatus(id, "done")
	steps, _ := e.st.WorkflowSteps(id)
	if steps["A"].Output != "review done" || steps["B"].Status != "done" {
		t.Fatalf("expected A kept and B completed: %+v", steps)
	}
}

// Only the steps that compute may run again.
func TestRestartableBlocks(t *testing.T) {
	g, _ := json.Marshal(workflow.Graph{Nodes: []workflow.Node{{ID: "a", Type: workflow.Agent}, {ID: "d", Type: workflow.Decision}, {ID: "c", Type: workflow.Condition},
		{ID: "j", Type: workflow.Junction}, {ID: "p", Type: workflow.Post}, {ID: "e", Type: workflow.CaseEntry}, {ID: "t", Type: workflow.TestRun}, {ID: "h", Type: workflow.Approval}}})
	for node, want := range map[string]bool{"a": true, "d": true, "c": true, "j": true, "p": false, "e": false, "t": false, "h": false, "missing": false} {
		if got := workflow.Restartable(string(g), node); got != want {
			t.Errorf("%s: %v, want %v", node, got, want)
		}
	}
}

type flakyResumeGH struct {
	fakeGitHub
	failCount atomic.Int32
}

func (g *flakyResumeGH) PullRequest(ctx context.Context, token, name string, number int) (*github.PullRequest, error) {
	if g.failCount.Add(-1) >= 0 {
		return nil, &github.TransientError{Err: errors.New("GitHub is limiting how often we can ask")}
	}
	return g.fakeGitHub.PullRequest(ctx, token, name, number)
}

// If GitHub returns a transient error (e.g. rate limit) when ResumeWorkflows starts after a
// restart, waiting runs must NOT be marked failed; they must retry in the background until resumed.
func TestResumeWorkflowsRetriesTransientGitHubError(t *testing.T) {
	oldDelays := resumeRetryDelays
	resumeRetryDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
	t.Cleanup(func() { resumeRetryDelays = oldDelays })

	e := newGateEnv(t, 2)
	e.gate.openAll()
	flaky := &flakyResumeGH{}
	flaky.failCount.Store(2) // fail initial resume + 1st retry, succeed on 2nd retry
	e.ui.gh = flaky

	extCfg, _ := json.Marshal(workflow.ExternalReviewSettings{Instruction: "Review", Goal: "Done"})
	gRaw, _ := json.Marshal(workflow.Graph{
		Nodes: []workflow.Node{
			events[0],
			{ID: "ext1", Type: workflow.ExternalReview, Name: "Frontier", Settings: extCfg},
			e.gateAgent("B", "After"),
		},
		Links: []workflow.Link{
			{From: "ev1", Out: "out", To: "ext1", In: "in"},
			{From: "ext1", Out: "completed", To: "B", In: "in"},
		},
	})
	cur, _ := e.st.Workflow(e.ws.ID, workflow.PR)
	if _, err := e.st.SaveWorkflow(e.ws.ID, workflow.PR, cur.Version, string(gRaw), e.admin); err != nil {
		t.Fatal(err)
	}

	w, _ := e.st.Workflow(e.ws.ID, workflow.PR)
	id, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: e.ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 7, Graph: w.Graph},
		[]string{"ev1", "ext1", "B"}, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "ev1", Status: "done", Port: "out", StartedAt: time.Unix(1000, 0), FinishedAt: time.Unix(1000, 0)})
	e.st.SetWorkflowStep(id, store.WorkflowStep{NodeID: "ext1", Status: "waiting", StartedAt: time.Unix(1001, 0)})
	// Pre-create a completed review job so once resumed, ext1 finishes and B runs to completion.
	job, err := e.st.OpenReviewJob(store.ReviewJob{
		WorkspaceID: e.ws.ID, RunID: id, NodeID: "ext1", NodeName: "Frontier",
		ItemKind: workflow.PR, ItemNumber: 7, HeadSHA: "deadbeef", Title: "PR", Instruction: "Review", Goal: "Done",
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := e.st.CreateReviewerRequestWithCredit([]int64{e.ws.ID}, "tester", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.st.ApproveReviewerRequestMulti(req.ID, e.admin, []int64{e.ws.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := e.st.ClaimReviewJob(e.ws.ID, job.ID, tok, 30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SubmitReviewJob(job.ID, claimed.ClaimID, tok, "LGTM", "All good", "gemini-4-neon"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	e.ui.ResumeWorkflows(ctx)

	// Immediately after the initial transient error, run MUST still be "running", not "failed".
	if got := e.statuses(id); got == "failed" {
		t.Fatalf("ResumeWorkflows marked waiting run failed on transient GitHub error")
	}
	e.waitStatus(id, "done")
	steps, _ := e.st.WorkflowSteps(id)
	if steps["ext1"].Status != "done" || steps["B"].Status != "done" {
		t.Fatalf("expected ext1 and B done after retry resume: %+v", steps)
	}
}
