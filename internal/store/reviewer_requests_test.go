package store

import (
	"errors"
	"testing"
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
