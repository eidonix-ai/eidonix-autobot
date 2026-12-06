package web

import (
	"bytes"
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

type recordingMergeGH struct {
	fakeGitHub
	mu        sync.Mutex
	calls     []mergeCall
	closed    []int
	closeErr  error
	gates     map[int]*github.PRGate
	listed    []github.Listed
	conflicts []github.OpenPRConflict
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
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	// Configure Discord bot + Action-Only Merge Queue forum so web merge auto-archives the post.
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetDiscordMergeChannel(ws, "f-merge", "ready-to-merge", "", derek); err != nil {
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
	// No test hardware is online in this workspace, so "Send to Testing" MUST NOT appear!
	if strings.Contains(body, "Send to Testing") {
		t.Errorf("GET /merge-ready should hide Send to Testing when no suitable online hardware is present")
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

	// Wait briefly for background removeMergeForumPost goroutine to delete the Discord thread.
	deadline := time.Now().Add(2 * time.Second)
	deleted := false
	for time.Now().Before(deadline) {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodDelete && r.Path == "/channels/th-mr-1" {
				deleted = true
			}
		}
		if deleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !deleted {
		t.Fatalf("web merge did not delete Discord forum thread th-mr-1; reqs=%+v", md.snapshot())
	}
}

func TestMergeReadyDiscordForumComponentsV2AndClicks(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws1, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("o/r2", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}

	pub, priv, _ := ed25519.GenerateKey(nil)
	pubHex := hex.EncodeToString(pub)
	_ = e.st.SetDiscordBot(ws1, "good-token", pubHex, derek)
	_ = e.st.SetDiscordBot(ws2, "good-token", pubHex, derek) // shared Discord app across repos!

	// Configure fake OpenAI provider for Discord Request Re-Work modal drafting.
	var modalLLMSeen string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		modalLLMSeen = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Before merging, please fix the speculation buffer nit in `+"`helios/decode.rs`"+`."}}]}`)
	}))
	t.Cleanup(llmSrv.Close)
	prov, err := e.st.CreateProvider(store.ProviderEdit{Name: "LLM", Kind: store.KindOpenAI, Endpoint: llmSrv.URL + "/v1", Key: "k"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderModels(prov.ID, []string{"deepseek-4.1-flash-1017", "gemini-4-neon"})
	_ = e.st.LendProvider(prov, []int64{ws1.ID, ws2.ID}, derek)

	// Configure Action-Only Merge Queue forum via Settings HTTP route.
	c := e.signIn("derek")
	if code, _, _ := c.post("/w/o/r/settings/discord/merge-channel", url.Values{
		"csrf": {c.csrf()}, "merge_channel": {"f-merge"}, "merge_role": {"not-a-snowflake"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad role snowflake, got %d", code)
	}
	if code, _, _ := c.post("/w/o/r/settings/discord/merge-channel", url.Values{
		"csrf": {c.csrf()}, "merge_channel": {"unknown-chan"}, "merge_role": {"999888"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown channel, got %d", code)
	}
	if code, _, _ := c.post("/w/o/r/settings/discord/merge-channel", url.Values{
		"csrf": {c.csrf()}, "merge_channel": {"f-merge"}, "merge_role": {"999888"},
	}); code != http.StatusSeeOther {
		t.Fatalf("expected 303 saving merge forum, got %d", code)
	}
	if ch, name, role := e.st.DiscordMergeChannel(ws1.ID); ch != "f-merge" || name != "ready-to-merge" || role != "999888" {
		t.Fatalf("unexpected DiscordMergeChannel: %q %q %q", ch, name, role)
	}
	_ = e.st.SetDiscordMergeChannel(ws2, "f-merge", "ready-to-merge", "999888", derek)

	// Seed PR #21 (Ready To Merge, P1, bug, medium_high risk, fast model, touched files) on ws1.
	type prSeed2 = struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}
	c21, runID1, _ := seedPRReview(t, e, ws1, 21, prSeed2{
		title:       "Add speculative decode fast path",
		author:      "alice",
		association: "FIRST_TIME_CONTRIBUTOR",
		headSHA:     "1111222233334444555566667777888899990000",
		reviewedSHA: "1111222233334444555566667777888899990000",
		labels:      []string{"priority:P1", "bug"},
		explore:     "**Author:** alice (2 merged PRs)\n**Motivation:** Cuts decode latency by 14% on Blackwell speculative decoding.\n",
		summary:     "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 | **Should Fix:** 0 | **Nits:** 1\n\nCuts decode latency by 14% with full test coverage.\n",
		risk:        "medium_high",
		riskConf:    "82%",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	_ = e.st.SaveFiles(ws1.ID, 21, []store.ItemFile{
		{Path: "helios/decode.rs", Status: "modified", Additions: 35, Deletions: 5},
		{Path: "tests/test_decode.py", Status: "added", Additions: 7, Deletions: 2},
	})

	// Dry run must NOT post to Discord.
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID1, Kind: workflow.PR, Item: 21, DryRun: true},
	})
	for _, r := range md.snapshot() {
		if r.Method == http.MethodPost && r.Path == "/channels/f-merge/threads" {
			t.Fatalf("dry run must not open a merge-ready forum post")
		}
	}

	// Live run opens one Executive Scorecard Components V2 forum post with matching tags.
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID1, Kind: workflow.PR, Item: 21, DryRun: false},
	})
	var postReq *discordRequest
	for i := range md.snapshot() {
		r := md.snapshot()[i]
		if r.Method == http.MethodPost && r.Path == "/channels/f-merge/threads" {
			postReq = &r
			break
		}
	}
	if postReq == nil {
		t.Fatalf("expected POST /channels/f-merge/threads; reqs=%+v", md.snapshot())
	}
	msgObj, _ := postReq.Body["message"].(map[string]any)
	if flags, _ := msgObj["flags"].(float64); int(flags) != (1 << 15) {
		t.Fatalf("expected Components V2 flag 32768, got %v (body=%s)", msgObj["flags"], postReq.Raw)
	}
	if _, hasContent := msgObj["content"]; hasContent {
		t.Fatalf("Components V2 payload must NOT contain legacy content field: %s", postReq.Raw)
	}
	if !strings.Contains(postReq.Raw, `"type":17`) || !strings.Contains(postReq.Raw, `"accent_color":2278750`) { // 0x22c55e green for Ready to Merge
		t.Errorf("expected green Components V2 Container for Ready to Merge, got: %s", postReq.Raw)
	}
	for _, want := range []string{
		"🟢 [Merge] [r] alice · #21",
		"👤 **alice**",
		"**Ready to Merge**",
		"Merge on GitHub",
		"#partial-pull-merging",
		"✓ CI Done",
		"```ansi\\n",
		`\u001b[1;31mbug\u001b[0m`,
		`\u001b[1;31mpriority:P1\u001b[0m`,
		`\u001b[0;37mhelios\u001b[0m`,
		`\u001b[0;37mtests\u001b[0m`,
		"First-time contributor",
		"Cuts decode latency by 14% on Blackwell speculative decoding.",
		"Reviewed by deepseek-4.1-flash-1017",
		"🔴 **Merge Risk:** `Medium-High`",
		"Request Re-Work",
		"Frontier Review (gemini-4-neon)",
		"Scorecard",
		fmt.Sprintf("rw:%d:21:111122223333", ws1.ID),
		fmt.Sprintf("fr:%d:21:111122223333", ws1.ID),
		"/w/o/r/merge-ready#pr-21",
	} {
		if !strings.Contains(postReq.Raw, want) {
			t.Errorf("forum post payload missing %q:\n%s", want, postReq.Raw)
		}
	}
	// Verify matching forum tags were applied (repo "r", "ready-to-merge", "medium-high", "P1", "bug" — max 5).
	for _, wantTag := range []string{`"tag-r"`, `"tag-ready"`, `"tag-high"`, `"tag-p1"`, `"tag-bug"`} {
		if !strings.Contains(postReq.Raw, wantTag) {
			t.Errorf("expected forum tag %s, got: %s", wantTag, postReq.Raw)
		}
	}

	// Re-running notifyMergeReady with the same (head_sha, final_model, ci_state) must deduplicate.
	beforeCount := len(md.snapshot())
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID1, Kind: workflow.PR, Item: 21, DryRun: false},
	})
	if len(md.snapshot()) != beforeCount {
		t.Fatalf("duplicate notifyMergeReady should be a no-op; delta=%d", len(md.snapshot())-beforeCount)
	}

	// Simulate Frontier Review (gemini-4-neon) completing Ready on PR #21:
	// edits the existing starter message in place, flipping accent to Green 0x22c55e!
	_, runID2, _ := seedPRReview(t, e, ws1, 21, prSeed2{
		title:       "Add speculative decode fast path",
		author:      "alice",
		association: "FIRST_TIME_CONTRIBUTOR",
		headSHA:     "1111222233334444555566667777888899990000",
		reviewedSHA: "1111222233334444555566667777888899990000",
		labels:      []string{"priority:P1", "bug"},
		summary:     "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 | **Should Fix:** 0 | **Nits:** 0\n\nDeep Neon review confirmed safe.\n",
		risk:        "medium_high",
		riskConf:    "82%",
		finalModel:  "gemini-4-neon",
		superModel:  "gemini-4-neon",
	})
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID2, Kind: workflow.PR, Item: 21, DryRun: false},
	})
	editedInPlace := false
	for _, r := range md.snapshot() {
		if r.Method == http.MethodPatch && r.Path == "/channels/th-mr-1/messages/msg-mr-1" {
			if strings.Contains(r.Raw, `"accent_color":2278750`) && // 0x22c55e green
				strings.Contains(r.Raw, "Reviewed by gemini-4-neon") &&
				!strings.Contains(r.Raw, "Frontier Review (gemini-4-neon)") {
				editedInPlace = true
			}
		}
	}
	if !editedInPlace {
		t.Fatalf("Frontier Review did not edit existing forum starter message in place; reqs=%+v", md.snapshot())
	}

	// Pending CI approval PR (#23) posts a YELLOW (0xf59e0b) action card with "Approve CI on GitHub"!
	conflictFalse := false
	cleanTrue := true
	gh.mu.Lock()
	gh.gates = map[int]*github.PRGate{
		23: {Mergeable: &cleanTrue, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1, CIURL: "https://github.com/o/r/actions/runs/9001"},
		24: {Mergeable: &conflictFalse, MergeableState: "dirty", CIState: "awaiting_approval", AwaitingApproval: 1},
		25: {Mergeable: &cleanTrue, MergeableState: "clean", CIState: "pending", PendingRuns: 1},
	}
	gh.mu.Unlock()
	_, runID23, _ := seedPRReview(t, e, ws1, 23, prSeed2{
		title:       "Waiting on CI approval",
		author:      "dave",
		association: "FIRST_TIME_CONTRIBUTOR",
		headSHA:     "2323232323232323232323232323232323232323",
		reviewedSHA: "2323232323232323232323232323232323232323",
		summary:     "### Recommendation: Ready To Merge\n\nLooks clean.\n",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	before23 := len(md.snapshot())
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID23, Kind: workflow.PR, Item: 23, DryRun: false},
	})
	foundYellowCI := false
	for _, r := range md.snapshot()[before23:] {
		if r.Method == http.MethodPost && r.Path == "/channels/f-merge/threads" {
			if strings.Contains(r.Raw, "🟡 [Approve CI] [r] dave · #23") &&
				strings.Contains(r.Raw, `"accent_color":16096779`) && // 0xf59e0b yellow
				strings.Contains(r.Raw, "Approve CI on GitHub") &&
				strings.Contains(r.Raw, "/w/o/r/merge-ready?show=awaiting_ci#pr-23") &&
				strings.Contains(r.Raw, "https://github.com/o/r/pull/23#partial-pull-merging") {
				foundYellowCI = true
			}
		}
	}
	if !foundYellowCI {
		t.Fatalf("Pending CI approval PR #23 did not post yellow card; reqs=%+v", md.snapshot()[before23:])
	}

	// Merge-conflicted PR (#24) posts a RED (0xef4444) action card with "Ask Author to Rebase"!
	c24, runID24, _ := seedPRReview(t, e, ws1, 24, prSeed2{
		title:       "Needs rebase onto main",
		author:      "ray",
		association: "CONTRIBUTOR",
		headSHA:     "2424242424242424242424242424242424242424",
		reviewedSHA: "2424242424242424242424242424242424242424",
		summary:     "### Recommendation: Ready To Merge\n\nClean logic.\n",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	before24 := len(md.snapshot())
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID24, Kind: workflow.PR, Item: 24, DryRun: false},
	})
	foundRedRebase := false
	for _, r := range md.snapshot()[before24:] {
		if r.Method == http.MethodPost && r.Path == "/channels/f-merge/threads" {
			if strings.Contains(r.Raw, "🔴 [Rebase] [r] ray · #24") &&
				strings.Contains(r.Raw, `"accent_color":15680580`) && // 0xef4444 red
				strings.Contains(r.Raw, "Ask Author to Rebase") &&
				strings.Contains(r.Raw, "/w/o/r/merge-ready?show=blocked#pr-24") &&
				strings.Contains(r.Raw, fmt.Sprintf("rb:%d:24:242424242424", ws1.ID)) {
				foundRedRebase = true
			}
		}
	}
	if !foundRedRebase {
		t.Fatalf("Merge-conflicted PR #24 did not post red Needs Rebase card; reqs=%+v", md.snapshot()[before24:])
	}

	// PR with CI currently running (#25 pending) must NOT post to Discord yet!
	_, runID25, _ := seedPRReview(t, e, ws1, 25, prSeed2{
		title:       "CI currently running",
		author:      "frank",
		association: "MEMBER",
		headSHA:     "2525252525252525252525252525252525252525",
		reviewedSHA: "2525252525252525252525252525252525252525",
		summary:     "### Recommendation: Ready To Merge\n\nRunning CI.\n",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	before25 := len(md.snapshot())
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID25, Kind: workflow.PR, Item: 25, DryRun: false},
	})
	if len(md.snapshot()) != before25 {
		t.Fatalf("PR #25 with CI currently running should not post to Discord")
	}

	// Non-ready PR (#22 Changes Requested) must never open a forum post.
	_, runID22, _ := seedPRReview(t, e, ws1, 22, prSeed2{
		title:       "Broken change",
		author:      "eve",
		association: "NONE",
		headSHA:     "22223333",
		reviewedSHA: "22223333",
		summary:     "### Recommendation: Changes Requested\n\nNeeds work.\n",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	before22 := len(md.snapshot())
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID22, Kind: workflow.PR, Item: 22, DryRun: false},
	})
	if len(md.snapshot()) != before22 {
		t.Fatalf("Changes Requested PR #22 should not call Discord")
	}

	// Helpers for signed Discord interactions (type 3 button click & type 5 modal submit).
	sendInteraction := func(payloadMap map[string]any) (int, string) {
		payload, _ := json.Marshal(payloadMap)
		ts := "1700000000"
		sig := hex.EncodeToString(ed25519.Sign(priv, append([]byte(ts), payload...)))
		req, _ := http.NewRequest("POST", e.srv.URL+"/discord/interactions/o/r", bytes.NewReader(payload))
		req.Header.Set("X-Signature-Ed25519", sig)
		req.Header.Set("X-Signature-Timestamp", ts)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	click := func(customID, channelID, perms string, roles []string) (int, string) {
		return sendInteraction(map[string]any{
			"type":       3,
			"channel_id": channelID,
			"data":       map[string]any{"custom_id": customID},
			"member": map[string]any{
				"permissions": perms,
				"roles":       roles,
				"user":        map[string]any{"id": "u42", "username": "luke", "global_name": "Luke"},
			},
		})
	}
	submitModal := func(customID, channelID, inputID, val, perms string, roles []string) (int, string) {
		return sendInteraction(map[string]any{
			"type":       5,
			"channel_id": channelID,
			"data": map[string]any{
				"custom_id": customID,
				"components": []map[string]any{
					{"type": 1, "components": []map[string]any{
						{"type": 4, "custom_id": inputID, "value": val},
					}},
				},
			},
			"member": map[string]any{
				"permissions": perms,
				"roles":       roles,
				"user":        map[string]any{"id": "u42", "username": "luke", "global_name": "Luke"},
			},
		})
	}

	// 1. Non-admin / non-maintainer role is refused ephemerally.
	code, resp := click(fmt.Sprintf("rw:%d:21:111122223333", ws1.ID), "th-mr-1", "0", []string{"111"})
	if code != http.StatusOK || !strings.Contains(resp, "Only Discord server admins or the configured maintainer role") {
		t.Fatalf("non-maintainer click should be rejected: %d %s", code, resp)
	}

	// 2. Clicking "Frontier Review" ("fr:...") opens a native Discord Modal (type 9) with optional steering!
	code, resp = click(fmt.Sprintf("fr:%d:21:111122223333", ws1.ID), "th-mr-1", "0", []string{"999888"})
	if code != http.StatusOK || !strings.Contains(resp, `"type":9`) || !strings.Contains(resp, fmt.Sprintf("frm:%d:21:111122223333", ws1.ID)) || !strings.Contains(resp, `"required":false`) {
		t.Fatalf("fr click should return type 9 modal: %d %s", code, resp)
	}

	// 3. Submitting Frontier Review modal ("frm:...") launches steered Super Review and removes the Discord thread!
	code, resp = submitModal(fmt.Sprintf("frm:%d:21:111122223333", ws1.ID), "th-mr-1", "steering", "Verify FP8 bounds check", "0", []string{"999888"})
	if code != http.StatusOK || !strings.Contains(resp, "Started Frontier Review for PR #21") || !strings.Contains(resp, "/w/o/r/workflow-runs/") {
		t.Fatalf("frm modal submit failed: %d %s", code, resp)
	}
	// Verify thread th-mr-1 was deleted and dismissed_sha was marked "super:..."
	deadline := time.Now().Add(2 * time.Second)
	th1Deleted := false
	for time.Now().Before(deadline) {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodDelete && r.Path == "/channels/th-mr-1" {
				th1Deleted = true
			}
		}
		if th1Deleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !th1Deleted {
		t.Fatalf("frm modal submit did not delete thread th-mr-1; reqs=%+v", md.snapshot())
	}
	vals21, _ := e.st.CaseValues(c21.UUID)
	if vals21["merge_ready:dismissed_sha"] != "super:1111222233334444555566667777888899990000" {
		t.Fatalf("expected super dismissed_sha, got %q", vals21["merge_ready:dismissed_sha"])
	}

	// 4. When Frontier Review finishes Ready (notifyMergeReady), it clears "super:..." and opens a fresh post (th-mr-4)!
	e.ui.notifyMergeReady(t.Context(), &runState{
		ws:  ws1,
		run: &store.WorkflowRun{ID: runID2, Kind: workflow.PR, Item: 21, DryRun: false},
	})
	vals21, _ = e.st.CaseValues(c21.UUID)
	if vals21["merge_ready:forum_post"] != "th-mr-4:msg-mr-4" {
		t.Fatalf("expected fresh post th-mr-4 after Frontier Review completed, got %q", vals21["merge_ready:forum_post"])
	}

	// 5. Clicking "Request Re-Work" ("rw:...") opens a native Discord Modal (type 9, required: true)!
	code, resp = click(fmt.Sprintf("rw:%d:21:111122223333", ws1.ID), "th-mr-4", "8", nil)
	if code != http.StatusOK || !strings.Contains(resp, `"type":9`) || !strings.Contains(resp, fmt.Sprintf("rwm:%d:21:111122223333", ws1.ID)) || !strings.Contains(resp, `"required":true`) {
		t.Fatalf("rw click should return type 9 modal: %d %s", code, resp)
	}

	// 6. Submitting Request Re-Work modal ("rwm:...") replies immediately, drafts via LLM, comments on GitHub, and deletes th-mr-4!
	fakeComments = nil
	code, resp = submitModal(fmt.Sprintf("rwm:%d:21:111122223333", ws1.ID), "th-mr-4", "note", "Fix the nit", "8", nil)
	if code != http.StatusOK || !strings.Contains(resp, "Autobot is drafting and posting the re-work comment on PR #21") {
		t.Fatalf("rwm modal submit failed: %d %s", code, resp)
	}
	deadline = time.Now().Add(2 * time.Second)
	th4Deleted := false
	for time.Now().Before(deadline) {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodDelete && r.Path == "/channels/th-mr-4" {
				th4Deleted = true
			}
		}
		if th4Deleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !th4Deleted {
		t.Fatalf("rwm modal submit did not delete thread th-mr-4; reqs=%+v", md.snapshot())
	}
	if !strings.Contains(modalLLMSeen, "Fix the nit") {
		t.Fatalf("rwm did not pass maintainer directive to LLM: %s", modalLLMSeen)
	}
	if len(fakeComments) != 1 || !strings.Contains(fakeComments[0], "helios/decode.rs") {
		t.Fatalf("expected Autobot re-work comment on GitHub, got %+v", fakeComments)
	}
	vals21, _ = e.st.CaseValues(c21.UUID)
	if vals21["merge_ready:dismissed_sha"] != "1111222233334444555566667777888899990000" {
		t.Fatalf("expected dismissed_sha after rework modal, got %q", vals21["merge_ready:dismissed_sha"])
	}

	// 6b. Clicking "Ask Author to Rebase" ("rb:...") on PR #24 posts rebase comment as Autobot and deletes th-mr-3!
	fakeComments = nil
	code, resp = click(fmt.Sprintf("rb:%d:24:242424242424", ws1.ID), "th-mr-3", "8", nil)
	if code != http.StatusOK || !strings.Contains(resp, "Asking @ray to rebase PR #24") {
		t.Fatalf("rb click failed: %d %s", code, resp)
	}
	deadline = time.Now().Add(2 * time.Second)
	th3Deleted := false
	for time.Now().Before(deadline) {
		for _, r := range md.snapshot() {
			if r.Method == http.MethodDelete && r.Path == "/channels/th-mr-3" {
				th3Deleted = true
			}
		}
		if th3Deleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !th3Deleted {
		t.Fatalf("rb click did not delete thread th-mr-3; reqs=%+v", md.snapshot())
	}
	if len(fakeComments) != 1 || !strings.Contains(fakeComments[0], "@ray") || !strings.Contains(fakeComments[0], "rebase onto `main`") {
		t.Fatalf("expected rebase comment from Discord click, got %+v", fakeComments)
	}
	vals24, _ := e.st.CaseValues(c24.UUID)
	if vals24["rebase_requested_sha"] != "2424242424242424242424242424242424242424" {
		t.Fatalf("expected rebase_requested_sha on PR #24, got %q", vals24["rebase_requested_sha"])
	}

	// 7. Cross-repo click MUST be rejected if target workspace uses a DIFFERENT Discord public key!
	pubOther, _, _ := ed25519.GenerateKey(nil)
	ws3, _ := e.st.CreateWorkspace("o/secret", derek, "", "")
	_ = e.st.SetDiscordBot(ws3, "good-token", hex.EncodeToString(pubOther), derek)
	code, resp = click(fmt.Sprintf("rw:%d:30:303030303030", ws3.ID), "th-ws3", "8", nil)
	if code != http.StatusOK || !strings.Contains(resp, "does not belong to this Discord application") {
		t.Fatalf("cross-app click should be rejected: %d %s", code, resp)
	}

	// 8. When DELETE returns 403 Missing Permissions, removal falls back cleanly to ArchiveThread (PATCH archived=true, locked=true)!
	c30, _, _ := seedPRReview(t, e, ws2, 30, prSeed2{
		title:       "Cross-repo fallback archive PR",
		author:      "carol",
		association: "CONTRIBUTOR",
		headSHA:     "3030303030303030303030303030303030303030",
		reviewedSHA: "3030303030303030303030303030303030303030",
		summary:     "### Recommendation: Ready To Merge\n\nClean cross-repo PR.\n",
		risk:        "low",
		finalModel:  "deepseek-4.1-flash-1017",
		superModel:  "gemini-4-neon",
	})
	_ = e.st.SetCaseValue(c30.UUID, "merge_ready:forum_post", "th-ws2-30:msg-ws2-30", "merge_ready")
	md.mu.Lock()
	md.forbidDelete = true
	md.mu.Unlock()
	e.ui.archiveMergeForumPostWithNote(t.Context(), ws2, 30, "Merged on GitHub")
	fallbackArchived := false
	for _, r := range md.snapshot() {
		if r.Method == http.MethodPatch && r.Path == "/channels/th-ws2-30" {
			if a, _ := r.Body["archived"].(bool); a {
				if l, _ := r.Body["locked"].(bool); l && strings.Contains(r.Raw, `"tag-merged"`) {
					fallbackArchived = true
				}
			}
		}
	}
	if !fallbackArchived {
		t.Fatalf("expected ArchiveThread fallback on 403 DELETE; reqs=%+v", md.snapshot())
	}

	// 9. POST /w/o/r2/settings/discord/merge-sync?empty=1 empties old threads and posts Ready PR #30!
	md.mu.Lock()
	md.forbidDelete = false
	md.activeThreads = []map[string]any{
		{"id": "old-active-1", "parent_id": "f-merge"},
		{"id": "other-forum-thread", "parent_id": "f-other"},
	}
	md.archThreads = []map[string]any{
		{"id": "old-arch-1", "thread_metadata": map[string]any{"archive_timestamp": "2026-01-01T00:00:00Z"}},
	}
	md.mu.Unlock()
	syncCode, syncLoc, _ := c.post("/w/o/r2/settings/discord/merge-sync", url.Values{
		"csrf":  {c.csrf()},
		"empty": {"1"},
	})
	if syncCode != http.StatusSeeOther || !strings.Contains(syncLoc, "cleared+2+old+posts") || !strings.Contains(syncLoc, "posted+1+actionable+PRs") {
		t.Fatalf("POST merge-sync empty=1: status=%d loc=%q", syncCode, syncLoc)
	}
	var deletedOldActive, deletedOldArch, touchedOther bool
	for _, r := range md.snapshot() {
		if r.Method == http.MethodDelete {
			switch r.Path {
			case "/channels/old-active-1":
				deletedOldActive = true
			case "/channels/old-arch-1":
				deletedOldArch = true
			case "/channels/other-forum-thread":
				touchedOther = true
			}
		}
	}
	if !deletedOldActive || !deletedOldArch || touchedOther {
		t.Fatalf("EmptyForum mismatch: oldActive=%v oldArch=%v touchedOther=%v", deletedOldActive, deletedOldArch, touchedOther)
	}

	// 10. EmptyForum fails fast with a clear Manage Threads error when Discord returns 403!
	md.mu.Lock()
	md.forbidDelete = true
	md.mu.Unlock()
	errCode, errLoc, _ := c.post("/w/o/r2/settings/discord/merge-sync", url.Values{
		"csrf":  {c.csrf()},
		"empty": {"1"},
	})
	if errCode != http.StatusSeeOther || !strings.Contains(errLoc, "discord_error=") || !strings.Contains(errLoc, "Manage+Threads") {
		t.Fatalf("expected 403 EmptyForum fail-fast error redirect, got status=%d loc=%q", errCode, errLoc)
	}

	// 11. POST /merge-ready/refresh detects externally merged PR #30 in ~1 ListPulls call,
	// marks it closed in SQLite, removes its Discord post, and hides it from /merge-ready immediately!
	md.mu.Lock()
	md.forbidDelete = false
	md.mu.Unlock()
	gh.mu.Lock()
	gh.listed = []github.Listed{
		{Number: 30, Kind: workflow.PR, Open: false, Merged: true, HeadSHA: "3030303030303030303030303030303030303030"},
	}
	gh.mu.Unlock()
	refCode, refLoc, _ := c.post("/merge-ready/refresh", url.Values{
		"csrf": {c.csrf()},
		"from": {"/merge-ready"},
	})
	if refCode != http.StatusSeeOther || !strings.Contains(refLoc, "1+merged") {
		t.Fatalf("POST /merge-ready/refresh: status=%d loc=%q", refCode, refLoc)
	}
	_, afterRefresh := c.get("/merge-ready")
	if strings.Contains(afterRefresh, "Cross-repo fallback archive PR") {
		t.Fatalf("merged PR #30 still appeared on /merge-ready after Sync from GitHub")
	}
}

func TestMergeReadyDiscordTextChannelFlow(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	_ = e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek)

	// Select regular #text channel ("t1", type 0) in Settings -> Discord.
	c := e.signIn("derek")
	if code, _, _ := c.post("/w/o/r/settings/discord/merge-channel", url.Values{
		"csrf": {c.csrf()}, "merge_channel": {"t1"}, "merge_role": {""},
	}); code != http.StatusSeeOther {
		t.Fatalf("expected 303 saving text merge channel, got %d", code)
	}

	type prSeed = struct {
		title, author, association, headSHA, reviewedSHA string
		draft                                            bool
		labels                                           []string
		explore, summary, risk, riskConf, valueProp      string
		finalModel, lensModel, superModel                string
	}
	c41, _, _ := seedPRReview(t, e, ws, 41, prSeed{
		title:       "Fix rename fallback on mergerfs",
		author:      "jcartu",
		association: "CONTRIBUTOR",
		headSHA:     "4141414141414141414141414141414141414141",
		reviewedSHA: "4141414141414141414141414141414141414141",
		labels:      []string{"priority:P2", "bug"},
		explore:     "**Author:** jcartu (CONTRIBUTOR · 15 merged / 4 closed / 6 open PRs in 180 days, mostly helios and docs · commit authored as foo)\n**Motivation:** Falls back to hard link when RENAME_NOREPLACE fails.\n",
		summary:     "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 | **Should Fix:** 0 | **Simplify:** 2 | **Nits:** 2\n\nClean fallback.\n",
		risk:        "low",
		finalModel:  "gemini-4-neon",
		superModel:  "gemini-4-neon",
	})

	// Empty text channel & sync: deletes old messages in t1 and posts card directly to /channels/t1/messages!
	md.mu.Lock()
	md.textMessages = []map[string]any{{"id": "old-msg-1"}, {"id": "old-msg-2"}}
	md.mu.Unlock()
	code, loc, _ := c.post("/w/o/r/settings/discord/merge-sync", url.Values{
		"csrf":  {c.csrf()},
		"empty": {"1"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "cleared+2+old+posts") || !strings.Contains(loc, "posted+1+actionable+PRs") {
		t.Fatalf("text channel empty & sync: status=%d loc=%q", code, loc)
	}
	var deletedOld1, deletedOld2, postedTextCard bool
	for _, r := range md.snapshot() {
		if r.Method == http.MethodDelete && r.Path == "/channels/t1/messages/old-msg-1" {
			deletedOld1 = true
		}
		if r.Method == http.MethodDelete && r.Path == "/channels/t1/messages/old-msg-2" {
			deletedOld2 = true
		}
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages" {
			if strings.Contains(r.Raw, `"flags":32768`) &&
				strings.Contains(r.Raw, "👤 **jcartu** · Contributor · 15 merged / 4 closed / 6 open PRs in 180 days") &&
				!strings.Contains(r.Raw, "CONTRIBUTOR ·") &&
				!strings.Contains(r.Raw, "mostly helios") &&
				strings.Contains(r.Raw, "Merge on GitHub") {
				postedTextCard = true
			}
		}
		if r.Method == http.MethodPost && strings.Contains(r.Path, "/threads") {
			t.Fatalf("text channel must NOT create forum threads: %+v", r)
		}
	}
	if !deletedOld1 || !deletedOld2 || !postedTextCard {
		t.Fatalf("text channel sync mismatch: del1=%v del2=%v posted=%v reqs=%+v", deletedOld1, deletedOld2, postedTextCard, md.snapshot())
	}

	// Removing the PR card deletes ONLY /channels/t1/messages/msg-txt-1 — NEVER DELETE /channels/t1!
	vals, _ := e.st.CaseValues(c41.UUID)
	if vals["merge_ready:forum_post"] != "t1:msg-txt-1" {
		t.Fatalf("unexpected saved post pointer: %q", vals["merge_ready:forum_post"])
	}
	e.ui.removeMergeForumPost(t.Context(), ws, 41, "t1", "Merged on GitHub")
	deletedCard := false
	for _, r := range md.snapshot() {
		if r.Method == http.MethodDelete && r.Path == "/channels/t1" {
			t.Fatalf("BUG: removeMergeForumPost must NEVER delete the text channel itself!")
		}
		if r.Method == http.MethodDelete && r.Path == "/channels/t1/messages/msg-txt-1" {
			deletedCard = true
		}
	}
	if !deletedCard {
		t.Fatalf("expected DELETE /channels/t1/messages/msg-txt-1; reqs=%+v", md.snapshot())
	}

	// Verify ParseDiscordHandle extracts real handles and ignores placeholders/URLs.
	cases := []struct{ body, want string }{
		{"Fixes bug\nDiscord: jcartu\n", "jcartu"},
		{"- **Discord:** `@Brandonmusic`", "Brandonmusic"},
		{"Discord handle: Repne Scasb", "Repne Scasb"},
		{"Discord: N/A", ""},
		{"Discord: <your handle>", ""},
		{"Join our Discord: https://discord.gg/abc", ""},
	}
	for _, tc := range cases {
		if got := store.ParseDiscordHandle(tc.body); got != tc.want {
			t.Errorf("ParseDiscordHandle(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
	// Save a PR body with "Discord: jcartu_dc" and confirm it renders on the Web Scorecard & Discord card!
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 41, Kind: "pr", Title: "Fix rename fallback on mergerfs", State: "open",
		Author: "jcartu", Association: "CONTRIBUTOR", Body: "Fixes mergerfs.\n\nDiscord: jcartu_dc\n",
		Labels: []string{"priority:P2", "bug"}, Created: time.Now(), Updated: time.Now(),
	}, nil)
	_, webHTML := c.get("/merge-ready")
	if !strings.Contains(webHTML, "Discord: jcartu_dc") {
		t.Errorf("GET /merge-ready missing parsed Discord handle badge")
	}
	it41, err := e.st.MergeReadyPR(ws.ID, 41)
	if err != nil || it41.AuthorDiscord != "jcartu_dc" {
		t.Fatalf("expected AuthorDiscord=jcartu_dc, got %q (err=%v)", it41.AuthorDiscord, err)
	}
	msg41 := e.ui.mergeReadyDiscordMessage(ws, e.ui.buildMergeCard(ws, *it41, workflow.ModelRef{}, wsTestInfo{}), "")
	rawMsg41, _ := json.Marshal(msg41)
	for _, want := range []string{
		"### [r #41: Fix rename fallback on mergerfs](https://github.com/o/r/pull/41)",
		"👤 **jcartu** · @jcartu_dc · Contributor",
	} {
		if !strings.Contains(string(rawMsg41), want) {
			t.Fatalf("Discord card missing %q: %s", want, rawMsg41)
		}
	}
	// Verify the ANSI tag row sits right below the top title link (before Ready to Merge).
	rawStr41 := string(rawMsg41)
	if !(strings.Index(rawStr41, "### [r #41:") < strings.Index(rawStr41, "```ansi") && strings.Index(rawStr41, "```ansi") < strings.Index(rawStr41, "**Ready to Merge**")) {
		t.Fatalf("expected ```ansi tag row immediately below top title link: %s", rawStr41)
	}
	// When guild member search resolves jcartu_dc -> u-jcartu-99, upsert renders clickable <@u-jcartu-99> pill right after GitHub username!
	beforeResolve := len(md.snapshot())
	okBool := true
	if status, uerr := e.ui.upsertMergeForumPost(t.Context(), ws, *it41, &github.PRGate{Mergeable: &okBool, MergeableState: "clean", CIState: "passed"}, false); uerr != nil || status != "created" {
		t.Fatalf("upsertMergeForumPost with resolved member: status=%q err=%v", status, uerr)
	}
	foundClickableMention := false
	for _, r := range md.snapshot()[beforeResolve:] {
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages" && strings.Contains(r.Raw, `👤 **jcartu** · \u003c@u-jcartu-99\u003e · Contributor`) {
			foundClickableMention = true
		}
	}
	if !foundClickableMention {
		t.Fatalf("expected clickable <@u-jcartu-99> mention pill right after GitHub handle in Discord payload; reqs=%+v", md.snapshot()[beforeResolve:])
	}

	// Verify #text channel strict top-to-bottom sorting: Green (Ready to Merge) -> Yellow (Needs CI) -> Red (Needs Rebase),
	// AND in-place slot reordering when statuses change (0 deletes, 0 new messages).
	e.ui.removeMergeForumPost(t.Context(), ws, 41, "t1", "reset")
	c50, _, _ := seedPRReview(t, e, ws, 50, prSeed{
		title:       "Conflicted PR should sit at bottom",
		author:      "red_dev",
		association: "CONTRIBUTOR",
		headSHA:     "5050505050505050505050505050505050505050",
		reviewedSHA: "5050505050505050505050505050505050505050",
		labels:      []string{"performance", "documentation", "enhancement"},
		summary:     "### Recommendation: Ready To Merge\n\nNeeds rebase.\n",
		risk:        "low",
		finalModel:  "deepseek-4.1-flash-1017",
	})
	c51, _, _ := seedPRReview(t, e, ws, 51, prSeed{
		title:       "Awaiting CI PR should sit in middle",
		author:      "yellow_dev",
		association: "CONTRIBUTOR",
		headSHA:     "5151515151515151515151515151515151515151",
		reviewedSHA: "5151515151515151515151515151515151515151",
		labels:      []string{"area:api", "model:deepseek-v4"},
		summary:     "### Recommendation: Ready To Merge\n\nAwaiting CI.\n",
		risk:        "medium",
		finalModel:  "deepseek-4.1-flash-1017",
	})
	// Mark PR #41 dismissed so only #50 (Red), #51 (Yellow), #52 (Green) are active.
	_ = e.st.SetCaseValue(c41.UUID, "merge_ready:dismissed_sha", "4141414141414141414141414141414141414141", "merge_ready")
	c52, _, _ := seedPRReview(t, e, ws, 52, prSeed{
		title:       "Ready PR should sit at very top",
		author:      "green_dev",
		association: "MEMBER",
		headSHA:     "5252525252525252525252525252525252525252",
		reviewedSHA: "5252525252525252525252525252525252525252",
		labels:      []string{"bug", "priority:P1"},
		summary:     "### Recommendation: Ready To Merge\n\nReady now.\n",
		risk:        "low",
		finalModel:  "deepseek-4.1-flash-1017",
	})
	conflictBool := false
	cleanBool := true
	rawAll, _ := e.st.MergeReadyPRs([]int64{ws.ID})
	gatesMap := map[string]*github.PRGate{
		fmt.Sprintf("%d:50:5050505050505050505050505050505050505050", ws.ID): {Mergeable: &conflictBool, MergeableState: "dirty", CIState: "awaiting_approval"},
		fmt.Sprintf("%d:51:5151515151515151515151515151515151515151", ws.ID): {Mergeable: &cleanBool, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1},
		fmt.Sprintf("%d:52:5252525252525252525252525252525252525252", ws.ID): {Mergeable: &cleanBool, MergeableState: "clean", CIState: "passed"},
	}
	beforeSort := len(md.snapshot())
	e.ui.reconcileMergeQueueDiscord(t.Context(), map[int64]*store.Workspace{ws.ID: ws}, rawAll, gatesMap)
	var postedOrder []string
	for _, r := range md.snapshot()[beforeSort:] {
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages" {
			switch {
			case strings.Contains(r.Raw, "#52:"):
				postedOrder = append(postedOrder, "green-52")
			case strings.Contains(r.Raw, "#51:"):
				postedOrder = append(postedOrder, "yellow-51")
			case strings.Contains(r.Raw, "#50:"):
				postedOrder = append(postedOrder, "red-50")
				// Also verify GitHub-matching ANSI colors for performance (green), documentation (blue), enhancement (cyan).
				for _, wantANSI := range []string{`\u001b[1;32mperformance\u001b[0m`, `\u001b[1;34mdocumentation\u001b[0m`, `\u001b[1;36menhancement\u001b[0m`} {
					if !strings.Contains(r.Raw, wantANSI) {
						t.Errorf("PR #50 missing ANSI color %s: %s", wantANSI, r.Raw)
					}
				}
			}
		}
	}
	if strings.Join(postedOrder, ",") != "green-52,yellow-51,red-50" {
		t.Fatalf("expected top-to-bottom Green -> Yellow -> Red order, got %v", postedOrder)
	}
	// Now flip #50 to Green and #52 to Red: existing message slots must be PATCHed in place so #50 takes top slot and #52 takes bottom slot!
	v50Before, _ := e.st.CaseValues(c50.UUID)
	v51Before, _ := e.st.CaseValues(c51.UUID)
	v52Before, _ := e.st.CaseValues(c52.UUID)
	topSlot := v52Before["merge_ready:forum_post"]
	midSlot := v51Before["merge_ready:forum_post"]
	botSlot := v50Before["merge_ready:forum_post"]
	gatesFlipped := map[string]*github.PRGate{
		fmt.Sprintf("%d:50:5050505050505050505050505050505050505050", ws.ID): {Mergeable: &cleanBool, MergeableState: "clean", CIState: "passed"},
		fmt.Sprintf("%d:51:5151515151515151515151515151515151515151", ws.ID): {Mergeable: &cleanBool, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1},
		fmt.Sprintf("%d:52:5252525252525252525252525252525252525252", ws.ID): {Mergeable: &conflictBool, MergeableState: "dirty", CIState: "passed"},
	}
	beforeFlip := len(md.snapshot())
	e.ui.reconcileMergeQueueDiscord(t.Context(), map[int64]*store.Workspace{ws.ID: ws}, rawAll, gatesFlipped)
	var flipPosts, flipDeletes, flipPatches int
	for _, r := range md.snapshot()[beforeFlip:] {
		switch r.Method {
		case http.MethodPost:
			if r.Path == "/channels/t1/messages" {
				flipPosts++
			}
		case http.MethodDelete:
			flipDeletes++
		case http.MethodPatch:
			if strings.HasPrefix(r.Path, "/channels/t1/messages/") {
				flipPatches++
			}
		}
	}
	if flipPosts != 0 || flipDeletes != 0 || flipPatches != 2 {
		t.Fatalf("expected 2 in-place PATCHes (0 POST, 0 DELETE) when swapping top & bottom cards, got posts=%d deletes=%d patches=%d", flipPosts, flipDeletes, flipPatches)
	}
	v50After, _ := e.st.CaseValues(c50.UUID)
	v51After, _ := e.st.CaseValues(c51.UUID)
	v52After, _ := e.st.CaseValues(c52.UUID)
	if v50After["merge_ready:forum_post"] != topSlot || v51After["merge_ready:forum_post"] != midSlot || v52After["merge_ready:forum_post"] != botSlot {
		t.Fatalf("expected #50->%s, #51->%s, #52->%s; got #50=%s, #51=%s, #52=%s",
			topSlot, midSlot, botSlot, v50After["merge_ready:forum_post"], v51After["merge_ready:forum_post"], v52After["merge_ready:forum_post"])
	}

	// Simulate 5 live bot messages in #t1 (3 real + 2 orphan duplicates out of order) plus 1 pinned bot note:
	// reconcileMergeQueueDiscord must map slots 0..2 strictly Green -> Yellow -> Red and bulk-delete the 2 orphans!
	recentTS := time.Now().Add(-10 * time.Minute).Format(time.RFC3339)
	md.mu.Lock()
	md.textMessages = []map[string]any{
		{"id": "9005", "timestamp": recentTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "9004", "timestamp": recentTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "9003", "timestamp": recentTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "9002", "timestamp": recentTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "9001", "timestamp": recentTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "9000", "timestamp": recentTS, "pinned": true, "author": map[string]any{"id": "1", "bot": true}}, // pinned: must NEVER be overwritten or deleted
	}
	md.mu.Unlock()
	beforeOrphan := len(md.snapshot())
	e.ui.reconcileMergeQueueDiscord(t.Context(), map[int64]*store.Workspace{ws.ID: ws}, rawAll, gatesFlipped)
	v50Orph, _ := e.st.CaseValues(c50.UUID)
	v51Orph, _ := e.st.CaseValues(c51.UUID)
	v52Orph, _ := e.st.CaseValues(c52.UUID)
	if v50Orph["merge_ready:forum_post"] != "t1:9001" || v51Orph["merge_ready:forum_post"] != "t1:9002" || v52Orph["merge_ready:forum_post"] != "t1:9003" {
		t.Fatalf("expected live slots 9001 (Green #50), 9002 (Yellow #51), 9003 (Red #52); got #50=%s #51=%s #52=%s",
			v50Orph["merge_ready:forum_post"], v51Orph["merge_ready:forum_post"], v52Orph["merge_ready:forum_post"])
	}
	deletedOrphans := false
	for _, r := range md.snapshot()[beforeOrphan:] {
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages/bulk-delete" &&
			strings.Contains(r.Raw, `"9004"`) && strings.Contains(r.Raw, `"9005"`) && !strings.Contains(r.Raw, `"9000"`) {
			deletedOrphans = true
		}
	}
	if !deletedOrphans {
		t.Fatalf("expected bulk-delete of orphan bot messages [9004,9005] (preserving pinned 9000); reqs=%+v", md.snapshot()[beforeOrphan:])
	}
}

