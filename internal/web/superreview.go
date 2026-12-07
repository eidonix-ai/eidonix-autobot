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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// superReviewTrigger is stored in workflow_runs.trigger_data for a run launched from a PR Super
// Review escalation (either via GitHub summon or the authenticated /r/{token} page).
type superReviewTrigger struct {
	SuperReviewOf int64  `json:"super_review_of,omitempty"`
	NodeID        string `json:"node_id,omitempty"`
	EscNodeID     string `json:"esc_node_id,omitempty"`
	Model         string `json:"model,omitempty"`
	RequestedBy   string `json:"requested_by,omitempty"`
	Steering      string `json:"steering,omitempty"`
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
			case workflow.PRConflict:
				return "conflict"
			case workflow.PRFollowUp:
				return "followup"
			case workflow.PROwnerDecision:
				return "owner_decision"
			case workflow.PRSuperReview:
				return "super_review"
			default:
				return n.Type
			}
		}
	}
	return ""
}

// findSuperReviewNode locates an explicit PR Super Review event block on the canvas whose outgoing
// links reach targetNodeID. Escalation is strictly opt-in via a visible canvas block: if no such
// linked block exists, returns ok=false.
func findSuperReviewNode(g workflow.Graph, targetNodeID string) (workflow.Node, workflow.EventSettings, bool) {
	for _, n := range g.Nodes {
		if n.Type != workflow.PRSuperReview {
			continue
		}
		if g.ReachableFrom(n.ID)[targetNodeID] {
			ev, err := workflow.EventSettingsOf(n)
			if err != nil {
				continue
			}
			return n, ev, true
		}
	}
	return workflow.Node{}, workflow.EventSettings{}, false
}

// effectiveModelOverride walks backwards from targetID along links that fired ("done" on the
// link's output port) in this run to see whether an upstream Model Override block applies to
// targetID. A "next"-scoped override stops applying once the path crosses a completed non-NoTools
// Agent block; a "downstream"-scoped override propagates through all downstream Agent blocks.
func (s *Server) effectiveModelOverride(rs *runState, steps map[string]store.WorkflowStep, targetID string) (workflow.ModelRef, string, bool) {
	if rs == nil {
		return workflow.ModelRef{}, "", false
	}
	byID := map[string]workflow.Node{}
	for _, n := range rs.g.Nodes {
		byID[n.ID] = n
	}
	incoming := map[string][]workflow.Link{}
	for _, lk := range rs.g.Links {
		incoming[lk.To] = append(incoming[lk.To], lk)
	}
	type visitKey struct {
		id           string
		crossedAgent bool
	}
	type item struct {
		id           string
		crossedAgent bool
	}
	seen := map[visitKey]bool{{id: targetID}: true}
	queue := []item{{id: targetID, crossedAgent: false}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, lk := range incoming[cur.id] {
			src, ok := steps[lk.From]
			if !ok || src.Status != "done" || src.Port != lk.Out {
				continue
			}
			n, ok := byID[lk.From]
			if !ok {
				continue
			}
			if n.Type == workflow.ModelOverride {
				mo, err := workflow.SettingsOf(n, workflow.DefaultModelOverride())
				if err != nil {
					continue
				}
				if cur.crossedAgent && mo.EffectiveScope() != "downstream" {
					continue
				}
				if ref := mo.ResolveModel(rs.g.Defaults); ref.Set() {
					return ref, mo.ModelTier, true
				}
				continue
			}
			nextCrossed := cur.crossedAgent
			if n.Type == workflow.Agent {
				if a, err := s.agentSettings(n, rs.run.Kind); err == nil && !a.EffectiveNoTools() {
					nextCrossed = true
				}
			}
			vk := visitKey{id: n.ID, crossedAgent: nextCrossed}
			if !seen[vk] {
				seen[vk] = true
				queue = append(queue, item{id: n.ID, crossedAgent: nextCrossed})
			}
		}
	}
	return workflow.ModelRef{}, "", false
}

