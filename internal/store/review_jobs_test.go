package store

import (
	"errors"
	"testing"
	"time"
)

func TestReviewerTokensAndReviewJobsLifecycle(t *testing.T) {
	st := open(t)
	admin, err := st.CreateUser("derek", "Derek", "password12345", true)
	if err != nil {
		t.Fatal(err)
	}
	member, err := st.CreateUser("bob", "Bob", "password12345", false)
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := st.CreateUser("eve", "Eve", "password12345", false)
	if err != nil {
		t.Fatal(err)
	}

	ws, err := st.CreateWorkspace("o/r", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMembers(ws.ID, []int64{member.ID}, admin); err != nil {
		t.Fatal(err)
	}

	// Reviewer token requires Discord handle and agreed model; workspace_id=0 allows multi-repo access.
	if tokAll, _, err := st.CreateReviewerAPIToken(member, "", 0, "multi_dc", "claude-opus-5.5", 30); err != nil || tokAll.WorkspaceID != 0 || !tokAll.AllowsWorkspace(ws.ID) {
		t.Fatalf("expected multi-workspace reviewer token to succeed: tok=%+v err=%v", tokAll, err)
	}
	if _, _, err := st.CreateReviewerAPIToken(member, "", ws.ID, "", "claude-opus-5.5", 30); err == nil {
		t.Fatalf("expected error when reviewer_discord is blank")
	}
	if _, _, err := st.CreateReviewerAPIToken(member, "", ws.ID, "alice_dc", "", 30); err == nil {
		t.Fatalf("expected error when reviewer_model is blank")
	}
	// Non-member cannot issue a reviewer token for the workspace.
	if _, _, err := st.CreateReviewerAPIToken(outsider, "", ws.ID, "eve_dc", "claude-opus-5.5", 30); err == nil {
		t.Fatalf("outsider was allowed to issue reviewer token for workspace")
	}
	// Any logged-in member who can view the workspace CAN issue a reviewer token.
	tokOpus, rawOpus, err := st.CreateReviewerAPIToken(member, "", ws.ID, "@alice_dc", "claude-opus-5.5", 30)
	if err != nil {
		t.Fatalf("member CreateReviewerAPIToken: %v", err)
	}
	if !tokOpus.IsReviewer() || tokOpus.ReviewerDiscord != "alice_dc" || tokOpus.ReviewerModel != "claude-opus-5.5" || tokOpus.WorkspaceID != ws.ID {
		t.Fatalf("unexpected reviewer token metadata: %+v", tokOpus)
	}
	authed, _, err := st.AuthenticateAPIToken(rawOpus)
	if err != nil || !authed.IsReviewer() || authed.ReviewerDiscord != "alice_dc" || authed.ReviewerModel != "claude-opus-5.5" {
		t.Fatalf("AuthenticateAPIToken lost reviewer metadata: tok=%+v err=%v", authed, err)
	}
	tokSmall, _, err := st.CreateReviewerAPIToken(admin, "", ws.ID, "carol_dc", "deepseek-local", 30)
	if err != nil {
		t.Fatal(err)
	}

	// Open a review job requiring a frontier model.
	runID, err := st.StartWorkflowRun(WorkflowRun{
		WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 42, HeadSHA: "abc123", Graph: `{}`,
	}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.OpenReviewJob(ReviewJob{
		WorkspaceID:   ws.ID,
		RunID:         runID,
		NodeID:        "ext1",
		NodeName:      "External Frontier Review",
		ItemKind:      "pr",
		ItemNumber:    42,
		HeadSHA:       "abc123",
		Title:         "Fix KV alignment",
		Instruction:   "Review PR #42",
		Goal:          "Verdict + blockers",
		AllowedModels: "claude-opus-5.5, gemini-4-neon",
		LeaseMinutes:  15,
		ExpiresAt:     time.Now().Add(4 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-matching agreed model gets ErrNotFound on queue claim and error on explicit job claim.
	if _, err := st.ClaimReviewJob(ws.ID, 0, tokSmall, 15); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for disallowed model, got %v", err)
	}
	if _, err := st.ClaimReviewJob(ws.ID, job.ID, tokSmall, 15); err == nil {
		t.Fatalf("expected error claiming job with disallowed model")
	}

	// Matching reviewer token claims atomically.
	claimed, err := st.ClaimReviewJob(ws.ID, 0, tokOpus, 15)
	if err != nil {
		t.Fatalf("ClaimReviewJob: %v", err)
	}
	if claimed.ID != job.ID || claimed.Status != "claimed" || claimed.ClaimedDiscord != "alice_dc" || claimed.ClaimedModel != "claude-opus-5.5" {
		t.Fatalf("unexpected claimed job: %+v", claimed)
	}

	// Model spoof on submit must be rejected.
	if _, err := st.SubmitReviewJob(job.ID, claimed.ClaimID, tokOpus, "ok", "looks good", "gpt-99"); err == nil {
		t.Fatalf("expected model mismatch rejection on SubmitReviewJob")
	}

	// Stale claim_id must NOT be able to release or submit another slot's fresh lease!
	oldClaimID := claimed.ClaimID
	rel, err := st.ReleaseReviewJob(job.ID, oldClaimID, tokOpus)
	if err != nil || rel.Status != "open" {
		t.Fatalf("ReleaseReviewJob: job=%+v err=%v", rel, err)
	}
	reclaimed, err := st.ClaimReviewJob(ws.ID, job.ID, tokOpus, 15)
	if err != nil || reclaimed.ClaimID == "" || reclaimed.ClaimID == oldClaimID {
		t.Fatalf("second ClaimReviewJob should mint a distinct claim_id: old=%q new=%+v err=%v", oldClaimID, reclaimed, err)
	}
	if _, err := st.SubmitReviewJob(job.ID, oldClaimID, tokOpus, "stale", "stale report", "claude-opus-5.5"); err == nil {
		t.Fatalf("stale claim_id must be rejected on SubmitReviewJob")
	}
	if _, err := st.ReleaseReviewJob(job.ID, oldClaimID, tokOpus); err == nil {
		t.Fatalf("stale claim_id must be rejected on ReleaseReviewJob")
	}
	// Simulate lease expiry in DB and verify ListReviewJobs / ClaimReviewJob re-opens it.
	if _, err := st.db.Exec(`UPDATE review_jobs SET lease_expires = ? WHERE id = ?`, now()-10, job.ID); err != nil {
		t.Fatal(err)
	}
	openJobs, err := st.ListReviewJobs(ws.ID, "open", 10)
	if err != nil || len(openJobs) != 1 || openJobs[0].ID != job.ID {
		t.Fatalf("expected expired lease to return job to open; got %+v err=%v", openJobs, err)
	}

	// Re-claim, heartbeat, and submit cleanly with matching claim_id.
	finalClaim, err := st.ClaimReviewJob(ws.ID, job.ID, tokOpus, 15)
	if err != nil {
		t.Fatal(err)
	}
	if hb, err := st.HeartbeatReviewJob(job.ID, finalClaim.ClaimID, tokOpus, 30); err != nil || hb.LeaseExpires.Before(time.Now().Add(20*time.Minute)) {
		t.Fatalf("HeartbeatReviewJob failed: hb=%+v err=%v", hb, err)
	}
	done, err := st.SubmitReviewJob(job.ID, finalClaim.ClaimID, tokOpus, "", "### Recommendation: Ready To Merge\n\nAll good.", "claude-opus-5.5")
	if err != nil {
		t.Fatalf("SubmitReviewJob: %v", err)
	}
	if done.Status != "completed" || done.SubmittedDiscord != "alice_dc" || done.SubmittedModel != "claude-opus-5.5" || done.Summary == "" {
		t.Fatalf("unexpected completed job: %+v", done)
	}

	// StopWorkflowRun cancels any open/claimed review jobs atomically.
	run2, err := st.StartWorkflowRun(WorkflowRun{
		WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 43, HeadSHA: "def456", Graph: `{}`,
	}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job2, err := st.OpenReviewJob(ReviewJob{
		WorkspaceID: ws.ID, RunID: run2, NodeID: "ext1", ItemKind: "pr", ItemNumber: 43,
		HeadSHA: "def456", Instruction: "Review #43", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := st.ClaimReviewJob(ws.ID, job2.ID, tokOpus, 15)
	if err != nil {
		t.Fatal(err)
	}
	if stopped, _, err := st.StopWorkflowRun(run2, "derek"); err != nil || !stopped {
		t.Fatalf("StopWorkflowRun: stopped=%v err=%v", stopped, err)
	}
	got2, err := st.ReviewJobByID(job2.ID)
	if err != nil || got2.Status != "cancelled" {
		t.Fatalf("expected cancelled job after StopWorkflowRun, got %+v err=%v", got2, err)
	}
	if _, err := st.SubmitReviewJob(job2.ID, c2.ClaimID, tokOpus, "ok", "late review", "claude-opus-5.5"); err == nil {
		t.Fatalf("late SubmitReviewJob on cancelled job must fail")
	}

	// Deleting a workspace revokes tokens pinned to that workspace ID so a reused rowid can never inherit them.
	if err := st.DeleteWorkspace(ws.ID); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	if _, _, err := st.AuthenticateAPIToken(rawOpus); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected pinned reviewer token to be revoked after DeleteWorkspace, got err=%v", err)
	}
}

func TestReviewJobResilienceAgainstTokenWaste(t *testing.T) {
	st := open(t)
	admin, err := st.CreateUser("admin", "Admin", "password12345", true)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := st.CreateWorkspace("org/resilient", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tokA, _, err := st.CreateReviewerAPIToken(admin, "", ws.ID, "alice", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	tokB, _, err := st.CreateReviewerAPIToken(admin, "", ws.ID, "bob", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-claim stale-PR guard: if PR #10 moved to a new head_sha in items BEFORE claim,
	//    ClaimReviewJob must auto-cancel job10 and skip straight to fresh PR #11 without wasting tokens.
	if err := st.SaveItem(ws.ID, Item{Number: 10, Kind: "pr", State: "open", Title: "Moved PR"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE items SET head_sha = 'newsha999' WHERE workspace_id = ? AND number = 10`, ws.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveItem(ws.ID, Item{Number: 11, Kind: "pr", State: "open", Title: "Fresh PR"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE items SET head_sha = 'freshsha1' WHERE workspace_id = ? AND number = 11`, ws.ID); err != nil {
		t.Fatal(err)
	}
	run10, err := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 10, HeadSHA: "oldsha000", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job10, err := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run10, NodeID: "ext1", ItemKind: "pr", ItemNumber: 10, HeadSHA: "oldsha000", Instruction: "stale", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	run11, err := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 11, HeadSHA: "freshsha1", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job11, err := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run11, NodeID: "ext1", ItemKind: "pr", ItemNumber: 11, HeadSHA: "freshsha1", Instruction: "fresh", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimReviewJob(ws.ID, 0, tokA, 15)
	if err != nil || claimed.ID != job11.ID {
		t.Fatalf("expected ClaimReviewJob to skip stale PR #10 and claim fresh job #%d, got %+v err=%v", job11.ID, claimed, err)
	}
	got10, err := st.ReviewJobByID(job10.ID)
	if err != nil || got10.Status != "cancelled" {
		t.Fatalf("expected stale job #%d to be auto-cancelled before claim, got %+v err=%v", job10.ID, got10, err)
	}

	// 2. Late submission grace (still claimed past lease_expires, nobody else reclaimed): MUST SUCCEED.
	if _, err := st.db.Exec(`UPDATE review_jobs SET lease_expires = ? WHERE id = ?`, now()-30, job11.ID); err != nil {
		t.Fatal(err)
	}
	done11, err := st.SubmitReviewJob(job11.ID, claimed.ClaimID, tokA, "summary 11", "full verified report 11", "gemini-4-neon")
	if err != nil || done11.Status != "completed" {
		t.Fatalf("late submission when nobody else reclaimed must succeed, got %+v err=%v", done11, err)
	}

	// 3. Idempotent retry of submit_review_job after a dropped response: MUST SUCCEED for same token+claim_id,
	//    and MUST FAIL for a different reviewer token.
	retry11, err := st.SubmitReviewJob(job11.ID, claimed.ClaimID, tokA, "summary 11", "full verified report 11", "gemini-4-neon")
	if err != nil || retry11.Status != "completed" {
		t.Fatalf("idempotent retry for same token+claim_id must succeed, got %+v err=%v", retry11, err)
	}
	if _, err := st.SubmitReviewJob(job11.ID, claimed.ClaimID, tokB, "hijack", "hijack", "gemini-4-neon"); err == nil {
		t.Fatalf("different reviewer token must not succeed on already-completed job")
	}

	// 4. Late submission grace even after another poller released the expired lease back to 'open'
	//    (as long as nobody else claimed it yet!): MUST SUCCEED instead of wasting tokens.
	run12, err := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 12, HeadSHA: "sha12", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job12, err := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run12, NodeID: "ext1", ItemKind: "pr", ItemNumber: 12, HeadSHA: "sha12", Instruction: "review 12", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	c12, err := st.ClaimReviewJob(ws.ID, job12.ID, tokA, 15)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE review_jobs SET lease_expires = ? WHERE id = ?`, now()-30, job12.ID); err != nil {
		t.Fatal(err)
	}
	// Another worker polls ListReviewJobs, releasing job12 back to 'open'.
	if _, err := st.ListReviewJobs(ws.ID, "open", 10); err != nil {
		t.Fatal(err)
	}
	done12, err := st.SubmitReviewJob(job12.ID, c12.ClaimID, tokA, "summary 12", "late but unclaimed report 12", "gemini-4-neon")
	if err != nil || done12.Status != "completed" || done12.SubmittedDiscord != "alice" {
		t.Fatalf("late submission on unclaimed open job must succeed, got %+v err=%v", done12, err)
	}

	// 5. Fair load distribution: while tokB is online & idle, already-busy tokA defers claiming a
	//    fresh (<5m) second job so tokB gets first crack; once tokB is busy (or job >= 5m old), tokA can claim.
	if _, err := st.db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE id IN (?, ?)`, now(), tokA.ID, tokB.ID); err != nil {
		t.Fatal(err)
	}
	run13, _ := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 13, HeadSHA: "sha13", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	job13, _ := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run13, NodeID: "ext1", ItemKind: "pr", ItemNumber: 13, HeadSHA: "sha13", Instruction: "r13", ExpiresAt: time.Now().Add(time.Hour)})
	run14, _ := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 14, HeadSHA: "sha14", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	job14, _ := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run14, NodeID: "ext1", ItemKind: "pr", ItemNumber: 14, HeadSHA: "sha14", Instruction: "r14", ExpiresAt: time.Now().Add(time.Hour)})

	if c13, err := st.ClaimReviewJob(ws.ID, 0, tokA, 15); err != nil || c13.ID != job13.ID {
		t.Fatalf("idle tokA should claim job13: got %+v err=%v", c13, err)
	}
	// tokA already holds job13, tokB is online & idle, job14 is fresh -> tokA must defer!
	if c14, err := st.ClaimReviewJob(ws.ID, 0, tokA, 15); !errors.Is(err, ErrNotFound) {
		t.Fatalf("already-busy tokA should defer fresh job14 while idle peer tokB is online: got %+v err=%v", c14, err)
	}
	// Idle tokB claims job14 immediately!
	if c14b, err := st.ClaimReviewJob(ws.ID, 0, tokB, 15); err != nil || c14b.ID != job14.ID {
		t.Fatalf("idle peer tokB should claim job14: got %+v err=%v", c14b, err)
	}
	// Now both tokA and tokB are busy (zero idle peers) -> tokA can immediately claim a 3rd fresh job!
	run15, _ := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 15, HeadSHA: "sha15", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	job15, _ := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: run15, NodeID: "ext1", ItemKind: "pr", ItemNumber: 15, HeadSHA: "sha15", Instruction: "r15", ExpiresAt: time.Now().Add(time.Hour)})
	if c15, err := st.ClaimReviewJob(ws.ID, 0, tokA, 15); err != nil || c15.ID != job15.ID {
		t.Fatalf("when no idle peers exist, busy tokA should claim job15 immediately: got %+v err=%v", c15, err)
	}
}

func TestOpenReviewJobReopensCancelledOrTimedOut(t *testing.T) {
	st := open(t)
	admin, _ := st.CreateUser("admin", "Admin", "password12345", true)
	ws, _ := st.CreateWorkspace("o/r", admin, "", "")
	runID, err := st.StartWorkflowRun(WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 538, HeadSHA: "oldsha", Graph: `{}`}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	j1, err := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: runID, NodeID: "ext1", ItemKind: "pr", ItemNumber: 538, HeadSHA: "oldsha", Instruction: "old", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil || j1.Status != "open" {
		t.Fatalf("open j1: %+v err=%v", j1, err)
	}
	if err := st.CancelSupersededReviewJobs(ws.ID, 538, "newsha"); err != nil {
		t.Fatal(err)
	}
	cancelled, _ := st.ReviewJobFor(runID, "ext1")
	if cancelled.Status != "cancelled" {
		t.Fatalf("want cancelled, got %s", cancelled.Status)
	}
	// Resuming the run must reopen the cancelled job with the fresh SHA instead of returning the old cancelled row.
	j2, err := st.OpenReviewJob(ReviewJob{WorkspaceID: ws.ID, RunID: runID, NodeID: "ext1", ItemKind: "pr", ItemNumber: 538, HeadSHA: "newsha", Instruction: "fresh", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if j2.Status != "open" || j2.HeadSHA != "newsha" || j2.Instruction != "fresh" || !j2.FinishedAt.IsZero() {
		t.Fatalf("expected reopened open job on newsha, got %+v", j2)
	}
}