func TestConflictHerderNudgeAndAutoCloseAndChatPurge(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{}
	e.ui.gh = gh

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	_ = e.st.SetDiscordBot(ws, "good-token", hex.EncodeToString(pub), derek)

	// Wire canvas-first PR Conflict (48h nudge -> Post + DiscordDM, 7d after nudge -> ClosePR + DiscordDM)
	// and canvas-first Merge Queue (channel "t1", 24h chat purge) onto the live PR canvas.
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	conflictGraph := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "prconfnudge1", Type: workflow.PRConflict, Name: "Rebase Nudge", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 48, ConflictMaxPerSweep: 5,
			})},
			{ID: "postnudge1", Type: workflow.Post, Name: "Post Rebase Nudge", Settings: raw(workflow.PostSettings{
				GitHub: true, Trial: false,
				Message: "Hi @{pr:author} — this PR has merge conflicts. If not rebased within 7 days, Autobot will automatically close it.",
			})},
			{ID: "dmnudge1", Type: workflow.DiscordDM, Name: "DM Rebase Nudge", Settings: raw(workflow.DiscordDMSettings{
				Trial:   false,
				Message: "Hi! Your PR {repo} #{pr:number} has merge conflicts and will be closed in 7 days unless rebased.",
			})},
			{ID: "prconfclose1", Type: workflow.PRConflict, Name: "Auto-Close Stale Conflict", Settings: raw(workflow.EventSettings{
				ConflictAfterHours: 168, ConflictAfterTag: "prconfnudge1", ConflictMaxPerSweep: 5,
			})},
			{ID: "closepr1", Type: workflow.ClosePR, Name: "Close Conflicted PR", Settings: raw(workflow.ClosePRSettings{
				Trial:   false,
				Comment: "Hi @{pr:author} — closing this PR automatically after 7 days with unresolved merge conflicts.",
			})},
			{ID: "dmclose1", Type: workflow.DiscordDM, Name: "DM Auto-Close", Settings: raw(workflow.DiscordDMSettings{
				Trial:   false,
				Message: "Heads up: Autobot just closed {repo} #{pr:number} after 7 days with unresolved merge conflicts.",
			})},
			{ID: "mq1", Type: workflow.MergeQueue, Name: "Merge Queue", Settings: raw(workflow.MergeQueueSettings{
				ReviewReport: "{input.report}", DiscordChannel: "t1", ChatPurgeHours: 24, Trial: false,
			})},
		},
		Links: []workflow.Link{
			{From: "prconfnudge1", Out: "out", To: "postnudge1", In: "in"},
			{From: "prconfnudge1", Out: "out", To: "dmnudge1", In: "in"},
			{From: "prconfclose1", Out: "out", To: "closepr1", In: "in"},
			{From: "closepr1", Out: "out", To: "dmclose1", In: "in"},
			{From: "prconfnudge1", Out: "out", To: "mq1", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(conflictGraph)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	waitRunsDone := func() {
		t.Helper()
		waitFor(t, "conflict workflow runs to finish", func() bool {
			runs, _ := e.st.WorkflowRuns(ws.ID, 50)
			for _, r := range runs {
				if r.Status == "running" || r.Status == "queued" {
					return false
				}
			}
			return true
		})
	}

	// Record PR #80 (conflicting non-draft), PR #81 (conflicting draft — must be ignored),
	// and PR #82 (conflicting non-draft that resolves before 7 days).
	for _, num := range []int{80, 81, 82} {
		_ = e.st.SaveItem(ws.ID, store.Item{
			Number: num, Kind: "pr", Title: fmt.Sprintf("PR %d", num), State: "open",
			Author: "jcartu", Body: "Fix stuff.\nDiscord: jcartu_dc\n", Created: now, Updated: now,
		}, nil)
	}
	gh.mu.Lock()
	gh.conflicts = []github.OpenPRConflict{
		{Number: 80, Title: "Stale conflicted PR", Author: "jcartu", Body: "Discord: jcartu_dc", HeadSHA: "sha80a", BaseRef: "main", Mergeable: "CONFLICTING"},
		{Number: 81, Title: "Draft conflicted PR", Author: "jcartu", Body: "Discord: jcartu_dc", HeadSHA: "sha81a", BaseRef: "main", Draft: true, Mergeable: "CONFLICTING"},
		{Number: 82, Title: "Will rebase later", Author: "alice", Body: "", HeadSHA: "sha82a", BaseRef: "main", Mergeable: "CONFLICTING"},
	}
	gh.mu.Unlock()
	wsMap := map[int64]*store.Workspace{ws.ID: ws}

	// T+0: first observation records conflict in settings (NOT opening bogus cases!) — zero comments, DMs, or closes!
	fakeComments = nil
	e.ui.herdConflictedPRs(t.Context(), wsMap)
	if len(fakeComments) != 0 || len(gh.closedSnapshot()) != 0 {
		t.Fatalf("T+0 must not comment or close: comments=%d closed=%v", len(fakeComments), gh.closedSnapshot())
	}
	if _, err := e.st.CaseByNumber(ws.ID, 80); err == nil {
		t.Fatal("T+0 conflict scan must NOT open a bogus case file on unreviewed PR #80")
	}

	// T+25h: still under 48h — zero comments, zero DMs!
	now = now.Add(25 * time.Hour)
	e.ui.herdConflictedPRs(t.Context(), wsMap)
	if len(fakeComments) != 0 {
		t.Fatalf("T+25h must not nudge yet: comments=%v", fakeComments)
	}

	// T+49h (>2 days): canvas PR Conflict block fires for #80 and #82 (skipping draft #81)!
	now = now.Add(24 * time.Hour)
	beforeNudge := len(md.snapshot())
	e.ui.herdConflictedPRs(t.Context(), wsMap)
	waitRunsDone()
	if len(fakeComments) != 2 {
		t.Fatalf("expected 2 GitHub rebase nudges (#80 & #82, skipping draft #81), got %d: %+v", len(fakeComments), fakeComments)
	}
	if !strings.Contains(fakeComments[0], "7 days") || !strings.Contains(fakeComments[0], "automatically close") {
		t.Fatalf("nudge comment missing 7-day auto-close warning: %s", fakeComments[0])
	}
	dmSent := false
	for _, r := range md.snapshot()[beforeNudge:] {
		if r.Method == http.MethodPost && r.Path == "/channels/dm-u-jcartu-99/messages" && strings.Contains(r.Raw, "o/r #80") && strings.Contains(r.Raw, "7 days") {
			dmSent = true
		}
	}
	if !dmSent {
		t.Fatalf("expected Discord DM to u-jcartu-99 for PR #80; reqs=%+v", md.snapshot()[beforeNudge:])
	}

	// Author fixes conflicts on #82 (becomes MERGEABLE); #80 stays conflicted.
	// T+5d after nudge: still <7 days -> zero double-pings and zero closes!
	gh.mu.Lock()
	gh.conflicts[2].Mergeable = "MERGEABLE"
	gh.mu.Unlock()
	fakeComments = nil
	now = now.Add(5 * 24 * time.Hour)
	e.ui.herdConflictedPRs(t.Context(), wsMap)
	waitRunsDone()
	if len(fakeComments) != 0 || len(gh.closedSnapshot()) != 0 {
		t.Fatalf("T+5d after nudge must not double-ping or close early: comments=%d closed=%v", len(fakeComments), gh.closedSnapshot())
	}
	// Verify #82 was pruned from conflict_watch when it became MERGEABLE.
	if w := e.ui.loadConflictWatch(ws.ID); w[82].SHA != "" {
		t.Fatalf("expected #82 cleared from conflict_watch on MERGEABLE, got %+v", w[82])
	}

	// T+7d+1h after nudge: canvas PR Conflict (168h after prconfnudge1) fires ClosePR + DiscordDM on #80!
	now = now.Add(2*24*time.Hour + time.Hour)
	beforeClose := len(md.snapshot())
	e.ui.herdConflictedPRs(t.Context(), wsMap)
	waitRunsDone()
	if closed := gh.closedSnapshot(); len(closed) != 1 || closed[0] != 80 {
		t.Fatalf("expected PR #80 auto-closed after 7 days, got %v", closed)
	}
	if len(fakeComments) != 1 || !strings.Contains(fakeComments[0], "closing this PR automatically") {
		t.Fatalf("expected closing comment on PR #80, got %+v", fakeComments)
	}
	closeDM := false
	for _, r := range md.snapshot()[beforeClose:] {
		if r.Method == http.MethodPost && r.Path == "/channels/dm-u-jcartu-99/messages" && strings.Contains(r.Raw, "just closed") {
			closeDM = true
		}
	}
	if !closeDM {
		t.Fatalf("expected auto-close Discord DM to u-jcartu-99; reqs=%+v", md.snapshot()[beforeClose:])
	}

	// Verify 24-hour non-bot chat purge in #autobot:
	// - deletes old non-pinned human message (>24h)
	// - preserves recent human message (<24h)
	// - preserves old pinned human message (>24h, pinned=true)
	// - preserves old bot card (>24h, author.bot=true)
	md.mu.Lock()
	md.textMessages = []map[string]any{
		{"id": "h-old", "timestamp": now.Add(-25 * time.Hour).Format(time.RFC3339), "pinned": false, "author": map[string]any{"bot": false}},
		{"id": "h-new", "timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339), "pinned": false, "author": map[string]any{"bot": false}},
		{"id": "h-pin", "timestamp": now.Add(-48 * time.Hour).Format(time.RFC3339), "pinned": true, "author": map[string]any{"bot": false}},
		{"id": "b-old", "timestamp": now.Add(-72 * time.Hour).Format(time.RFC3339), "pinned": false, "author": map[string]any{"bot": true}},
	}
	md.mu.Unlock()
	b, _ := e.ui.bot(ws)
	beforePurge := len(md.snapshot())
	e.ui.maybePurgeMergeChannelChat(t.Context(), "t1", b)
	var purged []string
	for _, r := range md.snapshot()[beforePurge:] {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.Path, "/channels/t1/messages/") {
			purged = append(purged, strings.TrimPrefix(r.Path, "/channels/t1/messages/"))
		}
	}
	if strings.Join(purged, ",") != "h-old" {
		t.Fatalf("expected ONLY non-pinned human message >24h (h-old) to be purged, got %v", purged)
	}

	// Verify immediate "Purge non-bot chat now" (purge_chat=1) deletes BOTH old & recent non-pinned human messages,
	// while still preserving pinned human messages and bot cards!
	c := e.signIn("derek")
	beforeNowPurge := len(md.snapshot())
	code, loc, _ := c.post("/w/o/r/settings/discord/merge-sync", url.Values{
		"csrf": {c.csrf()}, "purge_chat": {"1"},
	})
	if code != http.StatusSeeOther || !strings.Contains(loc, "Purged+2+non-bot+message") {
		t.Fatalf("expected 303 purging 2 human messages, got %d %q", code, loc)
	}
	bulkPurged := false
	for _, r := range md.snapshot()[beforeNowPurge:] {
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages/bulk-delete" &&
			strings.Contains(r.Raw, `"h-old"`) && strings.Contains(r.Raw, `"h-new"`) &&
			!strings.Contains(r.Raw, `"h-pin"`) && !strings.Contains(r.Raw, `"b-old"`) {
			bulkPurged = true
		}
	}
	if !bulkPurged {
		t.Fatalf("expected immediate purge to use single bulk-delete for [h-old,h-new] (preserving h-pin and b-old); reqs=%+v", md.snapshot()[beforeNowPurge:])
	}

	// Verify startSuperReviewForPR locates older "code review summary" runs that predated PRSuperReview (e.g. PR #461 run #26).
	oldG := workflow.Graph{
		Defaults: workflow.ModelDefaults{Super: workflow.ModelRef{Provider: 1, Model: "gemini-4-neon"}},
		Nodes: []workflow.Node{
			{ID: "ev1", Type: "pr_opened", Name: "PR opened"},
			{ID: "sum1", Type: workflow.Agent, Name: "code review summary"},
			{ID: "post1", Type: workflow.Post, Name: "Post 2"},
		},
		Links: []workflow.Link{{From: "ev1", Out: "out", To: "sum1"}, {From: "sum1", Out: "out", To: "post1"}},
	}
	rawOldG, _ := json.Marshal(oldG)
	_, _ = e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawOldG), nil)
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 83, Kind: "pr", Title: "Legacy graph PR", State: "open", Author: "jcartu", HeadSHA: "sha83a", Created: now, Updated: now,
	}, nil)
	c83, _, _ := e.st.OpenCase(ws, 83, "pr", "Legacy graph PR", "")
	_ = e.st.SetCaseValue(c83.UUID, "review.summary", "### Recommendation: Ready To Merge\n\nLooks good.", "sum1")
	oldRunID, _ := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 83, HeadSHA: "sha83a", Graph: string(rawOldG),
	}, []string{"ev1", "sum1", "post1"}, nil)
	arSum, _, _, _ := e.st.StartAgentRun(store.AgentRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, NodeID: "sum1", NodeName: "code review summary", Item: 83, Model: "deepseek-4.1-flash-1017",
	}, nil)
	_ = e.st.SaveAgentRun(arSum, "met", "### Recommendation: Ready To Merge", 0)
	_ = e.st.SetWorkflowStep(oldRunID, store.WorkflowStep{NodeID: "ev1", Status: "done"})
	_ = e.st.SetWorkflowStep(oldRunID, store.WorkflowStep{NodeID: "sum1", Status: "done", AgentRun: arSum})
	_ = e.st.SetWorkflowStep(oldRunID, store.WorkflowStep{NodeID: "post1", Status: "done"})
	_ = e.st.FinishWorkflowRun(oldRunID, "done")
	if newRunID, serr := e.ui.startSuperReviewForPR(t.Context(), ws, 83, "derek", "Check bounds"); serr != nil || newRunID == 0 {
		t.Fatalf("startSuperReviewForPR on legacy 'code review summary' graph failed: runID=%d err=%v", newRunID, serr)
	}
}