// findEscalationTarget walks incoming links backwards from postNodeID through junctions and no-tool
// formatters to find the nearest upstream review agent node that is explicitly linked from a
// PR Super Review block on the canvas and has an effective override model configured.
func (s *Server) findEscalationTarget(rs *runState, postNodeID string) (workflow.Node, workflow.EventSettings, string, workflow.ModelRef, bool) {
	if rs == nil || rs.run == nil || rs.run.DryRun || rs.run.Kind != workflow.PR || rs.run.Item == 0 {
		return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
	}
	if isSuperReviewRun(rs.run.TriggerData) {
		return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
	}
	steps, err := s.st.WorkflowSteps(rs.run.ID)
	if err != nil {
		return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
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
				return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
			}
			escNode, ev, linked := findSuperReviewNode(rs.g, n.ID)
			if !linked {
				return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
			}
			def := ev.EffectiveSuperModel(rs.g.Defaults)
			if !def.Set() && len(ev.AllowedModels) > 0 {
				def = ev.AllowedModels[0]
			}
			if !def.Set() {
				return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
			}
			// If this review node already executed under a Super Model Override block (e.g. Merge
			// Risk Decision routed medium/high risk through Model Override: Super), suppress escalation.
			if overRef, overTier, overridden := s.effectiveModelOverride(rs, steps, n.ID); overridden && (overTier == "super" || overRef == def) {
				return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
			}
			return escNode, ev, n.ID, def, true
		}
		if n.Type == workflow.Junction || n.Type == workflow.ModelOverride {
			queue = append(queue, incoming[cur]...)
		}
	}
	return workflow.Node{}, workflow.EventSettings{}, "", workflow.ModelRef{}, false
}

// fillSuperReviewTags lazily mints a one-time escalation token when a Post block's template
// references {run:super_review_url} or {run:super_review_callout} AND an explicit PR Super Review
// block on the canvas links to the upstream review node. On Super Agent runs, dry runs, or canvases
// without a linked PR Super Review block, both tags render empty.
func (s *Server) fillSuperReviewTags(rs *runState, n workflow.Node, msg string, values map[string]string) {
	wantsURL := strings.Contains(msg, "{run:super_review_url}")
	wantsCallout := strings.Contains(msg, "{run:super_review_callout}")
	if !wantsURL && !wantsCallout {
		return
	}
	values["run:super_review_url"] = ""
	values["run:super_review_callout"] = ""
	if job := s.upstreamExternalReviewJob(rs, n.ID); job != nil {
		return
	}
	_, ev, targetNode, _, ok := s.findEscalationTarget(rs, n.ID)
	if !ok {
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
	if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
		values["run:super_review_url"] = base + "/r/" + tok
	}
	who := ev.SuperAudienceLabel()
	if who == "" {
		return // GitHub comment triggering disabled (Autobot-authenticated /r/{token} only)
	}
	botLogin := ""
	if id, _ := s.identity(rs.ws); id != nil {
		botLogin = id.Login
	}
	handle := workflow.SuperSummonHandle(ev.SummonPhrase, botLogin)
	if handle == "" {
		return
	}
	whoCap := strings.ToUpper(who[:1]) + who[1:]
	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	onCommit := ""
	if short != "" {
		onCommit = " on `" + short + "`"
	}
	values["run:super_review_callout"] = fmt.Sprintf(
		"> **Want a frontier second opinion?** %s can comment `%s super` (or `%s:super`) to run a one-time SuperAgent Review%s (~3–4 min; re-adjudicates existing findings without re-running discovery).",
		whoCap, handle, handle, onCommit,
	)
}

