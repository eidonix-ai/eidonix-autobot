package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// superReviewTrigger is stored in workflow_runs.trigger_data for a run launched from a one-time
// GitHub review escalation link (/r/{token}).
type superReviewTrigger struct {
	SuperReviewOf int64  `json:"super_review_of,omitempty"`
	NodeID        string `json:"node_id,omitempty"`
	Model         string `json:"model,omitempty"`
}

func isSuperReviewRun(triggerData string) bool {
	if strings.TrimSpace(triggerData) == "" {
		return false
	}
	var t superReviewTrigger
	return json.Unmarshal([]byte(triggerData), &t) == nil && t.SuperReviewOf != 0
}

// runTriggerTag maps a workflow run's event node and trigger metadata to a stable {run:trigger}
// string ("first_ready", "activity", "backlog", "draft", "super_review", etc.) for Condition routing.
func runTriggerTag(g workflow.Graph, run *store.WorkflowRun) string {
	if isSuperReviewRun(run.TriggerData) {
		return "super_review"
	}
	for _, n := range g.Nodes {
		if n.ID == run.EventNode {
			switch n.Type {
			case "pr_ready":
				return "first_ready"
			case "pr_activity":
				return "activity"
			case "pr_backlog":
				return "backlog"
			case "pr_draft":
				return "draft"
			default:
				return n.Type
			}
		}
	}
	return ""
}

// findEscalationNode walks incoming links backwards from postNodeID through junctions and no-tool
// formatters to find the nearest upstream agent node eligible for Super Agent escalation.
// It returns ("", false) if the run is dry, non-PR, already escalated, lacks a configured Super Agent
// default, or if the upstream agent already ran as Super Agent.
func (s *Server) findEscalationNode(rs *runState, postNodeID string) (string, bool) {
	if rs == nil || rs.run == nil || rs.run.DryRun || rs.run.Kind != workflow.PR || rs.run.Item == 0 {
		return "", false
	}
	if isSuperReviewRun(rs.run.TriggerData) || !rs.g.Defaults.Super.Set() {
		return "", false
	}
	steps, err := s.st.WorkflowSteps(rs.run.ID)
	if err != nil {
		return "", false
	}
	byID := map[string]workflow.Node{}
	for _, n := range rs.g.Nodes {
		byID[n.ID] = n
	}
	incoming := map[string][]string{}
	for _, lk := range rs.g.Links {
		incoming[lk.To] = append(incoming[lk.To], lk.From)
	}
	visited := map[string]bool{postNodeID: true}
	queue := append([]string(nil), incoming[postNodeID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		// Only follow the branch that actually executed in this run (handles Condition -> Junction splits).
		if st, ok := steps[cur]; !ok || st.Status != "done" {
			continue
		}
		n, ok := byID[cur]
		if !ok {
			continue
		}
		if n.Type == workflow.Agent {
			a, err := s.agentSettings(n, rs.run.Kind)
			if err != nil {
				continue
			}
			// Skip no-tool formatters (e.g. Post summary) and keep walking upstream to Final review.
			if a.NoTools {
				queue = append(queue, incoming[cur]...)
				continue
			}
			if a.ModelTier == "super" {
				return "", false
			}
			return n.ID, true
		}
		if n.Type == workflow.Junction {
			queue = append(queue, incoming[cur]...)
		}
	}
	return "", false
}

// fillSuperReviewTags lazily mints a one-time escalation token when a Post block's template
// references {run:super_review_url} or {run:super_review_callout}. On Super Agent runs, dry runs,
// or runs without a Super Agent default, both tags render empty so the same Post template works
// identically for local and frontier reviews.
func (s *Server) fillSuperReviewTags(rs *runState, n workflow.Node, msg string, values map[string]string) {
	wantsURL := strings.Contains(msg, "{run:super_review_url}")
	wantsCallout := strings.Contains(msg, "{run:super_review_callout}")
	if !wantsURL && !wantsCallout {
		return
	}
	values["run:super_review_url"] = ""
	values["run:super_review_callout"] = ""
	targetNode, ok := s.findEscalationNode(rs, n.ID)
	if !ok {
		return
	}
	base := strings.TrimRight(s.siteAddress(), "/")
	if base == "" {
		return
	}
	headSHA := ""
	if rs.it != nil && rs.it.pr != nil {
		headSHA = rs.it.pr.HeadSHA
	}
	tok, err := s.st.CreateSuperReviewToken(rs.ws.ID, rs.run.ID, rs.run.Item, headSHA, targetNode)
	if err != nil {
		log.Printf("workflow run %d: minting super review token: %v", rs.run.ID, err)
		return
	}
	url := base + "/r/" + tok
	values["run:super_review_url"] = url
	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	onCommit := ""
	if short != "" {
		onCommit = " on `" + short + "`"
	}
	values["run:super_review_callout"] = fmt.Sprintf(
		"> **Want a frontier second opinion?** If these findings look noisy, [request a one-time SuperAgent Review](%s)%s (~3–4 min; re-adjudicates existing findings without re-running discovery).",
		url, onCommit,
	)
}

var (
	superNonceOnce sync.Once
	superNonceKey  []byte
)

func (s *Server) superReviewNonceKey() []byte {
	superNonceOnce.Do(func() {
		superNonceKey = make([]byte, 32)
		_, _ = rand.Read(superNonceKey)
	})
	return superNonceKey
}

func (s *Server) makeSuperReviewNonce(token string, now time.Time) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, s.superReviewNonceKey())
	mac.Write([]byte(token + "|" + ts))
	return ts + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) checkSuperReviewNonce(token, nonce string, now time.Time) bool {
	tsStr, sigHex, ok := strings.Cut(nonce, ".")
	if !ok {
		return false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return false
	}
	age := now.Unix() - ts
	if age < -60 || age > 3600 { // valid for 1 hour from GET confirmation page load
		return false
	}
	mac := hmac.New(sha256.New, s.superReviewNonceKey())
	mac.Write([]byte(token + "|" + tsStr))
	want := mac.Sum(nil)
	got, err := hex.DecodeString(sigHex)
	return err == nil && hmac.Equal(got, want)
}