// TestMergeQueueCrossRepoOrderingAndOldEditBulkReplace verifies that when multiple workspaces share
// one #text channel and a new Green PR shifts 3+ >1h-old cards down, syncMergeTextChannelOrdered
// leaves unchanged top cards alone, bulk-deletes the shifted old tail, and reposts strictly
// Green (all repos) -> Yellow -> Red without stalling on Discord's >1h edit 429 rate limit.
func TestMergeQueueCrossRepoOrderingAndOldEditBulkReplace(t *testing.T) {
	md := startMockMergeDiscord(t)
	e := newEnv(t)
	gh := &recordingMergeGH{gates: map[int]*github.PRGate{}}
	e.ui.gh = gh

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	e.ui.nowFn = func() time.Time { return now }

	derek := e.user("derek", true)
	ws1, err := e.st.CreateWorkspace("o/repo-a", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.st.CreateWorkspace("o/repo-b", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	_ = e.st.SetDiscordBot(ws1, "good-token", hex.EncodeToString(pub), derek)
	_ = e.st.SetDiscordBot(ws2, "good-token", hex.EncodeToString(pub), derek)
	_ = e.st.SetDiscordMergeChannel(ws1, "t1", "autobot", "", derek)
	_ = e.st.SetDiscordMergeChannel(ws2, "t1", "autobot", "", derek)

	seed := func(ws *store.Workspace, num int, sha string) *store.Case {
		c, _, _ := seedPRReview(t, e, ws, num, struct {
			title, author, association, headSHA, reviewedSHA string
			draft                                            bool
			labels                                           []string
			explore, summary, risk, riskConf, valueProp      string
			finalModel, lensModel, superModel                string
		}{
			title: fmt.Sprintf("PR %d", num), author: "alice", association: "MEMBER",
			headSHA: sha, reviewedSHA: sha,
			summary:    "### Recommendation: Ready To Merge\n\n- **Blockers:** 0 · **Should fix:** 0\n\nLooks good.",
			risk:       "Low",
			finalModel: "deepseek-4.1-flash-1017",
		})
		return c
	}

	okTrue, okFalse := true, false
	cA1 := seed(ws1, 10, "shaA10") // Green
	cA2 := seed(ws1, 11, "shaA11") // Yellow
	cA3 := seed(ws1, 12, "shaA12") // Red
	cA4 := seed(ws1, 13, "shaA13") // Red
	cB1 := seed(ws2, 20, "shaB20") // New Green from repo-b!

	gatesByKey := map[string]*github.PRGate{
		fmt.Sprintf("%d:10:shaA10", ws1.ID): {Mergeable: &okTrue, MergeableState: "clean", CIState: "passed"},
		fmt.Sprintf("%d:11:shaA11", ws1.ID): {Mergeable: &okTrue, MergeableState: "clean", CIState: "awaiting_approval", AwaitingApproval: 1},
		fmt.Sprintf("%d:12:shaA12", ws1.ID): {Mergeable: &okFalse, MergeableState: "dirty", CIState: "passed"},
		fmt.Sprintf("%d:13:shaA13", ws1.ID): {Mergeable: &okFalse, MergeableState: "dirty", CIState: "passed"},
		fmt.Sprintf("%d:20:shaB20", ws2.ID): {Mergeable: &okTrue, MergeableState: "clean", CIState: "passed"},
	}

	// Simulate 4 existing >2h-old bot messages in #autobot for ws1 (#10 Green, #11 Yellow, #12 Red, #13 Red).
	oldTS := now.Add(-3 * time.Hour).Format(time.RFC3339)
	md.mu.Lock()
	md.textMessages = []map[string]any{
		{"id": "5001", "timestamp": oldTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "5002", "timestamp": oldTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "5003", "timestamp": oldTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
		{"id": "5004", "timestamp": oldTS, "pinned": false, "author": map[string]any{"id": "1", "bot": true}},
	}
	md.mu.Unlock()

	// Seed #10 as already matching slot 5001 so prefix matching preserves 5001 untouched.
	rawItems, err := e.st.MergeReadyPRs([]int64{ws1.ID, ws2.ID})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := e.ui.bot(ws1)
	wsByID := map[int64]*store.Workspace{ws1.ID: ws1, ws2.ID: ws2}
	for _, it := range rawItems {
		if it.WorkspaceID == ws1.ID && it.Number == 10 {
			_ = e.st.EnrichMergeReadyItem(&it)
			gate := gatesByKey[fmt.Sprintf("%d:10:shaA10", ws1.ID)]
			ghBlocked, awaitingCI, ciFailed, hasConflict, ciURL, ghPills := evaluatePRGate(gate, fmt.Sprintf("https://github.com/%s/pull/%d", ws1.Name, it.Number))
			card := e.ui.buildMergeCard(ws1, it, workflow.ModelRef{}, wsTestInfo{})
			card.GitHubBlocked, card.CIAwaitingApproval, card.CIFailed, card.HasConflicts, card.CIURL, card.GitHubGatePills = ghBlocked, awaitingCI, ciFailed, hasConflict, ciURL, ghPills
			modeTag, _ := discordMergeModeTag(hasConflict, awaitingCI, ciFailed, gate)
			dk := discordMergeDedupeKey(card, modeTag)
			_ = e.st.SetCaseValue(cA1.UUID, "merge_ready:forum_post", "t1:5001", "merge_ready")
			_ = e.st.SetCaseValue(cA1.UUID, "merge_ready:notified", dk, "merge_ready")
		}
	}

	before := len(md.snapshot())
	res := e.ui.syncMergeTextChannelOrdered(t.Context(), "t1", b, wsByID, rawItems, gatesByKey, 0, 0)
	if res.Errors != 0 {
		t.Fatalf("expected 0 errors during old-tail bulk replace, got %+v", res)
	}

	// Verify 5002..5004 were bulk-deleted in 1 call (preserving 5001), zero PATCHes were sent,
	// and cards landed in strict order: Green (#10 @5001, #20 @first new) -> Yellow (#11) -> Red (#12, #13).
	bulkReplaced := false
	patchCount := 0
	for _, r := range md.snapshot()[before:] {
		if r.Method == http.MethodPatch {
			patchCount++
		}
		if r.Method == http.MethodPost && r.Path == "/channels/t1/messages/bulk-delete" &&
			!strings.Contains(r.Raw, `"5001"`) && strings.Contains(r.Raw, `"5002"`) && strings.Contains(r.Raw, `"5003"`) && strings.Contains(r.Raw, `"5004"`) {
			bulkReplaced = true
		}
	}
	if !bulkReplaced || patchCount != 0 {
		t.Fatalf("expected bulk-delete of shifted old tail [5002,5003,5004] with 0 PATCHes; bulk=%v patches=%d reqs=%+v", bulkReplaced, patchCount, md.snapshot()[before:])
	}
	slotOf := func(c *store.Case) string {
		v, _ := e.st.CaseValues(c.UUID)
		_, id, _ := strings.Cut(v["merge_ready:forum_post"], ":")
		return id
	}
	sA1, sB1, sA2, sA3, sA4 := slotOf(cA1), slotOf(cB1), slotOf(cA2), slotOf(cA3), slotOf(cA4)
	if sA1 != "5001" {
		t.Fatalf("unchanged top Green slot 5001 should be preserved; got %s", sA1)
	}
	if compareDiscordMsgID(sB1, sA2) >= 0 || compareDiscordMsgID(sA2, sA3) >= 0 || compareDiscordMsgID(sA3, sA4) >= 0 {
		t.Fatalf("expected strict Green->Yellow->Red cross-repo order (ws2#20 < ws1#11 < ws1#12 < ws1#13), got B1=%s A2=%s A3=%s A4=%s", sB1, sA2, sA3, sA4)
	}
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
			{ID: "dm1", Type: workflow.DiscordDM, Name: "DM Author", Settings: raw(workflow.DiscordDMSettings{
				Trial: true, Message: "Please rebase {pr}",
			})},
		},
		Links: []workflow.Link{{From: "cf1", Out: "out", To: "dm1", In: "in"}},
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
				ReviewReport: "{input.report}", DiscordChannel: "chan-main", ChatPurgeHours: 24, Trial: false,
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

	// 1. Follow-up-only MergeQueue must NOT hijack mergeQueueConfig's Discord channel.
	if ch, _, _, fromCanvas := e.ui.mergeQueueConfig(ws.ID); !fromCanvas || ch != "chan-main" {
		t.Fatalf("mergeQueueConfig: ch=%q fromCanvas=%v, want chan-main, true", ch, fromCanvas)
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
	for _, want := range []string{"#810", "Experimental", "Testing recommended (optional)", "Test Recommendation (optional)", "KV page eviction under backpressure", "Send to Testing"} {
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

	// 4. Subsequent PASSING test report restores #810 to Ready to merge and switches CTA to "Re-run Testing".
	if err := e.st.SetPRQueueTestReport(ws.ID, 810, c810.UUID, sha1, "## Hardware Test Results\n**Verdict:** PASS — zero leaks observed."); err != nil {
		t.Fatal(err)
	}
	_, readyAfterPass := c.get("/w/o/r/merge-ready?show=ready")
	for _, want := range []string{"selene: zero-copy kv page reuse", "Passed", "Re-run Testing"} {
		if !strings.Contains(readyAfterPass, want) {
			t.Fatalf("show=ready missing %q after passing test", want)
		}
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