// upstreamExternalReviewJob walks executed incoming links from nodeID (passing through Junctions,
// ModelOverrides, and no-tool formatters) and returns the completed External Review job that
// directly fed this branch, or nil if this branch was handled by an Agent instead.
func (s *Server) upstreamExternalReviewJob(rs *runState, nodeID string) *store.ReviewJob {
	if rs == nil || rs.run == nil {
		return nil
	}
	steps, err := s.st.WorkflowSteps(rs.run.ID)
	if err != nil {
		return nil
	}
	byID := map[string]workflow.Node{}
	for _, node := range rs.g.Nodes {
		byID[node.ID] = node
	}
	incoming := map[string][]string{}
	for _, lk := range rs.g.Links {
		src, ok := steps[lk.From]
		if !ok || src.Status != "done" || src.Port != lk.Out {
			continue
		}
		incoming[lk.To] = append(incoming[lk.To], lk.From)
	}
	visited := map[string]bool{}
	queue := append([]string(nil), incoming[nodeID]...)
	for len(queue) > 0 {
		curID := queue[0]
		queue = queue[1:]
		if visited[curID] {
			continue
		}
		visited[curID] = true
		cur, ok := byID[curID]
		if !ok {
			continue
		}
		switch cur.Type {
		case workflow.ExternalReview:
			if job, jerr := s.st.ReviewJobFor(rs.run.ID, cur.ID); jerr == nil && job != nil && job.Status == "completed" {
				return job
			}
		case workflow.Agent:
			if a, aerr := s.agentSettings(cur, rs.run.Kind); aerr == nil && a.EffectiveNoTools() {
				queue = append(queue, incoming[curID]...)
			}
			// Stop at a real adjudicating Agent so an earlier unrelated external review is never attributed.
		case workflow.Junction, workflow.ModelOverride:
			queue = append(queue, incoming[curID]...)
		}
	}
	return nil
}

// shieldsEscape escapes a label/message segment for shields.io static badge URLs:
// '-' -> '--', '_' -> '__', ' ' -> '_', followed by URL path escaping.
func shieldsEscape(s string) string {
	s = strings.ReplaceAll(s, "-", "--")
	s = strings.ReplaceAll(s, "_", "__")
	s = strings.ReplaceAll(s, " ", "_")
	return url.PathEscape(s)
}

// fillReviewCreditTag populates {run:review_credit} for a Post block by tracing upstream to the
// adjudicating review Agent that actually ran on this branch:
//   - Frontier / Super Agent review -> green flat-square shields.io badge naming the model
//   - Standard review               -> muted <sub>Reviewed by `model`</sub> footnote
func (s *Server) fillReviewCreditTag(rs *runState, n workflow.Node, msg string, values map[string]string) {
	if !strings.Contains(msg, "{run:review_credit}") {
		return
	}
	values["run:review_credit"] = ""
	if rs == nil || rs.run == nil {
		return
	}
	steps, err := s.st.WorkflowSteps(rs.run.ID)
	if err != nil {
		return
	}
	byID := map[string]workflow.Node{}
	superModel := rs.g.Defaults.Super.Model
	for _, node := range rs.g.Nodes {
		byID[node.ID] = node
		if superModel == "" && node.Type == workflow.PRSuperReview {
			if ev, eerr := workflow.EventSettingsOf(node); eerr == nil {
				if ref := ev.EffectiveSuperModel(rs.g.Defaults); ref.Set() {
					superModel = ref.Model
				}
			}
		}
	}
	incoming := map[string][]string{}
	for _, lk := range rs.g.Links {
		incoming[lk.To] = append(incoming[lk.To], lk.From)
	}
	visited := map[string]bool{n.ID: true}
	queue := append([]string(nil), incoming[n.ID]...)
	for len(queue) > 0 {
		curID := queue[0]
		queue = queue[1:]
		if visited[curID] {
			continue
		}
		visited[curID] = true
		st, ok := steps[curID]
		if !ok || st.Status != "done" {
			continue
		}
		cur, ok := byID[curID]
		if !ok {
			continue
		}
		if cur.Type == workflow.ExternalReview {
			if job, jerr := s.st.ReviewJobFor(rs.run.ID, cur.ID); jerr == nil && job != nil && job.Status == "completed" && strings.TrimSpace(job.SubmittedModel) != "" {
				model := strings.TrimSpace(job.SubmittedModel)
				badge := fmt.Sprintf(
					"![Frontier Review: %s](https://img.shields.io/badge/Frontier_Review-%s-16a34a?style=flat-square)",
					model, shieldsEscape(model),
				)
				if disc := strings.TrimSpace(job.SubmittedDiscord); disc != "" {
					badge += fmt.Sprintf(" <sub>(LIL Discord: %s)</sub>", strings.TrimPrefix(disc, "@"))
				} else {
					badge += " <sub>via community contributor</sub>"
				}
				values["run:review_credit"] = badge
				return
			}
		}
		if cur.Type == workflow.Agent {
			a, aerr := s.agentSettings(cur, rs.run.Kind)
			if aerr != nil {
				continue
			}
			// Walk past no-tool formatters (e.g. Post summary / Re-review summary) to the actual reviewer.
			if a.EffectiveNoTools() {
				queue = append(queue, incoming[curID]...)
				continue
			}
			model := ""
			if a.OutputTo != "" {
				model = strings.TrimSpace(values[a.OutputTo+".model"])
			}
			if model == "" && st.AgentRun > 0 {
				if ar, rerr := s.st.AgentRun(st.AgentRun); rerr == nil && ar != nil {
					model = strings.TrimSpace(ar.Model)
				}
			}
			if model == "" {
				return
			}
			isFrontier := isSuperReviewRun(rs.run.TriggerData) || a.ModelTier == "super"
			if !isFrontier {
				if overRef, overTier, overridden := s.effectiveModelOverride(rs, steps, cur.ID); overridden {
					if overTier == "super" || (superModel != "" && strings.EqualFold(overRef.Model, superModel)) {
						isFrontier = true
					}
				}
			}
			if !isFrontier && superModel != "" && strings.EqualFold(model, superModel) {
				isFrontier = true
			}
			if isFrontier {
				values["run:review_credit"] = fmt.Sprintf(
					"![Frontier Review: %s](https://img.shields.io/badge/Frontier_Review-%s-16a34a?style=flat-square)",
					model, shieldsEscape(model),
				)
			} else {
				values["run:review_credit"] = fmt.Sprintf("<sub>Reviewed by `%s`</sub>", model)
			}
			return
		}
		if cur.Type == workflow.Junction || cur.Type == workflow.ModelOverride {
			queue = append(queue, incoming[curID]...)
		}
	}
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
	Ref      workflow.ModelRef
}

