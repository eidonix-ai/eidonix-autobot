package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/repo"
	"github.com/eidonix-ai/autobot/internal/store"
)

func TestProvidersContributorManagementAndJoinLinkLeaderboard(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws1, err := e.st.CreateWorkspace("org/repo1", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("org/repo2", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := e.st.CreateContributeInvite(admin, "Community Pool", []int64{ws1.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Create and approve two reviewers on ws1 (one public, one anonymous) and one on ws2.
	rPub, _, err := e.st.CreateReviewerRequestWithCredit([]int64{ws1.ID}, "public_hero", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	tokPub, err := e.st.ApproveReviewerRequestMulti(rPub.ID, admin, []int64{ws1.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	rAnon, _, err := e.st.CreateReviewerRequestWithCredit([]int64{ws1.ID}, "hidden_ninja", "gpt-6.2-astra", "", false)
	if err != nil {
		t.Fatal(err)
	}
	tokAnon, err := e.st.ApproveReviewerRequestMulti(rAnon.ID, admin, []int64{ws1.ID}, 90)
	if err != nil {
		t.Fatal(err)
	}
	rOther, _, err := e.st.CreateReviewerRequestWithCredit([]int64{ws2.ID}, "other_repo_rev", "gemini-4-neon", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApproveReviewerRequestMulti(rOther.ID, admin, []int64{ws2.ID}, 90); err != nil {
		t.Fatal(err)
	}

	// Complete 1 review by public_hero and 1 by hidden_ninja on ws1.
	for i, pr := range []int{11, 12} {
		runID, err := e.st.StartWorkflowRun(store.WorkflowRun{
			WorkspaceID: ws1.ID, Kind: "pr", EventNode: "ev", Item: pr, HeadSHA: "sha", Graph: `{}`,
		}, []string{"ev", "ext1"}, admin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.OpenReviewJob(store.ReviewJob{
			WorkspaceID: ws1.ID, RunID: runID, NodeID: "ext1", NodeName: "External Review",
			ItemKind: "pr", ItemNumber: pr, HeadSHA: "sha", Title: "PR",
			Instruction: "inst", Goal: "goal", LeaseMinutes: 30, ExpiresAt: time.Now().Add(2 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		activeTok := tokPub
		if i == 1 {
			activeTok = tokAnon
		}
		j, err := e.st.ClaimReviewJob(ws1.ID, 0, activeTok, 30)
		if err != nil || j == nil {
			t.Fatalf("claim failed: %v", err)
		}
		if _, err := e.st.SubmitReviewJob(j.ID, j.ClaimID, activeTok, "summary", "report body", activeTok.ReviewerModel); err != nil {
			t.Fatalf("submit failed: %v", err)
		}
	}

	anon := e.browser()

	// 1. Uninvited /contribute/leaderboard must NOT leak contributor handles.
	code, body := anon.get("/contribute/leaderboard")
	if code != http.StatusOK || !strings.Contains(body, "Join link required") {
		t.Fatalf("expected join link gate on /contribute/leaderboard: code=%d", code)
	}
	if strings.Contains(body, "public_hero") || strings.Contains(body, "hidden_ninja") {
		t.Fatalf("uninvited leaderboard leaked contributor handles")
	}

	// 2. Invalid slug must 404.
	if code, _ := anon.get("/c/nonexistent-slug/leaderboard"); code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown slug leaderboard, got %d", code)
	}

	// 3. Valid /c/{slug}/leaderboard redirects to /contribute/leaderboard?invite={slug}.
	resp, err := anon.c.Get(e.srv.URL + "/c/" + inv.Slug + "/leaderboard")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || loc != "/contribute/leaderboard?invite="+inv.Slug {
		t.Fatalf("expected redirect to /contribute/leaderboard?invite=%s, got code=%d loc=%q", inv.Slug, resp.StatusCode, loc)
	}

	// 4. Scoped leaderboard shows public_hero, aggregates anonymous count, NEVER leaks hidden_ninja or out-of-scope other_repo_rev.
	code, body = anon.get(loc)
	if code != http.StatusOK {
		t.Fatalf("leaderboard GET failed: code=%d", code)
	}
	if !strings.Contains(body, "@public_hero") || !strings.Contains(body, "First Review") {
		t.Fatalf("expected @public_hero with First Review badge on leaderboard")
	}
	if strings.Contains(body, "hidden_ninja") {
		t.Fatalf("public leaderboard leaked anonymous contributor handle!")
	}
	if strings.Contains(body, "other_repo_rev") {
		t.Fatalf("public leaderboard leaked reviewer from outside invite workspace scope!")
	}
	if !strings.Contains(body, "opted out of public credit") {
		t.Fatalf("expected anonymous summary count on leaderboard")
	}

	// 5. Admin /providers page displays contributor tokens (including real handle + Anonymous badge for admins) and supports revoking.
	cAdmin := e.signIn("admin")
	code, body = cAdmin.get("/providers")
	if code != http.StatusOK {
		t.Fatalf("GET /providers failed: %d", code)
	}
	for _, want := range []string{"@public_hero", "@hidden_ninja", "Anonymous publicly", tokPub.Prefix, "/c/" + inv.Slug + "/leaderboard"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q on admin /providers page", want)
		}
	}
	// 5b. Marking a host reviewer unranked keeps them at the bottom of Standings (with Host pill)
	// and excludes them from Gold/Silver/Bronze podium medals.
	unrankCode, unrankLoc, _ := cAdmin.post(fmt.Sprintf("/providers/reviewers/%d/unrank", tokPub.ID), url.Values{
		"csrf":     {cAdmin.csrf()},
		"unranked": {"1"},
	})
	if unrankCode != http.StatusSeeOther || unrankLoc != "/providers?updated_reviewer=1#reviewers" {
		t.Fatalf("expected 303 redirect after unranking reviewer token, got code=%d loc=%q", unrankCode, unrankLoc)
	}
	code, lbUnranked := anon.get("/contribute/leaderboard?invite=" + inv.Slug)
	if code != http.StatusOK {
		t.Fatalf("leaderboard GET after unrank failed: %d", code)
	}
	if strings.Contains(lbUnranked, "#1 Gold") {
		t.Fatalf("unranked host reviewer should not appear on the podium")
	}
	if !strings.Contains(lbUnranked, "@public_hero") || !strings.Contains(lbUnranked, ">Host<") {
		t.Fatalf("expected unranked host reviewer to remain in Standings with Host label")
	}
	if idx := strings.Index(lbUnranked, "@public_hero"); idx >= 0 {
		end := idx + 300
		if end > len(lbUnranked) {
			end = len(lbUnranked)
		}
		if strings.Contains(lbUnranked[idx:end], "First Review") {
			t.Fatalf("unranked host reviewer row should not receive community badges: %s", lbUnranked[idx:end])
		}
	}
	revCode, revLoc, _ := cAdmin.post(fmt.Sprintf("/providers/reviewers/%d/revoke", tokPub.ID), url.Values{
		"csrf": {cAdmin.csrf()},
	})
	if revCode != http.StatusSeeOther || revLoc != "/providers?revoked_reviewer=1#reviewers" {
		t.Fatalf("expected 303 redirect after revoking reviewer token, got code=%d loc=%q", revCode, revLoc)
	}
	activeAfter, err := e.st.ActiveReviewerTokens(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range activeAfter {
		if at.ID == tokPub.ID {
			t.Fatalf("revoked token %d still appears in ActiveReviewerTokens", tokPub.ID)
		}
	}
}

func TestReviewerMCPCodeInspectionTools(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws, err := e.st.CreateWorkspace("o/r", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	base, head := localSource(t)
	e.ui.UseRepos(filepath.Join(e.dir, "test.db"))
	e.ui.repos.BaseURL = base
	if err := e.ui.repos.Sync(context.Background(), ws.ID, "o/r", "gh-tok", repo.Pulls{}); err != nil {
		t.Fatal(err)
	}

	_, rawA, err := e.st.CreateReviewerAPIToken(admin, "", ws.ID, "alice", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	_, rawB, err := e.st.CreateReviewerAPIToken(admin, "", ws.ID, "bob", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 7, HeadSHA: head, Graph: `{}`,
	}, []string{"ev", "ext1"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	job, err := e.st.OpenReviewJob(store.ReviewJob{
		WorkspaceID: ws.ID, RunID: runID, NodeID: "ext1", NodeName: "External Review",
		ItemKind: "pr", ItemNumber: 7, HeadSHA: head, Title: "Test PR",
		Instruction: "Review", Goal: "Goal", LeaseMinutes: 20, ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unclaimed job must refuse code inspection.
	if isErr, _, _ := mcpToolCall(t, e.srv, rawA, "read_review_file", map[string]any{"job_id": job.ID, "path": "main.go"}); !isErr {
		t.Fatalf("expected unclaimed job to reject read_review_file")
	}

	// Claim job with Alice -> packet advertises code_tools -> Alice can read/search/list at head_sha.
	cErr, cRes, cRaw := mcpToolCall(t, e.srv, rawA, "claim_review_job", map[string]any{})
	if cErr || cRes["claimed"] != true {
		t.Fatalf("claim_review_job failed: err=%v raw=%s", cErr, cRaw)
	}
	if !strings.Contains(fmt.Sprint(cRes["code_tools"]), "read_review_file") {
		t.Fatalf("expected claim packet to advertise code_tools, got %+v", cRes["code_tools"])
	}
	claimID := fmt.Sprint(cRes["claim_id"])

	// Bob (not the claimant) must be refused.
	if isErr, _, _ := mcpToolCall(t, e.srv, rawB, "read_review_file", map[string]any{"job_id": job.ID, "claim_id": claimID, "path": "main.go"}); !isErr {
		t.Fatalf("non-claimant reviewer must not read repo files for another reviewer's job")
	}
	// Wrong claim_id must be refused.
	if isErr, _, _ := mcpToolCall(t, e.srv, rawA, "read_review_file", map[string]any{"job_id": job.ID, "claim_id": "clm_wrong", "path": "main.go"}); !isErr {
		t.Fatalf("mismatched claim_id must be rejected")
	}

	// Alice reads main.go, greps for "package main", and lists files.
	rErr, rRes, rRaw := mcpToolCall(t, e.srv, rawA, "read_review_file", map[string]any{"job_id": job.ID, "claim_id": claimID, "path": "main.go"})
	if rErr || !strings.Contains(fmt.Sprint(rRes["content"]), "1: package main") {
		t.Fatalf("read_review_file failed: err=%v res=%+v raw=%s", rErr, rRes, rRaw)
	}
	sErr, sRes, sRaw := mcpToolCall(t, e.srv, rawA, "search_review_code", map[string]any{"job_id": job.ID, "claim_id": claimID, "pattern": "package main"})
	if sErr || !strings.Contains(fmt.Sprint(sRes["matches"]), "main.go:1:package main") {
		t.Fatalf("search_review_code failed: err=%v res=%+v raw=%s", sErr, sRes, sRaw)
	}
	lErr, lRes, lRaw := mcpToolCall(t, e.srv, rawA, "list_review_files", map[string]any{"job_id": job.ID, "claim_id": claimID})
	if lErr || !strings.Contains(fmt.Sprint(lRes["files"]), "main.go") {
		t.Fatalf("list_review_files failed: err=%v res=%+v raw=%s", lErr, lRes, lRaw)
	}
}

func TestContributeEqualWeightRunModesAndPrompts(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws, err := e.st.CreateWorkspace("o/r", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := e.st.CreateContributeInvite(admin, "LIL Community", []int64{ws.ID})
	if err != nil {
		t.Fatal(err)
	}
	anon := e.browser()
	code, body := anon.get("/contribute?invite=" + inv.Slug)
	if code != http.StatusOK {
		t.Fatalf("GET /contribute?invite=... = %d", code)
	}
	for _, want := range []string{
		`data-open-modal="modal-timer"`,
		`data-open-modal="modal-schedule"`,
		`data-open-modal="modal-manual"`,
		`id="modal-timer"`,
		`id="modal-schedule"`,
		`id="modal-manual"`,
		`autobot-reviewer`,
		`/schedule`,
		`Codex Desktop App`,
		`Copy full prompt`,
		`Read full prompt`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/contribute missing expected element %q", want)
		}
	}
}

func TestReviewerStatusAndLeaderboardAccuracy(t *testing.T) {
	now := time.Date(2026, 12, 11, 17, 15, 0, 0, time.UTC)

	// 1. Cooldown worker (e.g. easyx163 auto-paused at 5% weekly) -> Cooldown, NOT Online.
	cd := formatReviewerStatus(store.APIToken{
		ID: 7, ReviewerDiscord: "easyx163", CreditPublic: true,
		WorkerState: "cooldown", WorkerUpdatedAt: now.Add(-3 * time.Minute),
		LastUsedAt: now.Add(-3 * time.Minute), CooldownUntil: now.Add(24 * time.Hour),
		QuotaShortPct: 100, QuotaWeeklyPct: 5, WorkerNote: "Auto-paused at <=5% quota",
	}, 0, now)
	if cd.State != "Cooldown" || cd.Tone != "warn" || cd.Online {
		t.Fatalf("cooldown status mismatch: %+v", cd)
	}

	// 2. Active low-quota worker (e.g. _glitch14 at 14% weekly, ready) -> Low quota AND Online=true.
	lq := formatReviewerStatus(store.APIToken{
		ID: 15, ReviewerDiscord: "_glitch14", CreditPublic: true,
		WorkerState: "ready", WorkerUpdatedAt: now.Add(-10 * time.Minute),
		LastUsedAt: now.Add(-4 * time.Minute), QuotaShortPct: 86, QuotaWeeklyPct: 14,
	}, 0, now)
	if lq.State != "Low quota" || lq.Tone != "warn" || !lq.Online {
		t.Fatalf("low-quota ready worker must stay Online=true: %+v", lq)
	}

	// 3. Actively polling worker whose LastUsedAt is 13s ago even if WorkerUpdatedAt was yesterday -> Ready & Online=true.
	poll := formatReviewerStatus(store.APIToken{
		ID: 17, ReviewerDiscord: "lightningdiscgolf", CreditPublic: true,
		WorkerState: "ready", WorkerUpdatedAt: now.Add(-25 * time.Hour),
		LastUsedAt: now.Add(-13 * time.Second), QuotaShortPct: 45, QuotaWeeklyPct: 33,
	}, 0, now)
	if poll.State != "Ready" || poll.Tone != "ok" || !poll.Online {
		t.Fatalf("actively polling worker must be Ready & Online=true: %+v", poll)
	}

	// 4. Stale token with zero WorkerUpdatedAt and 4-day-old LastUsedAt (e.g. jon) -> Offline & Online=false.
	stale := formatReviewerStatus(store.APIToken{
		ID: 10, ReviewerDiscord: "jon", CreditPublic: true,
		LastUsedAt: now.Add(-96 * time.Hour), QuotaShortPct: -1, QuotaWeeklyPct: -1,
	}, 0, now)
	if stale.State != "Offline" || stale.Tone != "muted" || stale.Online {
		t.Fatalf("4-day-stale token without worker_status must be Offline & Online=false: %+v", stale)
	}

	// 5. End-to-end check on /providers AND /contribute/leaderboard rendering Cooldown, Low quota, Online, and Idle accurately.
	e := newEnv(t)
	admin := e.user("admin", true)
	ws, err := e.st.CreateWorkspace("o/r", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := e.st.CreateContributeInvite(admin, "LIL", []int64{ws.ID})
	if err != nil {
		t.Fatal(err)
	}
	tokCD, _, _ := e.st.CreateReviewerAPIToken(admin, "", ws.ID, "easyx163", "gemini-4-neon", 30)
	tokLQ, _, _ := e.st.CreateReviewerAPIToken(admin, "", ws.ID, "_glitch14", "gemini-4-neon", 30)
	tokStale, _, _ := e.st.CreateReviewerAPIToken(admin, "", ws.ID, "jon", "gpt-6.2-astra", 30)
	// Seed 1 completed review for each first (before tokCD enters cooldown!) so all 3 appear in Standings too.
	for i, tok := range []*store.APIToken{tokCD, tokLQ, tokStale} {
		runID, _ := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: ws.ID, Kind: "pr", EventNode: "ev", Item: 100 + i, Graph: `{}`}, []string{"ext1"}, admin)
		j, _ := e.st.OpenReviewJob(store.ReviewJob{WorkspaceID: ws.ID, RunID: runID, NodeID: "ext1", ItemKind: "pr", ItemNumber: 100 + i, Title: "PR", Instruction: "I", ExpiresAt: time.Now().Add(time.Hour)})
		cl, cerr := e.st.ClaimReviewJob(ws.ID, j.ID, tok, 20)
		if cerr != nil {
			t.Fatalf("ClaimReviewJob(%s): %v", tok.ReviewerDiscord, cerr)
		}
		_, _ = e.st.SubmitReviewJob(j.ID, cl.ClaimID, tok, "OK", "Report", tok.ReviewerModel)
	}
	p100, p5, p86, p14 := 100, 5, 86, 14
	cdUntil := time.Now().Add(12 * time.Hour)
	_, _ = e.st.UpdateReviewerStatus(tokCD.ID, store.ReviewerStatusUpdate{
		State: "cooldown", ShortPct: &p100, WeeklyPct: &p5,
		CooldownUntil: &cdUntil, Note: "Auto-paused at <=5% quota",
	})
	_, _ = e.st.UpdateReviewerStatus(tokLQ.ID, store.ReviewerStatusUpdate{
		State: "ready", ShortPct: &p86, WeeklyPct: &p14,
	})

	cAdmin := e.signIn("admin")
	code, provHTML := cAdmin.get("/providers")
	if code != http.StatusOK {
		t.Fatalf("GET /providers: %d", code)
	}
	for _, want := range []string{"@easyx163", ">Cooldown<", "@_glitch14", ">Low quota<"} {
		if !strings.Contains(provHTML, want) {
			t.Fatalf("/providers missing %q", want)
		}
	}

	anon := e.browser()
	code, lbHTML := anon.get("/contribute/leaderboard?invite=" + inv.Slug)
	if code != http.StatusOK {
		t.Fatalf("GET /contribute/leaderboard: %d", code)
	}
	for _, want := range []string{"@easyx163", ">Cooldown<", "@_glitch14", ">Low quota<"} {
		if !strings.Contains(lbHTML, want) {
			t.Fatalf("/contribute/leaderboard missing %q", want)
		}
	}
}

func TestContributeLeaderboardJSONAndWorkerStatus(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin", true)
	ws1, err := e.st.CreateWorkspace("org/repo1", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("org/repo2", admin, "bot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := e.st.CreateContributeInvite(admin, "LIL", []int64{ws1.ID})
	if err != nil {
		t.Fatal(err)
	}

	mkReviewer := func(wsID int64, discord string, creditPublic bool) (*store.APIToken, string) {
		req, raw, err := e.st.CreateReviewerRequestWithCredit([]int64{wsID}, discord, "gemini-4-neon", "", creditPublic)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := e.st.ApproveReviewerRequestMulti(req.ID, admin, []int64{wsID}, 30)
		if err != nil {
			t.Fatal(err)
		}
		return tok, raw
	}
	tokTop, rawTop := mkReviewer(ws1.ID, "top_hero", true)
	tokX1, rawX1 := mkReviewer(ws1.ID, "x1", true)
	_, rawOnDeck := mkReviewer(ws1.ID, "rookie", true)
	tokAnon, rawAnon := mkReviewer(ws1.ID, "secret_anon", false)
	tokOther, _ := mkReviewer(ws2.ID, "other_ws_hero", true)

	// Seed 3 reviews for top_hero, 1 for x1, 1 for secret_anon in ws1, and 2 for other_ws_hero in ws2.
	submit := func(wsID int64, tok *store.APIToken, item int) {
		runID, _ := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: wsID, Kind: "pr", EventNode: "ev1", Item: item, Graph: `{}`}, []string{"ev1", "ext1"}, admin)
		j, err := e.st.OpenReviewJob(store.ReviewJob{WorkspaceID: wsID, RunID: runID, NodeID: "ext1", ItemKind: "pr", ItemNumber: item, Title: "PR", Instruction: "I", ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := e.st.ClaimReviewJob(wsID, j.ID, tok, 20)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.SubmitReviewJob(j.ID, cl.ClaimID, tok, "OK", "Report", tok.ReviewerModel); err != nil {
			t.Fatal(err)
		}
	}
	submit(ws1.ID, tokTop, 1)
	submit(ws1.ID, tokTop, 2)
	submit(ws1.ID, tokTop, 3)
	submit(ws1.ID, tokX1, 4)
	submit(ws1.ID, tokAnon, 5)
	submit(ws2.ID, tokOther, 6)
	submit(ws2.ID, tokOther, 7)

	anon := e.browser()

	// 1. Uninvited / unknown slug JSON endpoints must 404 and leak nothing.
	if code, body := anon.get("/contribute/leaderboard.json"); code != http.StatusNotFound || strings.Contains(body, "top_hero") {
		t.Fatalf("expected 404 without invite on /contribute/leaderboard.json, got %d body=%q", code, body)
	}
	if code, body := anon.get("/c/no-such-slug/leaderboard.json"); code != http.StatusNotFound || strings.Contains(body, "top_hero") {
		t.Fatalf("expected 404 on unknown slug leaderboard.json, got %d body=%q", code, body)
	}

	// 2. Scoped /c/{slug}/leaderboard.json?discord=x1 returns clean JSON, exact rank/next_rank, and NEVER leaks anon or other workspace.
	resp, err := anon.c.Get(e.srv.URL + "/c/" + inv.Slug + "/leaderboard.json?discord=@X1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/%s/leaderboard.json: expected 200, got %d", inv.Slug, resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected application/json Content-Type, got %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age=60") {
		t.Fatalf("expected Cache-Control max-age=60, got %q", cc)
	}
	var doc struct {
		Invite       string   `json:"invite"`
		Repositories []string `json:"repositories"`
		Summary      struct {
			TotalReviews       int `json:"total_reviews"`
			AnonymousReviews   int `json:"anonymous_reviews"`
			RankedContributors int `json:"ranked_contributors"`
		} `json:"summary"`
		Entries []leaderboardJSONEntry `json:"entries"`
		OnDeck  []leaderboardJSONEntry `json:"on_deck"`
		Me      *leaderboardMyPosition `json:"me"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode leaderboard.json: %v", err)
	}
	rawCheck, _ := json.Marshal(doc)
	if strings.Contains(string(rawCheck), "secret_anon") || strings.Contains(string(rawCheck), "other_ws_hero") {
		t.Fatalf("leaderboard.json leaked anonymous or out-of-scope handle: %s", rawCheck)
	}
	if doc.Invite != inv.Slug || doc.Summary.TotalReviews != 5 || doc.Summary.AnonymousReviews != 1 || doc.Summary.RankedContributors != 2 {
		t.Fatalf("unexpected leaderboard.json summary: %+v", doc)
	}
	if len(doc.Entries) != 2 || doc.Entries[0].Discord != "top_hero" || doc.Entries[0].Rank != 1 || doc.Entries[1].Discord != "x1" || doc.Entries[1].Rank != 2 {
		t.Fatalf("unexpected leaderboard.json entries: %+v", doc.Entries)
	}
	if doc.Me == nil || doc.Me.Rank != 2 || doc.Me.RankedTotal != 2 || doc.Me.TotalReviews != 1 || doc.Me.NextRank == nil || doc.Me.NextRank.Rank != 1 || doc.Me.NextRank.ReviewsNeeded != 3 {
		t.Fatalf("unexpected leaderboard.json me for x1: %+v", doc.Me)
	}

	// 3. ?discord=secret_anon MUST return me=null (never reveal anonymous handle).
	code, anonBody := anon.get("/contribute/leaderboard.json?invite=" + inv.Slug + "&discord=secret_anon")
	if code != http.StatusOK || strings.Contains(anonBody, "secret_anon") || !strings.Contains(anonBody, `"me":null`) {
		t.Fatalf("expected me:null without leaking secret_anon; code=%d body=%s", code, anonBody)
	}

	// 4. MCP report_worker_status includes caller's leaderboard standing cleanly (ranked, #1, on-deck, and anonymous).
	checkWorkerLB := func(rawTok string) map[string]any {
		isErr, out, raw := mcpToolCall(t, e.srv, rawTok, "report_worker_status", map[string]any{"state": "ready"})
		if isErr {
			t.Fatalf("report_worker_status failed: %s", raw)
		}
		lb, _ := out["leaderboard"].(map[string]any)
		if lb == nil {
			t.Fatalf("report_worker_status missing leaderboard object: %s", raw)
		}
		return lb
	}

	lbX1 := checkWorkerLB(rawX1)
	if lbX1["rank"] != float64(2) || lbX1["ranked_total"] != float64(2) || lbX1["total_reviews"] != float64(1) || lbX1["anonymous"] != false {
		t.Fatalf("unexpected report_worker_status leaderboard for x1: %+v", lbX1)
	}
	nr, _ := lbX1["next_rank"].(map[string]any)
	if nr == nil || nr["rank"] != float64(1) || nr["reviews_needed"] != float64(3) {
		t.Fatalf("unexpected next_rank for x1: %+v", lbX1)
	}

	lbTop := checkWorkerLB(rawTop)
	if lbTop["rank"] != float64(1) || lbTop["next_rank"] != nil {
		t.Fatalf("expected rank=1 and no next_rank for top_hero: %+v", lbTop)
	}

	lbRookie := checkWorkerLB(rawOnDeck)
	if lbRookie["rank"] != float64(0) || lbRookie["tier"] != "On Deck" {
		t.Fatalf("expected rank=0 On Deck for rookie: %+v", lbRookie)
	}
	nrRookie, _ := lbRookie["next_rank"].(map[string]any)
	if nrRookie == nil || nrRookie["rank"] != float64(3) || nrRookie["reviews_needed"] != float64(1) {
		t.Fatalf("unexpected next_rank for rookie: %+v", lbRookie)
	}

	lbAnon := checkWorkerLB(rawAnon)
	if lbAnon["anonymous"] != true || lbAnon["rank"] != float64(0) || lbAnon["discord"] != nil {
		t.Fatalf("expected anonymous summary without handle for secret_anon: %+v", lbAnon)
	}
}
