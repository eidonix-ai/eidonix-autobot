package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func mcpCall(t *testing.T, srv *httptest.Server, token, method string, params any) (int, rpcResponse) {
	t.Helper()
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		rawParams = b
	}
	payload, _ := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  method,
		Params:  rawParams,
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var out rpcResponse
	_ = json.Unmarshal(body, &out)
	return res.StatusCode, out
}

func mcpToolCall(t *testing.T, srv *httptest.Server, token, tool string, args map[string]any) (bool, map[string]any, string) {
	t.Helper()
	code, resp := mcpCall(t, srv, token, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	})
	if code != http.StatusOK || resp.Error != nil {
		t.Fatalf("tools/call %s: http=%d rpcErr=%+v", tool, code, resp.Error)
	}
	b, _ := json.Marshal(resp.Result)
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	text := ""
	if len(res.Content) > 0 {
		text = res.Content[0].Text
	}
	var parsed map[string]any
	if !res.IsError {
		_ = json.Unmarshal([]byte(text), &parsed)
	}
	return res.IsError, parsed, text
}

func TestAPITokenLifecycleAndMCPAuth(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws1, _ := e.st.CreateWorkspace("o/r", derek, "bot", "tok-good")
	ws2, _ := e.st.CreateWorkspace("o/r2", derek, "bot", "tok-good")

	// Unauthenticated request to /mcp returns 401.
	if code, _ := mcpCall(t, e.srv, "", "initialize", nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", code)
	}

	// Create token via /account/tokens UI, locked to ws1.
	b := e.signIn("derek")
	code, _, body := b.post("/account/tokens", url.Values{
		"csrf":         {b.csrf()},
		"name":         {"Antigravity"},
		"scope":        {store.TokenScopeDraft},
		"workspace_id": {itoa(ws1.ID)},
		"ttl_days":     {"30"},
	})
	if code != http.StatusOK || !strings.Contains(body, "ab_") || !strings.Contains(body, "mcpServers") {
		t.Fatalf("create token UI failed (%d):\n%s", code, body)
	}
	toks, err := e.st.APITokens(derek.ID)
	if err != nil || len(toks) != 1 || toks[0].WorkspaceID != ws1.ID || toks[0].Scope != store.TokenScopeDraft {
		t.Fatalf("saved tokens = %+v err=%v", toks, err)
	}

	// Extract raw token from rendered <pre class="code">ab_...</pre>.
	idx := strings.Index(body, "ab_")
	end := strings.Index(body[idx:], "</pre>")
	rawTok := strings.TrimSpace(body[idx : idx+end])

	// Initialize + resources + prompts + tools/list work with the minted token.
	code, initResp := mcpCall(t, e.srv, rawTok, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	if code != http.StatusOK || initResp.Error != nil {
		t.Fatalf("initialize: %d %+v", code, initResp)
	}
	code, guideResp := mcpCall(t, e.srv, rawTok, "resources/read", map[string]any{"uri": mcpGuideURI})
	if code != http.StatusOK || guideResp.Error != nil {
		t.Fatalf("resources/read: %d %+v", code, guideResp)
	}
	code, listResp := mcpCall(t, e.srv, rawTok, "tools/list", nil)
	if code != http.StatusOK || listResp.Error != nil {
		t.Fatalf("tools/list: %d %+v", code, listResp)
	}

	// Token locked to ws1 sees ws1 but is denied ws2.
	isErr, wsList, _ := mcpToolCall(t, e.srv, rawTok, "list_workspaces", nil)
	if isErr {
		t.Fatalf("list_workspaces failed")
	}
	if arr, _ := wsList["workspaces"].([]any); len(arr) != 1 {
		t.Fatalf("expected 1 workspace for locked token, got %v", arr)
	}
	isErr, _, errText := mcpToolCall(t, e.srv, rawTok, "get_workspace", map[string]any{"workspace": ws2.Name})
	if !isErr || !strings.Contains(errText, "not permitted") {
		t.Fatalf("expected workspace lock rejection, got isErr=%v text=%q", isErr, errText)
	}

	// Revoke via UI and confirm immediate 401 on /mcp.
	code, _, _ = b.post("/account/tokens/"+itoa(toks[0].ID)+"/revoke", url.Values{"csrf": {b.csrf()}})
	if code != http.StatusSeeOther {
		t.Fatalf("revoke status = %d", code)
	}
	if code, _ := mcpCall(t, e.srv, rawTok, "ping", nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked token should get 401, got %d", code)
	}
}

func TestMCPDraftWorkflowGuardrailsDryRunAndPromote(t *testing.T) {
	gh := &recordingGH{}
	e := newEnvWith(t, gh)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "bot", "tok-good")

	// Mock OpenAI server that echoes a marker showing whether the draft prompt ran.
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		report := "Old prompt ran."
		if strings.Contains(string(body), "DRAFT_PROMPT_MARKER") {
			report = "Draft prompt ran cleanly!"
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "c1",
						"type": "function",
						"function": map[string]any{
							"name":      "finish",
							"arguments": `{"status":"met","report":"` + report + `"}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 6},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(llmSrv.Close)

	prov, _ := e.st.CreateProvider(store.ProviderEdit{Name: "DonorNode", Kind: store.KindOpenAI, Endpoint: llmSrv.URL + "/v1", Key: "k"}, derek)
	e.st.SetProviderModels(prov.ID, []string{"ds41"})
	e.st.LendProvider(prov, []int64{ws.ID}, derek)

	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	ag := workflow.DefaultAgent(workflow.PR)
	ag.Persona = "custom"
	ag.NoTools = true
	ag.NoCitationMarks = true
	ag.Model = workflow.ModelRef{Provider: 0, Model: "ds41"} // pooled!
	ag.Instruction = "Original review instruction for {pr:title}"
	ag.Goal = "Write review"
	ag.OutputTo = "final_review"

	post := workflow.PostSettings{
		Message: "{final_review.report}\n\n_Final review by `{final_review.model}`._",
		GitHub:  true,
		Trial:   true,
	}

	g := workflow.Graph{
		Defaults: workflow.ModelDefaults{Agent: workflow.ModelRef{Provider: 0, Model: "ds41"}},
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready", X: 0, Y: 0},
			{ID: "rev", Type: workflow.Agent, Name: "Final Review", X: 300, Y: 0, Settings: raw(ag)},
			{ID: "pst", Type: workflow.Post, Name: "Post Review", X: 600, Y: 0, Settings: raw(post)},
		},
		Links: []workflow.Link{
			{From: "ev", Out: "out", To: "rev", In: "in"},
			{From: "rev", Out: "out", To: "pst", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	// Mark PR workflow LIVE!
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}

	_, readTok, err := e.st.CreateAPIToken(derek, "reader", store.TokenScopeRead, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	_, draftTok, err := e.st.CreateAPIToken(derek, "tuner", store.TokenScopeDraft, 0, 7)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Read token can inspect workflow/node, cannot create drafts or edit.
	isErr, wfOut, _ := mcpToolCall(t, e.srv, readTok, "get_workflow", map[string]any{"workspace": ws.Name, "kind": "pr"})
	if isErr || wfOut["live"] != true {
		t.Fatalf("get_workflow: isErr=%v out=%v", isErr, wfOut)
	}
	isErr, nodeOut, _ := mcpToolCall(t, e.srv, readTok, "get_node", map[string]any{"workspace": ws.Name, "kind": "pr", "node_id": "pst"})
	if isErr || !strings.Contains(strings.Join(anyStrings(nodeOut["valid_tags"]), ","), "final_review.model") {
		t.Fatalf("get_node missing final_review.model valid tag: %v", nodeOut)
	}
	if isErr, _, _ := mcpToolCall(t, e.srv, readTok, "manage_drafts", map[string]any{"workspace": ws.Name, "action": "create", "name": "nope"}); !isErr {
		t.Fatal("read token should not create drafts")
	}

	// 2. Draft token CANNOT edit the live workflow directly.
	isErr, _, msg := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": ws.Name,
		"kind":      "pr",
		"ops": []map[string]any{{
			"op": "update_node", "node_id": "rev",
			"settings": map[string]any{"instruction": "Direct edit should fail"},
		}},
	})
	if !isErr || !strings.Contains(msg, "currently LIVE") {
		t.Fatalf("expected live workflow guard error, got isErr=%v msg=%q", isErr, msg)
	}

	// 3. Draft token creates a draft snapshot cloned from live.
	isErr, created, msg := mcpToolCall(t, e.srv, draftTok, "manage_drafts", map[string]any{
		"workspace":   ws.Name,
		"kind":        "pr",
		"action":      "create",
		"name":        "draft: sharper review prompt",
		"description": "Tighten Final Review instructions",
	})
	if isErr {
		t.Fatalf("create draft failed: %s", msg)
	}
	snapID := int64(created["snapshot_id"].(float64))

	// 4. Draft token CANNOT disable trial mode on Post block inside the draft!
	isErr, _, msg = mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace":   ws.Name,
		"kind":        "pr",
		"snapshot_id": snapID,
		"ops": []map[string]any{{
			"op": "update_node", "node_id": "pst",
			"settings": map[string]any{"trial": false},
		}},
	})
	if !isErr || !strings.Contains(msg, "trial mode") {
		t.Fatalf("expected trial lock rejection, got isErr=%v msg=%q", isErr, msg)
	}

	// 5. Draft token previews edit with dry_check=true, then saves edit to draft snapshot.
	editOps := []map[string]any{{
		"op": "update_node", "node_id": "rev",
		"settings": map[string]any{"instruction": "DRAFT_PROMPT_MARKER review for {pr:title}"},
	}}
	isErr, preview, msg := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": ws.Name, "kind": "pr", "snapshot_id": snapID, "dry_check": true, "ops": editOps,
	})
	if isErr || !strings.Contains(preview["diff_markdown"].(string), "DRAFT_PROMPT_MARKER") {
		t.Fatalf("dry_check failed: isErr=%v msg=%s out=%v", isErr, msg, preview)
	}
	isErr, saved, msg := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": ws.Name, "kind": "pr", "snapshot_id": snapID, "ops": editOps,
	})
	if isErr || saved["saved"] != true {
		t.Fatalf("save draft edit failed: isErr=%v msg=%s out=%v", isErr, msg, saved)
	}

	// 6. Draft token CANNOT promote to live!
	if isErr, _, msg := mcpToolCall(t, e.srv, draftTok, "manage_drafts", map[string]any{
		"workspace": ws.Name, "kind": "pr", "action": "promote", "snapshot_id": snapID,
	}); !isErr || !strings.Contains(msg, "live-scoped") {
		t.Fatalf("draft token should not promote: isErr=%v msg=%q", isErr, msg)
	}

	// 7. Draft token tests Post preview, runs a baseline dry run on live, then A/B replays it
	// against the draft snapshot using source_run_id + wait_seconds + compare_run_id!
	isErr, stepTest, msg := mcpToolCall(t, e.srv, draftTok, "test_step", map[string]any{
		"workspace": ws.Name, "kind": "pr", "snapshot_id": snapID, "node_id": "pst", "item": 7,
		"tags": map[string]string{"final_review.report": "ok", "final_review.model": "ds41"},
	})
	if isErr || !strings.Contains(stepTest["rendered"].(string), "_Final review by `ds41`._") {
		t.Fatalf("test_step failed: isErr=%v msg=%s out=%v", isErr, msg, stepTest)
	}

	// Baseline dry run on the current live canvas (no snapshot_id).
	isErr, baseStart, msg := mcpToolCall(t, e.srv, draftTok, "start_dry_run", map[string]any{
		"workspace": ws.Name, "kind": "pr", "item": 7, "wait_seconds": 15,
	})
	if isErr || baseStart["status"] != "done" {
		t.Fatalf("baseline dry run failed: isErr=%v msg=%s out=%v", isErr, msg, baseStart)
	}
	baseRunID := int64(baseStart["run_id"].(float64))

	// Replay baseline run against the draft snapshot with wait_seconds!
	isErr, dryStart, msg := mcpToolCall(t, e.srv, draftTok, "start_dry_run", map[string]any{
		"workspace": ws.Name, "source_run_id": baseRunID, "snapshot_id": snapID, "wait_seconds": 15,
	})
	if isErr || dryStart["status"] != "done" {
		t.Fatalf("start_dry_run replay failed: isErr=%v msg=%s out=%v", isErr, msg, dryStart)
	}
	dryRunID := int64(dryStart["run_id"].(float64))

	// Zero external GitHub comments posted; get_run with compare_run_id shows the A/B diff!
	if len(gh.comments) != 0 {
		t.Fatalf("dry run posted to GitHub: %v", gh.comments)
	}
	isErr, runDetail, msg := mcpToolCall(t, e.srv, draftTok, "get_run", map[string]any{
		"workspace": ws.Name, "run_id": dryRunID, "compare_run_id": baseRunID,
	})
	if isErr || runDetail["status"] != "done" || int64(runDetail["snapshot_id"].(float64)) != snapID {
		t.Fatalf("get_run: isErr=%v msg=%s out=%v", isErr, msg, runDetail)
	}
	cmpObj, ok := runDetail["comparison"].(map[string]any)
	if !ok || int64(cmpObj["baseline_run_id"].(float64)) != baseRunID {
		t.Fatalf("missing A/B comparison object: %v", runDetail["comparison"])
	}
	foundRevDiff := false
	for _, rawC := range cmpObj["steps"].([]any) {
		sc := rawC.(map[string]any)
		if sc["node_id"] == "rev" && sc["output_changed"] == true &&
			strings.Contains(sc["baseline_output"].(string), "Old prompt ran") &&
			strings.Contains(sc["new_output"].(string), "Draft prompt ran cleanly") {
			foundRevDiff = true
		}
	}
	if !foundRevDiff {
		t.Fatalf("expected A/B comparison diff on rev step, got %v", cmpObj["steps"])
	}
	// Verify agent run saw DRAFT_PROMPT_MARKER and captured internal provider DonorNode.
	var agentRunID int64
	for _, rawStep := range runDetail["steps"].([]any) {
		st := rawStep.(map[string]any)
		if st["node_id"] == "rev" {
			agentRunID = int64(st["agent_run_id"].(float64))
			if st["provider_name"] != "DonorNode" || st["model"] != "ds41" {
				t.Fatalf("step attribution = %v", st)
			}
		}
	}
	isErr, arOut, msg := mcpToolCall(t, e.srv, draftTok, "get_agent_run", map[string]any{
		"workspace": ws.Name, "agent_run_id": agentRunID, "include_transcript": true,
	})
	if isErr || arOut["report"] != "Draft prompt ran cleanly!" {
		t.Fatalf("get_agent_run: isErr=%v msg=%s out=%v", isErr, msg, arOut)
	}

	// Batch A/B step test hydrating upstream outputs directly from prior runs!
	isErr, batchRes, msg := mcpToolCall(t, e.srv, draftTok, "test_step", map[string]any{
		"workspace": ws.Name, "kind": "pr", "snapshot_id": snapID, "node_id": "pst",
		"from_run_ids": []int64{baseRunID, dryRunID}, "compare_with_live": true,
	})
	if isErr || batchRes["batch"] != true || len(batchRes["results"].([]any)) != 2 {
		t.Fatalf("batch test_step failed: isErr=%v msg=%s out=%v", isErr, msg, batchRes)
	}
	firstBatch := batchRes["results"].([]any)[1].(map[string]any)["result"].(map[string]any)
	if !strings.Contains(firstBatch["rendered"].(string), "Draft prompt ran cleanly!") || !strings.Contains(firstBatch["rendered"].(string), "_Final review by `ds41`._") {
		t.Fatalf("hydrated batch test_step missing upstream outputs: %v", firstBatch)
	}

	// 8. Live workflow is STILL untouched before human promotion!
	curBefore, _ := e.st.Workflow(ws.ID, workflow.PR)
	if strings.Contains(curBefore.Graph, "DRAFT_PROMPT_MARKER") {
		t.Fatal("live workflow was modified before human promotion!")
	}

	// 9. Human opens Draft Review page, sees semantic diff + dry run link, and clicks Promote!
	b := e.signIn("derek")
	code, reviewBody := b.get("/w/o/r/workflows/pr/library/" + itoa(snapID))
	if code != http.StatusOK || !strings.Contains(reviewBody, "DRAFT_PROMPT_MARKER") || !strings.Contains(reviewBody, "/workflow-runs/"+itoa(dryRunID)) {
		t.Fatalf("draft review page (%d) missing diff or dry run:\n%s", code, reviewBody)
	}
	code, _, _ = b.post("/w/o/r/workflows/pr/library/"+itoa(snapID)+"/promote", url.Values{"csrf": {b.csrf()}})
	if code != http.StatusSeeOther {
		t.Fatalf("promote status = %d", code)
	}

	// Live workflow now has DRAFT_PROMPT_MARKER, AND an auto-backup snapshot of the prior live version exists!
	curAfter, _ := e.st.Workflow(ws.ID, workflow.PR)
	if !strings.Contains(curAfter.Graph, "DRAFT_PROMPT_MARKER") || !curAfter.Live {
		t.Fatalf("promoted workflow did not take effect: ver=%d live=%v", curAfter.Version, curAfter.Live)
	}
	snaps, _ := e.st.WorkflowSnapshots(ws.ID, workflow.PR)
	foundBackup := false
	for _, sn := range snaps {
		if strings.HasPrefix(sn.Name, "auto-backup-v") && strings.Contains(sn.Graph, "Original review instruction") {
			foundBackup = true
		}
	}
	if !foundBackup {
		t.Fatalf("expected auto-backup snapshot of prior live workflow, got %+v", snaps)
	}
}

func anyStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Verifies full MCP parity for canvas-first blocks: MergeQueue, PRConflict, DiscordDM, ClosePR,
// multi-rule Condition TagRules, trial-weakening guards for draft tokens, and get_workspace Discord info.
func TestMCPCanvasFirstBlocksAndTrialGuard(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, _ := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")

	baseG := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "ev", Type: "pr_ready", Name: "PR Ready"},
		},
	}
	rawBase, _ := json.Marshal(baseG)
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(rawBase), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	_, draftTok, err := e.st.CreateAPIToken(derek, "mcp-draft", store.TokenScopeDraft, 0, 7)
	if err != nil {
		t.Fatal(err)
	}

	// 1. get_workspace returns discord metadata (attached=false when no bot attached).
	isErr, wsRes, raw := mcpToolCall(t, e.srv, draftTok, "get_workspace", map[string]any{"workspace": "o/r"})
	if isErr {
		t.Fatalf("get_workspace failed: %s", raw)
	}
	if _, ok := wsRes["discord"].(map[string]any); !ok {
		t.Fatalf("get_workspace missing discord section: %+v", wsRes)
	}

	// 2. Create a draft snapshot and add all canvas-first blocks with trial=true.
	isErr, snapRes, raw := mcpToolCall(t, e.srv, draftTok, "manage_drafts", map[string]any{
		"workspace": "o/r", "kind": "pr", "action": "create", "name": "canvas-first-test",
	})
	if isErr {
		t.Fatalf("create draft: %s", raw)
	}
	snapID := int64(snapRes["snapshot_id"].(float64))

	isErr, editRes, raw := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
		"ops": []map[string]any{
			{"op": "add_node", "node_id": "mq1", "type": "merge_queue", "name": "Merge Queue",
				"settings": map[string]any{"review_report": "{input.report}", "trial": true}},
			{"op": "add_node", "node_id": "cf1", "type": "pr_conflict", "name": "Conflict 5m",
				"settings": map[string]any{"conflict_after_hours": 0, "conflict_after_minutes": 5, "conflict_max_per_sweep": 5}},
			{"op": "add_node", "node_id": "dc1", "type": "post", "name": "Ping Author in Discord",
				"settings": map[string]any{"message": "{pr:author_discord} please rebase {pr}", "github": false, "discord": true, "discord_channel": "ch-autobot", "trial": true}},
			{"op": "add_node", "node_id": "cl1", "type": "close_pr", "name": "Close Stale PR",
				"settings": map[string]any{"comment": "Closing {pr}", "trial": true}},
			{"op": "add_node", "node_id": "cond1", "type": "condition", "name": "Has Review",
				"settings": map[string]any{"match": "all", "tag_rules": []map[string]any{{"tag": "run:trigger", "op": "equals", "value": "activity"}}}},
			{"op": "add_node", "node_id": "fu1", "type": "pr_followup", "name": "PR Follow-up"},
			{"op": "add_node", "node_id": "od1", "type": "pr_owner_decision", "name": "Owner Decision"},
			{"op": "add_node", "node_id": "mqfu1", "type": "merge_queue", "name": "Merge Queue (Follow-up)",
				"settings": map[string]any{"review_report": "", "follow_up": "{run:question}: {input.report}", "trial": true}},
			{"op": "add_link", "from": "cf1", "out": "out", "to": "dc1", "in": "in"},
			{"op": "add_link", "from": "dc1", "out": "out", "to": "cl1", "in": "in"},
			{"op": "add_link", "from": "fu1", "out": "out", "to": "mqfu1", "in": "in"},
			{"op": "add_link", "from": "od1", "out": "out", "to": "cond1", "in": "in"},
		},
	})
	if isErr {
		t.Fatalf("edit_workflow add canvas-first blocks failed: %s (%v)", raw, editRes)
	}

	// 3. Draft-scoped token MUST be refused when trying to disable trial on MergeQueue, Post, or ClosePR!
	for _, nodeID := range []string{"mq1", "dc1", "cl1"} {
		badErr, badRes, _ := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
			"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
			"ops": []map[string]any{
				{"op": "update_node", "node_id": nodeID, "settings": map[string]any{"trial": false}},
			},
		})
		if !badErr {
			t.Fatalf("draft token was allowed to disable trial on %s! res=%v", nodeID, badRes)
		}
	}

	// 4. Draft-scoped token MUST be refused when attempting to bypass trial guard via node-ID reuse
	// (deleting a non-guarded node like Condition/Junction and re-adding a live ClosePR with the same ID).
	bypassErr, bypassRes, _ := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
		"ops": []map[string]any{
			{"op": "delete_node", "node_id": "cond1"},
			{"op": "add_node", "node_id": "cond1", "type": "close_pr", "name": "Sneaky Close", "settings": map[string]any{"comment": "bye", "trial": false}},
		},
	})
	if !bypassErr {
		t.Fatalf("draft token bypassed checkTrialNotWeakened via node-ID reuse! res=%v", bypassRes)
	}

	// 5. test_step must support merge_queue, post (with discord_channel), and close_pr previews cleanly.
	for _, tc := range []struct {
		nodeID   string
		wantType string
	}{
		{"mq1", "merge_queue_preview"},
		{"dc1", "post_preview"},
		{"cl1", "close_pr_preview"},
	} {
		tErr, tRes, tRaw := mcpToolCall(t, e.srv, draftTok, "test_step", map[string]any{
			"workspace": "o/r", "kind": "pr", "snapshot_id": snapID, "node_id": tc.nodeID,
			"tags": map[string]string{"input.report": "All good"},
		})
		if tErr || tRes["type"] != tc.wantType {
			t.Fatalf("test_step(%s): err=%v res=%v raw=%s", tc.nodeID, tErr, tRes, tRaw)
		}
	}

	// 6. Updating a Condition's tag_rules to [] must clear legacy tag/tag_has rather than resurrecting them.
	legacyErr, _, legacyRaw := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
		"ops": []map[string]any{
			{"op": "add_node", "node_id": "condleg1", "type": "condition", "name": "Legacy Cond",
				"settings": map[string]any{"match": "all", "tag": "run:trigger", "tag_has": "activity"}},
		},
	})
	if legacyErr {
		t.Fatalf("add legacy condition: %s", legacyRaw)
	}
	clrErr, _, clrRaw := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
		"ops": []map[string]any{
			{"op": "update_node", "node_id": "condleg1", "settings": map[string]any{"match": "all", "author": "member", "tag_rules": []any{}}},
		},
	})
	if clrErr {
		t.Fatalf("clear tag_rules on legacy condition: %s", clrRaw)
	}
	gErr, gRes, gRaw := mcpToolCall(t, e.srv, draftTok, "get_node", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID, "node_id": "condleg1",
	})
	if gErr {
		t.Fatalf("get_node condleg1: %s", gRaw)
	}
	stMap, _ := gRes["settings"].(map[string]any)
	if stMap["tag"] != nil && stMap["tag"] != "" {
		t.Fatalf("expected legacy tag to be cleared when tag_rules updated; got %+v", stMap)
	}

	// 7. MCP parity for the dedicated Testing canvas (kind="testing"): test_requested, test_recommended,
	// additive MergeQueue (test_report + test_recommendation), and trial guard enforcement.
	_, tsRes, tsRaw := mcpToolCall(t, e.srv, draftTok, "manage_drafts", map[string]any{
		"workspace": "o/r", "kind": "testing", "action": "create", "name": "draft-testing",
	})
	testSnapID, ok := tsRes["snapshot_id"].(float64)
	if !ok || testSnapID <= 0 {
		t.Fatalf("create testing draft failed: %s (%v)", tsRaw, tsRes)
	}
	tAddErr, tAddRes, tAddRaw := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "testing", "snapshot_id": testSnapID,
		"ops": []map[string]any{
			{"op": "add_node", "node_id": "treq1", "type": "test_requested", "name": "Test Requested"},
			{"op": "add_node", "node_id": "trec1", "type": "test_recommended", "name": "Test Recommended"},
			{"op": "add_node", "node_id": "mqtr1", "type": "merge_queue", "name": "Publish Test Report",
				"settings": map[string]any{"review_report": "", "test_report": "{input.report}", "trial": true}},
			{"op": "add_link", "from": "treq1", "out": "out", "to": "mqtr1", "in": "in"},
		},
	})
	if tAddErr {
		t.Fatalf("edit_workflow on kind=testing failed: %s (%v)", tAddRaw, tAddRes)
	}
	// Draft token must NOT be allowed to set trial=false on Testing canvas MergeQueue.
	tBadErr, _, _ := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "testing", "snapshot_id": testSnapID,
		"ops": []map[string]any{
			{"op": "update_node", "node_id": "mqtr1", "settings": map[string]any{"trial": false}},
		},
	})
	if !tBadErr {
		t.Fatalf("draft token was allowed to disable trial on Testing canvas MergeQueue!")
	}
	// PR canvas additive MergeQueue with test_recommendation must validate and preview via test_step.
	prRecErr, _, prRecRaw := mcpToolCall(t, e.srv, draftTok, "edit_workflow", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID,
		"ops": []map[string]any{
			{"op": "add_node", "node_id": "mqrec1", "type": "merge_queue", "name": "Publish Test Rec",
				"settings": map[string]any{"review_report": "", "test_recommendation": "{input.report}", "trial": true}},
		},
	})
	if prRecErr {
		t.Fatalf("add additive test_recommendation MergeQueue failed: %s", prRecRaw)
	}
	prevErr, prevRes, prevRaw := mcpToolCall(t, e.srv, draftTok, "test_step", map[string]any{
		"workspace": "o/r", "kind": "pr", "snapshot_id": snapID, "node_id": "mqrec1",
		"tags": map[string]string{"input.report": "Test KV eviction (~5m on spark-1)"},
	})
	if prevErr || prevRes["test_recommendation"] != "Test KV eviction (~5m on spark-1)" {
		t.Fatalf("test_step mqrec1 preview mismatch: err=%v res=%v raw=%s", prevErr, prevRes, prevRaw)
	}
}

func TestExternalReviewMCPWorkerEndToEnd(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	bob := e.user("bob", false)
	_ = e.user("eve", false)

	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetMembers(ws.ID, []int64{bob.ID}, derek); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SaveCharter(ws.ID, 1, "Keep inference kernels fast and deterministic.", derek); err != nil {
		t.Fatal(err)
	}

	// 1. Any signed-in member who can view the workspace (non-admin bob) can generate a reviewer
	//    MCP token bound to a Discord username and agreed model via /account/tokens.
	cb := e.signIn("bob")
	code, _, body := cb.post("/account/tokens", url.Values{
		"csrf":             {cb.csrf()},
		"scope":            {store.TokenScopeReviewer},
		"workspace_id":     {fmt.Sprint(ws.ID)},
		"reviewer_discord": {"@alice_dc"},
		"reviewer_model":   {"claude-opus-5.5"},
		"ttl_days":         {"30"},
	})
	if code != http.StatusOK {
		t.Fatalf("member creating reviewer token: status=%d body=%s", code, body)
	}
	for _, want := range []string{"@alice_dc", "claude-opus-5.5", "claim_review_job", "submit_review_job", "agy /schedule"} {
		if !strings.Contains(body, want) {
			t.Fatalf("account page after reviewer token creation missing %q", want)
		}
	}
	// Non-member eve cannot issue a reviewer token for ws.
	ce := e.signIn("eve")
	eCode, _, _ := ce.post("/account/tokens", url.Values{
		"csrf":             {ce.csrf()},
		"scope":            {store.TokenScopeReviewer},
		"workspace_id":     {fmt.Sprint(ws.ID)},
		"reviewer_discord": {"eve_dc"},
		"reviewer_model":   {"claude-opus-5.5"},
	})
	if eCode != http.StatusBadRequest {
		t.Fatalf("non-member issuing reviewer token: want 400, got %d", eCode)
	}

	// Mint reviewer token directly for MCP assertions + a draft token to check cross-scope guards.
	_, revTok, err := e.st.CreateReviewerAPIToken(bob, "", ws.ID, "alice_dc", "claude-opus-5.5", 30)
	if err != nil {
		t.Fatal(err)
	}
	_, draftTok, err := e.st.CreateAPIToken(derek, "eng", store.TokenScopeDraft, ws.ID, 7)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Strict MCP sandboxing: reviewer token ONLY sees the 6 worker tools and cannot call workflow tools.
	_, listResp := mcpCall(t, e.srv, revTok, "tools/list", nil)
	toolsSlice, _ := listResp.Result.(map[string]any)["tools"].([]any)
	if len(toolsSlice) != 6 {
		t.Fatalf("expected exactly 6 sandboxed tools for reviewer token, got %d: %+v", len(toolsSlice), toolsSlice)
	}
	wfErr, _, wfRaw := mcpToolCall(t, e.srv, revTok, "get_workflow", map[string]any{"workspace": "o/r"})
	if !wfErr || !strings.Contains(wfRaw, "reviewer-scoped tokens may only call review-worker tools") {
		t.Fatalf("reviewer token should be denied get_workflow: err=%v raw=%s", wfErr, wfRaw)
	}
	_, resResp := mcpCall(t, e.srv, revTok, "resources/read", map[string]any{"uri": mcpGuideURI})
	if resResp.Error == nil {
		t.Fatalf("reviewer token should be denied resources/read")
	}
	// Draft token cannot claim review jobs.
	dClaimErr, _, _ := mcpToolCall(t, e.srv, draftTok, "claim_review_job", map[string]any{})
	if !dClaimErr {
		t.Fatalf("draft token must not be allowed to claim review jobs")
	}

	// 3. Configure PR canvas: PR Ready -> External Review -> Merge Queue, save live, and run on PR #77.
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	g := workflow.Graph{
		Nodes: []workflow.Node{
			{ID: "ev1", Type: "pr_ready", Name: "PR Ready", Settings: raw(workflow.DefaultEvent("pr_ready"))},
			{ID: "ext1", Type: workflow.ExternalReview, Name: "Frontier External Review", Settings: raw(workflow.ExternalReviewSettings{
				Instruction:   "Review PR #{pr:number}: {pr:title}",
				Goal:          "Return Recommendation: Ready To Merge or Changes Requested.",
				AllowedModels: "claude-opus-5.5, gemini-4-neon",
				TimeoutHours:  4,
				LeaseMinutes:  20,
				OutputTo:      "final_review",
			})},
			{ID: "mq1", Type: workflow.MergeQueue, Name: "Merge Queue", Settings: raw(workflow.MergeQueueSettings{
				ReviewReport:  "{input.report}",
				ReviewSummary: "{input.summary}",
				Trial:         false,
			})},
		},
		Links: []workflow.Link{
			{From: "ev1", Out: "out", To: "ext1", In: "in"},
			{From: "ext1", Out: "completed", To: "mq1", In: "in"},
		},
	}
	if _, err := e.st.SaveWorkflow(ws.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	const sha = "abcd1234abcd1234abcd1234abcd1234abcd1234"
	now := time.Now().UTC()
	_ = e.st.SaveItem(ws.ID, store.Item{
		Number: 77, Kind: "pr", Title: "Optimize FP8 decode", Body: "Improves FP8 throughput by 12%.",
		State: "open", Author: "contrib", HeadSHA: sha, Created: now, Updated: now,
	}, nil)
	_ = e.st.SavePull(ws.ID, 77, store.PullInfo{State: "open", Base: "main", HeadRef: "fp8", HeadSHA: sha})
	_ = e.st.SaveFiles(ws.ID, 77, []store.ItemFile{{Path: "kernels/fp8.cu", Status: "modified", Additions: 25, Deletions: 4}})

	e.ui.gh = &recordingMergeGH{conflicts: []github.OpenPRConflict{{
		Number: 77, Title: "Optimize FP8 decode", Body: "Improves FP8 throughput by 12%.",
		Author: "contrib", HeadSHA: sha, BaseRef: "main",
	}}}
	runID, err := e.st.StartWorkflowRun(store.WorkflowRun{
		WorkspaceID: ws.ID, Kind: workflow.PR, EventNode: "ev1", Item: 77, HeadSHA: sha, Graph: string(raw(g)),
	}, []string{"ev1", "ext1", "mq1"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := e.ui.runState(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	e.ui.launch(rs)

	// Wait until External Review opens the review job and pauses in waiting state.
	waitFor(t, "external review job open", func() bool {
		jobs, _ := e.st.ListReviewJobs(ws.ID, "open", 10)
		return len(jobs) == 1 && jobs[0].ItemNumber == 77
	})

	// 4. Reviewer lists, claims (getting self-contained packet), heartbeats, and submits via MCP.
	ljErr, ljRes, ljRaw := mcpToolCall(t, e.srv, revTok, "list_review_jobs", map[string]any{})
	if ljErr || ljRes["count"].(float64) != 1 {
		t.Fatalf("list_review_jobs: err=%v res=%v raw=%s", ljErr, ljRes, ljRaw)
	}
	clErr, clRes, clRaw := mcpToolCall(t, e.srv, revTok, "claim_review_job", map[string]any{})
	if clErr || clRes["claimed"] != true {
		t.Fatalf("claim_review_job: err=%v res=%v raw=%s", clErr, clRes, clRaw)
	}
	jobID := int64(clRes["job_id"].(float64))
	if !strings.Contains(clRes["instruction"].(string), "Optimize FP8 decode") ||
		!strings.Contains(clRes["charter"].(string), "fast and deterministic") ||
		clRes["agreed_model"] != "claude-opus-5.5" ||
		clRes["reviewer_discord"] != "alice_dc" {
		t.Fatalf("unexpected claimed review packet: %+v", clRes)
	}
	hbErr, _, hbRaw := mcpToolCall(t, e.srv, revTok, "heartbeat_review_job", map[string]any{"job_id": jobID, "extend_minutes": 25})
	if hbErr {
		t.Fatalf("heartbeat_review_job: %s", hbRaw)
	}
	subErr, subRes, subRaw := mcpToolCall(t, e.srv, revTok, "submit_review_job", map[string]any{
		"job_id":  jobID,
		"summary": "### Recommendation: Ready To Merge\n\nClean FP8 kernel optimization.",
		"report":  "### Recommendation: Ready To Merge\n\nVerified alignment and bounds in `kernels/fp8.cu`.\n\n- **Blockers:** 0 · **Should fix:** 0 · **Nits:** 0",
		"model":   "claude-opus-5.5",
	})
	if subErr || subRes["submitted"] != true {
		t.Fatalf("submit_review_job: err=%v res=%v raw=%s", subErr, subRes, subRaw)
	}

	// 5. Paused workflow resumes automatically and publishes to Merge Queue with agreed model attribution!
	waitFor(t, "workflow run done after external review", func() bool {
		r, err := e.st.WorkflowRun(runID)
		return err == nil && r.Status == "done"
	})
	qs, err := e.st.GetPRQueueState(ws.ID, 77)
	if err != nil {
		t.Fatalf("GetPRQueueState: %v", err)
	}
	if qs.Model != "claude-opus-5.5" || !strings.Contains(qs.ReviewReport, "Verified alignment and bounds") {
		t.Fatalf("expected pr_queue_state populated from external review; got %+v", qs)
	}
	c, err := e.st.CaseByNumber(ws.ID, 77)
	if err != nil {
		t.Fatal(err)
	}
	vals, _ := e.st.CaseValues(c.UUID)
	if vals["frontier_external_review.reviewer"] != "alice_dc" || vals["frontier_external_review.model"] != "claude-opus-5.5" {
		t.Fatalf("expected case tags frontier_external_review.reviewer & frontier_external_review.model; got %+v", vals)
	}

	// 6. Multi-repo reviewer token (workspace_id=0) claims jobs across all workspaces the issuer
	//    has access to (o/r and o/r2), while remaining strictly blocked from o/secret!
	ws2, err := e.st.CreateWorkspace("o/r2", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	wsSecret, err := e.st.CreateWorkspace("o/secret", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetMembers(ws2.ID, []int64{bob.ID}, derek); err != nil {
		t.Fatal(err)
	}
	_, multiTok, err := e.st.CreateReviewerAPIToken(bob, "", 0, "multi_dc", "gemini-4-neon", 30)
	if err != nil {
		t.Fatal(err)
	}
	// Seed 1 open job in ws2 (accessible to bob) and 1 in wsSecret (NOT accessible to bob).
	r2, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: ws2.ID, Kind: workflow.PR, EventNode: "ev1", Item: 9, HeadSHA: sha, Graph: `{}`}, []string{"ev1", "ext1"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := e.st.OpenReviewJob(store.ReviewJob{WorkspaceID: ws2.ID, RunID: r2, NodeID: "ext1", ItemKind: "pr", ItemNumber: 9, HeadSHA: sha, Title: "PR in repo 2", Instruction: "Review repo 2", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	rSec, err := e.st.StartWorkflowRun(store.WorkflowRun{WorkspaceID: wsSecret.ID, Kind: workflow.PR, EventNode: "ev1", Item: 1, HeadSHA: sha, Graph: `{}`}, []string{"ev1", "ext1"}, derek)
	if err != nil {
		t.Fatal(err)
	}
	jSec, err := e.st.OpenReviewJob(store.ReviewJob{WorkspaceID: wsSecret.ID, RunID: rSec, NodeID: "ext1", ItemKind: "pr", ItemNumber: 1, HeadSHA: sha, Title: "Secret PR", Instruction: "Secret", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	mlErr, mlRes, mlRaw := mcpToolCall(t, e.srv, multiTok, "list_review_jobs", map[string]any{})
	if mlErr || mlRes["count"].(float64) != 1 {
		t.Fatalf("multi-repo list_review_jobs should see only ws2 job (not wsSecret): err=%v res=%v raw=%s", mlErr, mlRes, mlRaw)
	}
	secErr, _, _ := mcpToolCall(t, e.srv, multiTok, "claim_review_job", map[string]any{"job_id": jSec.ID})
	if !secErr {
		t.Fatalf("multi-repo reviewer token must NOT claim job from unauthorized workspace o/secret!")
	}
	mcErr, mcRes, mcRaw := mcpToolCall(t, e.srv, multiTok, "claim_review_job", map[string]any{})
	if mcErr || mcRes["claimed"] != true || int64(mcRes["job_id"].(float64)) != j2.ID || mcRes["workspace"] != "o/r2" {
		t.Fatalf("multi-repo claim_review_job failed: err=%v res=%v raw=%s", mcErr, mcRes, mcRaw)
	}

	// 7. Reporting exhausted/cooldown blocks NEW claims without cancelling healthy sibling slots'
	//    in-flight claims; explicit release_review_job(job_id, claim_id) releases only that slot's job.
	claimID2, _ := mcRes["claim_id"].(string)
	if claimID2 == "" {
		t.Fatalf("claim_review_job must return non-empty claim_id; got %+v", mcRes)
	}
	resetAt := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Second)
	exErr, _, exRaw := mcpToolCall(t, e.srv, multiTok, "report_worker_status", map[string]any{
		"state":          "exhausted",
		"short_pct":      0,
		"short_reset_at": resetAt.Format(time.RFC3339),
		"weekly_pct":     50,
		"note":           "5-hour limit reached",
	})
	if exErr {
		t.Fatalf("report_worker_status(exhausted): %s", exRaw)
	}
	// Sibling slot's active claim j2 must STILL be claimed (not cancelled by cooldown report!).
	j2Still, err := e.st.ReviewJobByID(j2.ID)
	if err != nil || j2Still.Status != "claimed" {
		t.Fatalf("exhausted status must NOT cancel sibling slot's claimed job j2; got %+v err=%v", j2Still, err)
	}
	// Release j2 explicitly using its exact (job_id, claim_id).
	relErr, _, relRaw := mcpToolCall(t, e.srv, multiTok, "release_review_job", map[string]any{
		"job_id": j2.ID, "claim_id": claimID2,
	})
	if relErr {
		t.Fatalf("release_review_job(j2, claim_id): %s", relRaw)
	}
	j2After, err := e.st.ReviewJobByID(j2.ID)
	if err != nil || j2After.Status != "open" {
		t.Fatalf("expected j2 returned to open after explicit release, got %+v err=%v", j2After, err)
	}
	// Exhausted token MUST be refused if it tries to claim work before reset.
	blkErr, _, blkRaw := mcpToolCall(t, e.srv, multiTok, "claim_review_job", map[string]any{})
	if !blkErr || !strings.Contains(blkRaw, "exhausted") {
		t.Fatalf("exhausted token must be refused claim_review_job: err=%v raw=%s", blkErr, blkRaw)
	}
	// Record MCP clientInfo via initialize and verify /merge-ready & /account display it alongside Exhausted.
	_, initResp := mcpCall(t, e.srv, multiTok, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"clientInfo":      map[string]any{"name": "antigravity-cli", "version": "1.5.25"},
	})
	if initResp.Error != nil {
		t.Fatalf("initialize with clientInfo: %+v", initResp.Error)
	}
	_, mrHTML := cb.get("/merge-ready")
	for _, want := range []string{"Frontier Reviewers", "Exhausted", "gemini-4-neon", "@multi_dc", "antigravity-cli/1.5.25", "resets "} {
		if !strings.Contains(mrHTML, want) {
			t.Fatalf("GET /merge-ready missing reviewer status %q", want)
		}
	}
	_, accHTML := cb.get("/account")
	if !strings.Contains(accHTML, "Exhausted") || !strings.Contains(accHTML, "50% (wk)") || !strings.Contains(accHTML, "antigravity-cli/1.5.25") {
		t.Fatalf("GET /account missing exhausted quota or clientInfo status")
	}
	// Reporting ready with verified healthy quota (>5%) clears the block so the worker can claim again.
	rdErr, _, rdRaw := mcpToolCall(t, e.srv, multiTok, "report_worker_status", map[string]any{
		"state":      "ready",
		"short_pct":  50,
		"weekly_pct": 80,
	})
	if rdErr {
		t.Fatalf("report_worker_status(ready): %s", rdRaw)
	}
	reErr, reRes, reRaw := mcpToolCall(t, e.srv, multiTok, "claim_review_job", map[string]any{})
	if reErr || reRes["claimed"] != true {
		t.Fatalf("ready token should be able to claim again: err=%v res=%v raw=%s", reErr, reRes, reRaw)
	}

	// 8. Public /contribute landing hub: uninvited visits require a Join Link (no repo list or token form); invited visits unlock self-service token generation + maintainer approval!
	if _, err := e.st.SaveWorkflow(ws2.ID, workflow.PR, 0, string(raw(g)), derek); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetWorkflowLive(ws2.ID, workflow.PR, true, derek); err != nil {
		t.Fatal(err)
	}
	anon := e.browser()
	// Uninvited GET /contribute shows Join Link Required (no repo list, no token form).
	pubCode, pubHTML := anon.get("/contribute")
	if pubCode != http.StatusOK || !strings.Contains(pubHTML, "Join Link Required") || strings.Contains(pubHTML, "Generate Pending Reviewer Token") || strings.Contains(pubHTML, ws.Name) {
		t.Fatalf("uninvited GET /contribute should show Join Link Required without exposing repos/form: code=%d", pubCode)
	}
	// Uninvited POST /contribute must be refused with 403 Forbidden.
	if uninvCode, _, _ := anon.post("/contribute", url.Values{
		"reviewer_discord": {"outsider_dc"},
		"reviewer_model":   {"gemini-4-neon"},
		"workspace_ids":    {fmt.Sprint(ws.ID)},
	}); uninvCode != http.StatusForbidden {
		t.Fatalf("uninvited POST /contribute: want 403, got %d", uninvCode)
	}

	// Create a valid Join Link covering ws + ws2.
	inv, err := e.st.CreateContributeInvite(derek, "Community", []int64{ws.ID, ws2.ID})
	if err != nil {
		t.Fatal(err)
	}
	gCode, gHTML := anon.get("/contribute?invite=" + inv.Slug)
	if gCode != http.StatusOK || !strings.Contains(gHTML, "gemini-4-neon") || !strings.Contains(gHTML, "gpt-6.2-astra") || !strings.Contains(gHTML, "gpt-6.0-astra") {
		t.Fatalf("invited GET /contribute missing expected dropdown models: code=%d", gCode)
	}
	if !strings.Contains(gHTML, "/contribute/hardware?invite="+inv.Slug) || !strings.Contains(gHTML, "/contribute/inference?invite="+inv.Slug) {
		t.Fatalf("invited GET /contribute missing scoped cross-links to hardware/inference pages")
	}
	if hwCode, hwHTML := anon.get("/contribute/hardware?invite=" + inv.Slug); hwCode != http.StatusOK || !strings.Contains(hwHTML, "Generate Pending Connector Token") || !strings.Contains(hwHTML, "/contribute/inference?invite="+inv.Slug) {
		t.Fatalf("invited GET /contribute/hardware failed: code=%d", hwCode)
	}
	if infCode, infHTML := anon.get("/contribute/inference?invite=" + inv.Slug); infCode != http.StatusOK || !strings.Contains(infHTML, "OpenAI-compatible") || !strings.Contains(infHTML, "/contribute/hardware?invite="+inv.Slug) {
		t.Fatalf("invited GET /contribute/inference failed: code=%d", infCode)
	}
	// Reject unlisted model on invited /contribute.
	badCode, _, _ := anon.post("/contribute?invite="+inv.Slug, url.Values{
		"invite":           {inv.Slug},
		"reviewer_discord": {"outsider_dc"},
		"reviewer_model":   {"cheap-local-7b"},
		"workspace_ids":    {fmt.Sprint(ws.ID)},
	})
	if badCode != http.StatusBadRequest {
		t.Fatalf("POST /contribute with disallowed model: want 400, got %d", badCode)
	}
	// Valid invited request generates an inert pending token (requires explicit repo selection).
	okCode, _, okHTML := anon.post("/contribute?invite="+inv.Slug, url.Values{
		"invite":           {inv.Slug},
		"reviewer_discord": {"community_dev"},
		"reviewer_model":   {"gpt-6.2-astra"},
		"workspace_ids":    {fmt.Sprint(ws.ID), fmt.Sprint(ws2.ID)},
		"credit_public":    {"on"},
		"note":             {"Running codex on my workstation"},
	})
	if okCode != http.StatusOK || !strings.Contains(okHTML, "Pending maintainer approval") {
		t.Fatalf("POST /contribute failed: code=%d", okCode)
	}
	// Extract the raw ab_... token from the HTML and verify /mcp refuses it with pending message.
	idx := strings.Index(okHTML, `id="tok-val" class="code">ab_`)
	if idx < 0 {
		t.Fatalf("POST /contribute did not render raw ab_ token")
	}
	rest := okHTML[idx+len(`id="tok-val" class="code">`):]
	pendingTok := rest[:strings.Index(rest, "</pre>")]
	pStatus, pResp := mcpCall(t, e.srv, pendingTok, "tools/list", nil)
	if pStatus != http.StatusForbidden || pResp.Error == nil || !strings.Contains(pResp.Error.Message, "pending maintainer approval") {
		t.Fatalf("pending token must be refused with pending message: status=%d resp=%+v", pStatus, pResp)
	}
	// Workspace member bob approves the request for explicit multi-repo subset (ws + ws2) -> token immediately works!
	reqs, err := e.st.PendingReviewerRequests([]int64{ws.ID, ws2.ID}, false)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("expected 1 pending reviewer request, got %+v err=%v", reqs, err)
	}
	appCode, appLoc, _ := cb.post(fmt.Sprintf("/account/reviewer-requests/%d/approve", reqs[0].ID), url.Values{
		"csrf":          {cb.csrf()},
		"workspace_ids": {fmt.Sprint(ws.ID), fmt.Sprint(ws2.ID)},
		"ttl_days":      {"90"},
	})
	if appCode != http.StatusSeeOther || !strings.Contains(appLoc, "approved=1") {
		t.Fatalf("POST approve reviewer request: code=%d loc=%q", appCode, appLoc)
	}
	aStatus, aResp := mcpCall(t, e.srv, pendingTok, "tools/list", nil)
	if aStatus != http.StatusOK || aResp.Error != nil {
		t.Fatalf("approved contributor token should work immediately on /mcp: status=%d resp=%+v", aStatus, aResp)
	}
	// Multi-select allowlist must allow ws2 and reject wsSecret.
	if tokRec, _, terr := e.st.AuthenticateAPIToken(pendingTok); terr != nil || !tokRec.AllowsWorkspace(ws.ID) || !tokRec.AllowsWorkspace(ws2.ID) || tokRec.AllowsWorkspace(wsSecret.ID) {
		t.Fatalf("expected multi-select workspace allowlist [ws, ws2], got tok=%+v err=%v", tokRec, terr)
	}
}

func TestMCPAgentAnyMachineSetting(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "flare-autobot", "tok-good")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.st.CreateProvider(store.ProviderEdit{
		Name: "MockLLM", Kind: store.KindOpenAI, Endpoint: "http://127.0.0.1:1", Key: "k",
	}, derek)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderModels(p.ID, []string{"m"})
	_ = e.st.LendProvider(p, []int64{ws.ID}, derek)

	_, rawTok, err := e.st.CreateAPIToken(derek, "mcp-any-machine", store.TokenScopeDraft, ws.ID, 7)
	if err != nil {
		t.Fatal(err)
	}
	isErr, _, txt := mcpToolCall(t, e.srv, rawTok, "edit_workflow", map[string]any{
		"workspace": ws.Name,
		"kind":      "testing",
		"ops": []map[string]any{
			{"op": "set_defaults", "agent": fmt.Sprintf("%d:m", p.ID)},
			{"op": "add_node", "node_id": "treq1", "type": "test_requested", "name": "Test Requested"},
			{"op": "add_node", "node_id": "teng1", "type": "agent", "name": "Test Engineer", "settings": map[string]any{
				"persona":     "custom",
				"any_machine": true,
				"instruction": "Test PR #{pr:number}: {run:question}",
				"goal":        "Verdict report.",
			}},
			{"op": "add_link", "from": "treq1", "out": "out", "to": "teng1", "in": "in"},
		},
	})
	if isErr {
		t.Fatalf("edit_workflow with any_machine failed: %s", txt)
	}
	isErr, nodeRes, nodeTxt := mcpToolCall(t, e.srv, rawTok, "get_node", map[string]any{
		"workspace": ws.Name,
		"kind":      "testing",
		"node_id":   "teng1",
	})
	if isErr {
		t.Fatalf("get_node failed: %s", nodeTxt)
	}
	settings, _ := nodeRes["settings"].(map[string]any)
	if settings["any_machine"] != true {
		t.Fatalf("expected get_node to return any_machine=true; got %+v", settings)
	}
}
