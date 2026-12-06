package store

import (
	"errors"
	"testing"
	"time"
)

func TestMultipleReviewerRequestApprovalsAndRejections(t *testing.T) {
	st := open(t)
	admin, err := st.CreateUser("admin", "Admin", "password12345", true)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := st.CreateWorkspace("org/repo", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Approving two consecutive reviewer requests must succeed without colliding on token_hash = ''.
	r1, raw1, err := st.CreateReviewerRequestWithCredit([]int64{ws.ID}, "alice", "gemini-4-neon", "note 1", true)
	if err != nil {
		t.Fatalf("create req 1: %v", err)
	}
	r2, raw2, err := st.CreateReviewerRequestWithCredit([]int64{ws.ID}, "bob", "gpt-6.2-astra", "note 2", true)
	if err != nil {
		t.Fatalf("create req 2: %v", err)
	}
	if _, err := st.ApproveReviewerRequestMulti(r1.ID, admin, []int64{ws.ID}, 90); err != nil {
		t.Fatalf("approve req 1: %v", err)
	}
	if _, err := st.ApproveReviewerRequestMulti(r2.ID, admin, []int64{ws.ID}, 90); err != nil {
		t.Fatalf("approve req 2 failed (regression of UNIQUE token_hash = ''): %v", err)
	}
	// Both approved tokens must authenticate cleanly.
	if tok, _, err := st.AuthenticateAPIToken(raw1); err != nil || tok.ReviewerDiscord != "alice" {
		t.Fatalf("auth raw1 failed: tok=%+v err=%v", tok, err)
	}
	if tok, _, err := st.AuthenticateAPIToken(raw2); err != nil || tok.ReviewerDiscord != "bob" {
		t.Fatalf("auth raw2 failed: tok=%+v err=%v", tok, err)
	}

	// Rejecting two consecutive reviewer requests must also succeed without colliding on token_hash = ''.
	r3, _, err := st.CreateReviewerRequestWithCredit([]int64{ws.ID}, "carol", "gemini-4-neon", "", false)
	if err != nil {
		t.Fatalf("create req 3: %v", err)
	}
	r4, _, err := st.CreateReviewerRequestWithCredit([]int64{ws.ID}, "dave", "gemini-4-neon", "", false)
	if err != nil {
		t.Fatalf("create req 4: %v", err)
	}
	if err := st.RejectReviewerRequest(r3.ID, admin); err != nil {
		t.Fatalf("reject req 3: %v", err)
	}
	if err := st.RejectReviewerRequest(r4.ID, admin); err != nil {
		t.Fatalf("reject req 4 failed: %v", err)
	}

	// Pending token lookup on already-decided tokens must return ErrNotFound.
	if _, err := st.PendingReviewerRequestByRawToken(raw1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for approved request token, got %v", err)
	}
}

func TestRevokeReviewerTokenAuthZAndLeaseRelease(t *testing.T) {
	st := open(t)
	admin, err := st.CreateUser("admin", "Admin", "password12345", true)
	if err != nil {
		t.Fatal(err)
	}
	member1, err := st.CreateUser("m1", "Member1", "password12345", false)
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := st.CreateUser("outsider", "Outsider", "password12345", false)
	if err != nil {
		t.Fatal(err)
	}
	ws1, err := st.CreateWorkspace("org/r1", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := st.CreateWorkspace("org/r2", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMembers(ws1.ID, []int64{member1.ID}, admin); err != nil {
		t.Fatal(err)
	}

	// Token spanning ws1 + ws2 created by admin.
	req, raw, err := st.CreateReviewerRequestWithCredit([]int64{ws1.ID, ws2.ID}, "alice", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.ApproveReviewerRequestMulti(req.ID, admin, []int64{ws1.ID, ws2.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}

	// Open & claim a review job on ws1 using tok.
	runID, err := st.StartWorkflowRun(WorkflowRun{
		WorkspaceID: ws1.ID, Kind: "pr", EventNode: "ev", Item: 42, HeadSHA: "headsha1", Graph: `{}`,
	}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.OpenReviewJob(ReviewJob{
		WorkspaceID: ws1.ID, RunID: runID, NodeID: "ext1", NodeName: "External Review",
		ItemKind: "pr", ItemNumber: 42, HeadSHA: "headsha1", Title: "PR 42",
		Instruction: "review it", Goal: "goal", LeaseMinutes: 30, ExpiresAt: time.Now().Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimReviewJob(ws1.ID, 0, tok, 30)
	if err != nil || claimed == nil || claimed.ID != job.ID {
		t.Fatalf("expected claim to succeed: job=%+v err=%v", claimed, err)
	}

	// Outsider and partial-member (only in ws1, not ws2) must NOT be able to revoke tok.
	if err := st.RevokeReviewerToken(outsider, tok.ID); err == nil {
		t.Fatalf("outsider must not revoke reviewer token")
	}
	if err := st.RevokeReviewerToken(member1, tok.ID); err == nil {
		t.Fatalf("partial workspace member must not revoke multi-repo reviewer token")
	}

	// Admin CAN revoke tok, which also releases the active review_job claim back to open.
	if err := st.RevokeReviewerToken(admin, tok.ID); err != nil {
		t.Fatalf("admin RevokeReviewerToken failed: %v", err)
	}
	if _, _, err := st.AuthenticateAPIToken(raw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked token must fail auth, got %v", err)
	}
	after, err := st.ReviewJobByID(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != "open" || after.ClaimedToken != 0 || after.ClaimID != "" {
		t.Fatalf("revoking token must release claimed job back to open: got %+v", after)
	}
}

func TestContributorLeaderboardAndTokenStats(t *testing.T) {
	st := open(t)
	admin, err := st.CreateUser("admin", "Admin", "password12345", true)
	if err != nil {
		t.Fatal(err)
	}
	ws1, err := st.CreateWorkspace("org/r1", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := st.CreateWorkspace("org/r2", admin, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Alice (public, 2 reviews on ws1), Bob (public, 1 review on ws1 + 1 on ws2),
	// SecretAnon (credit_public=false, 1 review on ws1), Carol (public, 0 reviews = On Deck).
	rAlice, _, err := st.CreateReviewerRequestWithCredit([]int64{ws1.ID}, "alice", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tokAlice, err := st.ApproveReviewerRequestMulti(rAlice.ID, admin, []int64{ws1.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	rBob, _, err := st.CreateReviewerRequestWithCredit([]int64{ws1.ID, ws2.ID}, "bob", "gpt-6.2-astra", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tokBob, err := st.ApproveReviewerRequestMulti(rBob.ID, admin, []int64{ws1.ID, ws2.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	rAnon, _, err := st.CreateReviewerRequestWithCredit([]int64{ws1.ID}, "secret_handle", "gemini-4-neon", "", false)
	if err != nil {
		t.Fatal(err)
	}
	tokAnon, err := st.ApproveReviewerRequestMulti(rAnon.ID, admin, []int64{ws1.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	rCarol, _, err := st.CreateReviewerRequestWithCredit([]int64{ws1.ID}, "carol", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApproveReviewerRequestMulti(rCarol.ID, admin, []int64{ws1.ID}, 90); err != nil {
		t.Fatal(err)
	}

	completeOne := func(wsID int64, pr int, tok *APIToken) {
		t.Helper()
		runID, err := st.StartWorkflowRun(WorkflowRun{
			WorkspaceID: wsID, Kind: "pr", EventNode: "ev", Item: pr, HeadSHA: "sha", Graph: `{}`,
		}, []string{"ev", "ext1"}, admin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.OpenReviewJob(ReviewJob{
			WorkspaceID: wsID, RunID: runID, NodeID: "ext1", NodeName: "External Review",
			ItemKind: "pr", ItemNumber: pr, HeadSHA: "sha", Title: "PR",
			Instruction: "inst", Goal: "goal", LeaseMinutes: 30, ExpiresAt: time.Now().Add(2 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		j, err := st.ClaimReviewJob(wsID, 0, tok, 30)
		if err != nil || j == nil {
			t.Fatalf("claim pr %d: j=%+v err=%v", pr, j, err)
		}
		if _, err := st.SubmitReviewJob(j.ID, j.ClaimID, tok, "looks good", "detailed report", tok.ReviewerModel); err != nil {
			t.Fatalf("submit pr %d: %v", pr, err)
		}
	}

	completeOne(ws1.ID, 1, tokAlice)
	completeOne(ws1.ID, 2, tokAlice)
	completeOne(ws1.ID, 3, tokBob)
	completeOne(ws2.ID, 4, tokBob)
	completeOne(ws1.ID, 5, tokAnon)

	// Admin per-token stats include EVERY token (including anonymous).
	stats, err := st.ReviewerStatsByToken([]int64{ws1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if stats[tokAlice.ID].TotalCompleted != 2 || stats[tokBob.ID].TotalCompleted != 1 || stats[tokAnon.ID].TotalCompleted != 1 {
		t.Fatalf("unexpected ws1 stats: %+v", stats)
	}

	// Leaderboard scoped to ws1 only: Alice (#1, 2), Bob (#2, 1), Anonymous=1, Carol in OnDeck; secret_handle NEVER exposed!
	lb, err := st.ContributorLeaderboard([]int64{ws1.ID}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if lb.TotalReviews != 4 || lb.AnonymousReviews != 1 {
		t.Fatalf("unexpected ws1 leaderboard totals: total=%d anon=%d", lb.TotalReviews, lb.AnonymousReviews)
	}
	if len(lb.Entries) != 2 || lb.Entries[0].Discord != "alice" || lb.Entries[0].Rank != 1 || lb.Entries[0].TotalReviews != 2 || lb.Entries[1].Discord != "bob" || lb.Entries[1].TotalReviews != 1 {
		t.Fatalf("unexpected ws1 leaderboard entries: %+v", lb.Entries)
	}
	if len(lb.OnDeck) != 1 || lb.OnDeck[0].Discord != "carol" {
		t.Fatalf("expected only carol in OnDeck (never anonymous): %+v", lb.OnDeck)
	}
}