type superModelOption struct {
	Value    string
	Label    string
	Selected bool
}

func (s *Server) superReviewModels(wsID int64, def workflow.ModelRef) []superModelOption {
	avail, err := s.st.AvailableModels(wsID)
	if err != nil {
		return nil
	}
	var out []superModelOption
	defVal := modelValue(def)
	for _, m := range avail {
		if !m.Text {
			continue
		}
		ref := workflow.ModelRef{Provider: m.ProviderID, Model: m.Model}
		val := modelValue(ref)
		lbl := m.Model
		if m.ProviderName != "" {
			lbl += " · " + m.ProviderName
		}
		sel := val == defVal
		if sel {
			lbl += " (Super Agent)"
		}
		out = append(out, superModelOption{Value: val, Label: lbl, Selected: sel})
	}
	return out
}

func (s *Server) renderSuperReview(w http.ResponseWriter, status int, data map[string]any) {
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Cache-Control", "no-store")
	t, ok := s.pages["super_review.html"]
	if !ok {
		http.Error(w, "missing template", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "super_review", data); err != nil {
		log.Printf("super_review template: %v", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// superReviewPage serves GET /r/{token}: crawler-safe confirmation page that never starts a run.
func (s *Server) superReviewPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	tok, err := s.st.SuperReviewToken(token)
	if errors.Is(err, store.ErrNotFound) {
		s.renderSuperReview(w, http.StatusNotFound, map[string]any{
			"Title":   "Invalid link",
			"Heading": "Review link not found",
			"State":   "invalid",
		})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	ws, err := s.st.WorkspaceByID(tok.WorkspaceID)
	if err != nil {
		s.fail(w, err)
		return
	}
	short := tok.HeadSHA
	if len(short) > 7 {
		short = short[:7]
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, tok.Item)
	data := map[string]any{
		"Title":    fmt.Sprintf("SuperAgent Review · PR #%d", tok.Item),
		"Heading":  fmt.Sprintf("Request SuperAgent Review · PR #%d", tok.Item),
		"Repo":     ws.Name,
		"Item":     tok.Item,
		"ShortSHA": short,
		"PRURL":    prURL,
		"Token":    tok.Token,
	}
	if !tok.UsedAt.IsZero() {
		data["State"] = "used"
		s.renderSuperReview(w, http.StatusOK, data)
		return
	}
	// Resolve default Super Agent from the source run's graph.
	var def workflow.ModelRef
	if src, err := s.st.WorkflowRun(tok.SourceRun); err == nil {
		var g workflow.Graph
		if json.Unmarshal([]byte(src.Graph), &g) == nil {
			def = g.Defaults.Super
		}
	}
	data["State"] = "ready"
	data["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
	data["Models"] = s.superReviewModels(ws.ID, def)
	s.renderSuperReview(w, http.StatusOK, data)
}

// triggerSuperReview handles POST /r/{token}: validates the signed nonce, atomically claims the
// one-time token, and queues a fast re-adjudication starting directly at Final review with the
// chosen (or default Super Agent) model.
func (s *Server) triggerSuperReview(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	tok, err := s.st.SuperReviewToken(token)
	if errors.Is(err, store.ErrNotFound) {
		s.renderSuperReview(w, http.StatusNotFound, map[string]any{
			"Title":   "Invalid link",
			"Heading": "Review link not found",
			"State":   "invalid",
		})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	ws, err := s.st.WorkspaceByID(tok.WorkspaceID)
	if err != nil {
		s.fail(w, err)
		return
	}
	short := tok.HeadSHA
	if len(short) > 7 {
		short = short[:7]
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, tok.Item)
	baseData := map[string]any{
		"Title":    fmt.Sprintf("SuperAgent Review · PR #%d", tok.Item),
		"Heading":  fmt.Sprintf("SuperAgent Review · PR #%d", tok.Item),
		"Repo":     ws.Name,
		"Item":     tok.Item,
		"ShortSHA": short,
		"PRURL":    prURL,
		"Token":    tok.Token,
	}
	if !tok.UsedAt.IsZero() {
		baseData["State"] = "used"
		s.renderSuperReview(w, http.StatusOK, baseData)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if !s.checkSuperReviewNonce(tok.Token, r.PostForm.Get("nonce"), time.Now()) {
		baseData["State"] = "ready"
		baseData["Error"] = "Confirmation expired or invalid. Please click Run SuperAgent Review again."
		baseData["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
		var def workflow.ModelRef
		if src, serr := s.st.WorkflowRun(tok.SourceRun); serr == nil {
			var g workflow.Graph
			if json.Unmarshal([]byte(src.Graph), &g) == nil {
				def = g.Defaults.Super
			}
		}
		baseData["Models"] = s.superReviewModels(ws.ID, def)
		s.renderSuperReview(w, http.StatusBadRequest, baseData)
		return
	}

	src, err := s.st.WorkflowRun(tok.SourceRun)
	if err != nil {
		s.fail(w, err)
		return
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(src.Graph), &g); err != nil {
		s.fail(w, err)
		return
	}
	// Resolve chosen model: validate against workspace's available chat models, defaulting to Super Agent.
	chosen := g.Defaults.Super
	if rawModel := strings.TrimSpace(r.PostForm.Get("model")); rawModel != "" {
		ref := parseModel(rawModel)
		valid := false
		if avail, aerr := s.st.AvailableModels(ws.ID); aerr == nil {
			for _, m := range avail {
				if m.Text && m.ProviderID == ref.Provider && m.Model == ref.Model {
					valid = true
					break
				}
			}
		}
		if !valid {
			baseData["State"] = "ready"
			baseData["Error"] = "That model is not available for this workspace."
			baseData["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
			baseData["Models"] = s.superReviewModels(ws.ID, g.Defaults.Super)
			s.renderSuperReview(w, http.StatusBadRequest, baseData)
			return
		}
		chosen = ref
	}
	if !chosen.Set() {
		http.Error(w, "no Super Agent model configured", http.StatusBadRequest)
		return
	}

	claimed, err := s.st.ClaimSuperReviewToken(tok.Token)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !claimed {
		baseData["State"] = "used"
		s.renderSuperReview(w, http.StatusOK, baseData)
		return
	}

	newRunID, err := s.launchSuperReview(r.Context(), ws, src, g, tok.NodeID, chosen)
	if err != nil {
		_ = s.st.ResetSuperReviewToken(tok.Token)
		s.fail(w, err)
		return
	}
	_ = s.st.SetSuperReviewTokenRun(tok.Token, newRunID)
	baseData["State"] = "queued"
	baseData["ChosenModel"] = chosen.Model
	s.renderSuperReview(w, http.StatusOK, baseData)
}

// launchSuperReview clones sourceRun from targetNodeID with targetNodeID pinned to chosen (or Super
// Agent), preserves all upstream completed steps, and admits the cloned run through the workspace
// queue (respecting maintenance mode and concurrency slots).
func (s *Server) launchSuperReview(ctx context.Context, ws *store.Workspace, src *store.WorkflowRun, g workflow.Graph, targetNodeID string, chosen workflow.ModelRef) (int64, error) {
	srcSteps, err := s.st.WorkflowSteps(src.ID)
	if err != nil {
		return 0, err
	}
	// Pin targetNodeID's model in the cloned graph.
	patched := false
	for i := range g.Nodes {
		if g.Nodes[i].ID == targetNodeID && g.Nodes[i].Type == workflow.Agent {
			a, err := s.agentSettings(g.Nodes[i], src.Kind)
			if err != nil {
				return 0, err
			}
			a.Model = chosen
			a.ModelTier = "super"
			a.Rerun = "fresh" // relitigate cleanly instead of resuming the noisy prior model's thread
			raw, err := json.Marshal(a)
			if err != nil {
				return 0, err
			}
			g.Nodes[i].Settings = raw
			patched = true
			break
		}
	}
	if !patched {
		return 0, fmt.Errorf("escalation target node %q not found in workflow", targetNodeID)
	}
	rawGraph, err := json.Marshal(g)
	if err != nil {
		return 0, err
	}
	trigJSON, _ := json.Marshal(superReviewTrigger{
		SuperReviewOf: src.ID,
		NodeID:        targetNodeID,
		Model:         chosen.Model,
	})

	// Keep every upstream step outside ReachableFrom(targetNodeID) as already done/skipped with its
	// saved outputs; reset targetNodeID and everything downstream of it to pending.
	downstream := g.ReachableFrom(targetNodeID)
	steps := make(map[string]store.WorkflowStep, len(g.Nodes))
	for _, n := range g.Nodes {
		if downstream[n.ID] {
			steps[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "pending"}
			continue
		}
		if prev, ok := srcSteps[n.ID]; ok {
			steps[n.ID] = prev
		} else {
			steps[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "skipped"}
		}
	}

	p := slotPool{ws: ws.ID, discord: false}
	k := &s.slots
	k.mu.Lock()
	ahead, qerr := s.st.QueuedRunsFor(p.ws, p.discord)
	paused := s.st.MaintenanceMode(p.ws)
	free := !paused && qerr == nil && len(ahead) == 0 && !k.waiting(p) && k.used(p) < s.poolLimit(p)
	status := "running"
	if !free {
		status = "queued"
	}
	run := store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        src.Kind,
		EventNode:   src.EventNode,
		Item:        src.Item,
		HeadSHA:     src.HeadSHA,
		TriggerData: string(trigJSON),
		DryRun:      false,
		Graph:       string(rawGraph),
		Status:      status,
		Note:        fmt.Sprintf("SuperAgent re-review requested from run #%d using %s", src.ID, chosen.Model),
	}
	id, err := s.st.StartClonedWorkflowRun(run, steps)
	if err != nil {
		k.mu.Unlock()
		return 0, err
	}
	if free {
		k.take(id, p)
	}
	k.mu.Unlock()

	if free {
		go s.startQueued(id)
	}
	return id, nil
}