// allowedSuperReviewModels resolves the models offered for a PR Super Review escalation from the
// canvas block's AllowedModels and default override model. When AllowedModels is empty, only the
// single effective default override model is allowed (preventing unrelated workspace models like
// decision/flash models from appearing in the dropdown).
func (s *Server) allowedSuperReviewModels(wsID int64, g workflow.Graph, ev workflow.EventSettings) ([]superModelOption, map[workflow.ModelRef]bool, workflow.ModelRef) {
	def := ev.EffectiveSuperModel(g.Defaults)
	avail, err := s.st.AvailableModels(wsID)
	if err != nil {
		return nil, nil, def
	}
	want := map[workflow.ModelRef]bool{}
	if len(ev.AllowedModels) > 0 {
		for _, ref := range ev.AllowedModels {
			if ref.Set() {
				want[ref] = true
			}
		}
	} else if def.Set() {
		want[def] = true
	}
	allowed := map[workflow.ModelRef]bool{}
	var out []superModelOption
	pooledCounts := map[string]int{}
	var pooledOrder []string
	var pinnedOut []superModelOption
	for _, m := range avail {
		if !m.Text {
			continue
		}
		if pooledCounts[m.Model] == 0 {
			pooledOrder = append(pooledOrder, m.Model)
		}
		pooledCounts[m.Model]++
		ref := workflow.ModelRef{Provider: m.ProviderID, Model: m.Model}
		if !want[ref] {
			continue
		}
		allowed[ref] = true
		lbl := m.Model
		if m.ProviderName != "" {
			lbl += " · " + m.ProviderName
		}
		pinnedOut = append(pinnedOut, superModelOption{
			Value: modelValue(ref),
			Label: lbl,
			Ref:   ref,
		})
	}
	for _, model := range pooledOrder {
		ref := workflow.ModelRef{Provider: 0, Model: model}
		if !want[ref] {
			continue
		}
		allowed[ref] = true
		lbl := model + " · Any provider"
		if n := pooledCounts[model]; n > 1 {
			lbl = fmt.Sprintf("%s · Any provider (%d pooled)", model, n)
		}
		out = append(out, superModelOption{
			Value: modelValue(ref),
			Label: lbl,
			Ref:   ref,
		})
	}
	out = append(out, pinnedOut...)
	// Ensure the default model is within the allowed set; fall back to the first allowed model.
	if (!def.Set() || !allowed[def]) && len(out) > 0 {
		def = out[0].Ref
	}
	for i := range out {
		if out[i].Ref == def {
			out[i].Selected = true
			out[i].Label += " (Default)"
		}
	}
	return out, allowed, def
}

// selectSuperModelFromComment lets a caller optionally name one of the block's explicitly allowed
// models in their GitHub summon comment (e.g. "@flare-autobot super gemini-4-neon"), falling back
// to def when none or multiple match.
func selectSuperModelFromComment(text string, opts []superModelOption, def workflow.ModelRef) workflow.ModelRef {
	if len(opts) <= 1 {
		return def
	}
	lower := strings.ToLower(text)
	var matched []workflow.ModelRef
	for _, o := range opts {
		if o.Ref.Model != "" && strings.Contains(lower, strings.ToLower(o.Ref.Model)) {
			matched = append(matched, o.Ref)
		}
	}
	if len(matched) == 1 {
		return matched[0]
	}
	return def
}

func (s *Server) renderSuperReview(w http.ResponseWriter, r *http.Request, status int, data map[string]any) {
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Cache-Control", "no-store")
	if sv, ok := r.Context().Value(ctxKey{}).(*session); ok {
		data["Me"], data["CSRF"] = sv.user, sv.csrf
	}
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
		s.renderSuperReview(w, r, http.StatusNotFound, map[string]any{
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
		s.renderSuperReview(w, r, http.StatusOK, data)
		return
	}
	// Resolve the linked PR Super Review canvas block and its configured allowed models.
	var g workflow.Graph
	var ev workflow.EventSettings
	if src, err := s.st.WorkflowRun(tok.SourceRun); err == nil && json.Unmarshal([]byte(src.Graph), &g) == nil {
		if _, foundEv, ok := findSuperReviewNode(g, tok.NodeID); ok {
			ev = foundEv
		}
	}
	models, _, _ := s.allowedSuperReviewModels(ws.ID, g, ev)
	data["State"] = "ready"
	data["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
	data["Models"] = models
	s.renderSuperReview(w, r, http.StatusOK, data)
}

// triggerSuperReview handles POST /r/{token}: validates the signed nonce, atomically claims the
// one-time token, and queues a fast re-adjudication starting directly at the linked review node
// with the chosen (or default override) model from the PR Super Review block's allowed model list.
func (s *Server) triggerSuperReview(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	tok, err := s.st.SuperReviewToken(token)
	if errors.Is(err, store.ErrNotFound) {
		s.renderSuperReview(w, r, http.StatusNotFound, map[string]any{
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
		s.renderSuperReview(w, r, http.StatusOK, baseData)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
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
	escNode, ev, _ := findSuperReviewNode(g, tok.NodeID)
	models, allowed, defModel := s.allowedSuperReviewModels(ws.ID, g, ev)

	if !s.checkSuperReviewNonce(tok.Token, r.PostForm.Get("nonce"), time.Now()) {
		baseData["State"] = "ready"
		baseData["Error"] = "Confirmation expired or invalid. Please click Run SuperAgent Review again."
		baseData["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
		baseData["Models"] = models
		s.renderSuperReview(w, r, http.StatusBadRequest, baseData)
		return
	}

	// Resolve chosen model: must be in the PR Super Review block's allowed models list.
	chosen := defModel
	if rawModel := strings.TrimSpace(r.PostForm.Get("model")); rawModel != "" {
		ref := parseModel(rawModel)
		if !allowed[ref] {
			baseData["State"] = "ready"
			baseData["Error"] = "That model is not allowed for this SuperAgent review."
			baseData["Nonce"] = s.makeSuperReviewNonce(tok.Token, time.Now())
			baseData["Models"] = models
			s.renderSuperReview(w, r, http.StatusBadRequest, baseData)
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
		s.renderSuperReview(w, r, http.StatusOK, baseData)
		return
	}

	requestedBy := ""
	if u := me(r); u != nil {
		requestedBy = u.Username
	}
	newRunID, err := s.launchSuperReview(r.Context(), ws, src, g, escNode.ID, tok.NodeID, chosen, requestedBy)
	if err != nil {
		_ = s.st.ResetSuperReviewToken(tok.Token)
		s.fail(w, err)
		return
	}
	_ = s.st.SetSuperReviewTokenRun(tok.Token, newRunID)
	baseData["State"] = "queued"
	baseData["ChosenModel"] = chosen.Model
	s.renderSuperReview(w, r, http.StatusOK, baseData)
}

// launchSuperReview clones sourceRun from targetNodeID with targetNodeID pinned to chosen,
// marks escNodeID done when present, preserves all upstream completed steps, and admits the cloned
// run through the workspace queue (respecting maintenance mode and concurrency slots).
func (s *Server) launchSuperReview(ctx context.Context, ws *store.Workspace, src *store.WorkflowRun, g workflow.Graph, escNodeID, targetNodeID string, chosen workflow.ModelRef, requestedBy string) (int64, error) {
	return s.launchSuperReviewSteered(ctx, ws, src, g, escNodeID, targetNodeID, chosen, requestedBy, "")
}

func (s *Server) launchSuperReviewSteered(ctx context.Context, ws *store.Workspace, src *store.WorkflowRun, g workflow.Graph, escNodeID, targetNodeID string, chosen workflow.ModelRef, requestedBy, steering string) (int64, error) {
	steering = strings.TrimSpace(steering)
	srcSteps, err := s.st.WorkflowSteps(src.ID)
	if err != nil {
		return 0, err
	}
	// Pin targetNodeID's model in the cloned graph and append any maintainer steering instructions.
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
			// Strip any steering block carried over from a previous Frontier Review clone before appending.
			if idx := strings.Index(a.Additional, "## Maintainer Steering for This Frontier Review"); idx >= 0 {
				a.Additional = strings.TrimRight(a.Additional[:idx], "\n ")
			}
			if steering != "" {
				block := "## Maintainer Steering for This Frontier Review\nPay special attention to the following maintainer guidance and address it explicitly in your review:\n\n" + steering
				if strings.TrimSpace(a.Additional) != "" {
					a.Additional = strings.TrimRight(a.Additional, "\n") + "\n\n" + block
				} else {
					a.Additional = block
				}
			}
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
		EscNodeID:     escNodeID,
		Model:         chosen.Model,
		RequestedBy:   requestedBy,
		Steering:      steering,
	})

	// Keep every upstream step outside ReachableFrom(targetNodeID) as already done/skipped with its
	// saved outputs; reset targetNodeID and everything downstream of it to pending.
	now := time.Now()
	downstream := g.ReachableFrom(targetNodeID)
	steps := make(map[string]store.WorkflowStep, len(g.Nodes))
	for _, n := range g.Nodes {
		if escNodeID != "" && n.ID == escNodeID {
			out := "SuperAgent review requested"
			if requestedBy != "" {
				out += " by " + requestedBy
			}
			steps[n.ID] = store.WorkflowStep{
				NodeID:     n.ID,
				Status:     "done",
				Port:       "out",
				Output:     out,
				StartedAt:  now,
				FinishedAt: now,
			}
			continue
		}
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
	eventNode := src.EventNode
	if escNodeID != "" {
		eventNode = escNodeID
	}
	note := fmt.Sprintf("SuperAgent re-review requested from run #%d using %s", src.ID, chosen.Model)
	if requestedBy != "" {
		note = fmt.Sprintf("SuperAgent re-review requested by %s from run #%d using %s", requestedBy, src.ID, chosen.Model)
	}
	if steering != "" {
		excerpt := strings.Join(strings.Fields(steering), " ")
		if len(excerpt) > 120 {
			excerpt = excerpt[:117] + "…"
		}
		note += " — steering: " + excerpt
	}
	run := store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        src.Kind,
		EventNode:   eventNode,
		Item:        src.Item,
		HeadSHA:     src.HeadSHA,
		TriggerData: string(trigJSON),
		DryRun:      false,
		Graph:       string(rawGraph),
		Status:      status,
		Note:        note,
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
