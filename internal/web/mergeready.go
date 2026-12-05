package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// mergeCard is one pull request card on the Merge Ready dashboard (and feeds low-noise Discord alerts).
type mergeCard struct {
	WorkspaceID         int64
	WorkspaceName       string
	WorkspacePath       string
	RepoShort           string
	Number              int
	Title               string
	Author              string
	AuthorStanding      string // e.g. "First-time contributor", "Contributor", "Org member"
	PRURL               string
	CaseURL             string
	RunURL              string
	LatestRunID         int64
	HeadSHA             string
	ShortSHA            string
	ReviewedSHA         string
	Stale               bool // true when PR head_sha moved past the last completed review SHA
	Additions           int
	Deletions           int
	Labels              []string
	Verdict             string // "ready", "changes_requested", "do_not_merge", "other"
	VerdictLabel        string
	MergeRisk           string // "low", "medium_high", etc.
	MergeRiskConfidence string
	FinalModel          string
	ModelsSummary       string
	SuperModelLabel     string // workflow's configured Super Agent model (for the Deep Review button)
	CanSuperReview      bool
	AlreadySuper        bool
	Bullets             []string
	FullSummary         string
	UpdatedAt           time.Time
	ReviewedAt          time.Time
}

var (
	mdBoldRE = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	mdLinkRE = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
)

// parseReviewVerdict extracts the normalized verdict ("ready", "changes_requested", "do_not_merge",
// "other") from the opening lines of a review report or summary.
func parseReviewVerdict(texts ...string) (verdict, label string) {
	for _, raw := range texts {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		lines := strings.Split(raw, "\n")
		checked := 0
		for _, line := range lines {
			l := strings.TrimSpace(line)
			if l == "" {
				continue
			}
			checked++
			low := strings.ToLower(l)
			switch {
			case strings.Contains(low, "ready to merge") || strings.Contains(low, "recommendation: approve") || strings.Contains(low, "verdict: approve"):
				return "ready", "Ready to merge"
			case strings.Contains(low, "changes requested") || strings.Contains(low, "request changes"):
				return "changes_requested", "Changes requested"
			case strings.Contains(low, "do not merge") || strings.Contains(low, "not worth") || strings.Contains(low, "superseded") || strings.Contains(low, "obsolete"):
				return "do_not_merge", "Do not merge"
			}
			if checked >= 5 {
				break
			}
		}
	}
	return "other", "Reviewed"
}

// extractMergeBullets distills a PR's review summary and value proposition into 2-3 scannable
// high-signal bullets (findings counts + crisp summary + value takeaway).
func extractMergeBullets(summary, report, valueProp string) []string {
	var bullets []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		for _, pfx := range []string{"- ", "• ", "* "} {
			if strings.HasPrefix(s, pfx) {
				s = strings.TrimSpace(s[len(pfx):])
				break
			}
		}
		s = mdLinkRE.ReplaceAllString(s, "$1")
		s = strings.ReplaceAll(s, "**", "")
		s = strings.Join(strings.Fields(s), " ")
		if s == "" {
			return
		}
		if r := []rune(s); len(r) > 240 {
			s = strings.TrimSpace(string(r[:237])) + "…"
		}
		for _, existing := range bullets {
			if strings.EqualFold(existing, s) {
				return
			}
		}
		bullets = append(bullets, s)
	}

	src := strings.TrimSpace(summary)
	if src == "" {
		src = strings.TrimSpace(report)
	}
	if src != "" {
		var findingsLine string
		var proseLines []string
		for _, raw := range strings.Split(src, "\n") {
			l := strings.TrimSpace(raw)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "---") || strings.HasPrefix(l, ">") {
				continue
			}
			low := strings.ToLower(l)
			if strings.Contains(low, "blockers:") && strings.Contains(low, "should fix:") {
				if findingsLine == "" {
					findingsLine = strings.ReplaceAll(l, "**", "")
				}
				continue
			}
			if strings.HasPrefix(low, "to opt out") || strings.HasPrefix(low, "have your agent") || strings.HasPrefix(low, "_final review") || strings.HasPrefix(low, "_re-review") {
				continue
			}
			proseLines = append(proseLines, l)
		}
		if findingsLine != "" {
			add(findingsLine)
		}
		for _, p := range proseLines {
			add(p)
			if len(bullets) >= 3 {
				break
			}
		}
	}

	if len(bullets) < 3 && strings.TrimSpace(valueProp) != "" {
		for _, raw := range strings.Split(valueProp, "\n") {
			l := strings.TrimSpace(raw)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "---") {
				continue
			}
			add("Value: " + mdBoldRE.ReplaceAllString(l, "$1"))
			break
		}
	}
	return bullets
}

func formatReviewedModels(models []store.ReviewedModel, fallback string) string {
	if len(models) == 0 {
		return fallback
	}
	var parts []string
	for _, m := range models {
		if len(m.Roles) == 0 {
			parts = append(parts, m.Model)
			continue
		}
		roles := m.Roles
		if len(roles) > 2 {
			roles = append(append([]string(nil), roles[:2]...), fmt.Sprintf("+%d more", len(roles)-2))
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", m.Model, strings.Join(roles, ", ")))
	}
	return strings.Join(parts, " · ")
}

// workspaceSuperModel returns the workflow's effective Super Agent model for PR reviews, if configured.
func (s *Server) workspaceSuperModel(ws *store.Workspace) (workflow.ModelRef, workflow.Graph) {
	_, g, err := s.loadWorkflow(ws, workflow.PR)
	if err != nil {
		return workflow.ModelRef{}, workflow.Graph{}
	}
	if g.Defaults.Super.Set() {
		return g.Defaults.Super, g
	}
	for _, n := range g.Nodes {
		if n.Type == workflow.PRSuperReview {
			if ev, err := workflow.EventSettingsOf(n); err == nil {
				if ref := ev.EffectiveSuperModel(g.Defaults); ref.Set() {
					return ref, g
				}
			}
		}
	}
	return workflow.ModelRef{}, g
}

func formatAuthorStanding(assoc string) string {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER":
		return "First-time contributor"
	case "CONTRIBUTOR":
		return "Contributor"
	case "MEMBER":
		return "Org member"
	case "COLLABORATOR":
		return "Collaborator"
	case "OWNER":
		return "Repo owner"
	case "NONE":
		return "External contributor"
	default:
		return ""
	}
}

func (s *Server) buildMergeCard(ws *store.Workspace, it store.MergeReadyItem, superRef workflow.ModelRef) mergeCard {
	verdict, vlabel := parseReviewVerdict(it.ReviewSummary, it.ReviewReport)
	stale := false
	if it.HeadSHA != "" && it.ReviewedSHA != "" {
		shortRev := it.ReviewedSHA
		if len(shortRev) > 7 {
			shortRev = shortRev[:7]
		}
		stale = !strings.HasPrefix(it.HeadSHA, shortRev)
	}
	shortSHA := it.HeadSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	card := mergeCard{
		WorkspaceID:         it.WorkspaceID,
		WorkspaceName:       it.WorkspaceName,
		WorkspacePath:       ws.Path(),
		RepoShort:           discordRepoPrefix(it.WorkspaceName),
		Number:              it.Number,
		Title:               it.Title,
		Author:              it.Author,
		AuthorStanding:      formatAuthorStanding(it.Association),
		PRURL:               fmt.Sprintf("https://github.com/%s/pull/%d", it.WorkspaceName, it.Number),
		CaseURL:             fmt.Sprintf("%s/cases/%d", ws.Path(), it.Number),
		LatestRunID:         it.LatestRunID,
		HeadSHA:             it.HeadSHA,
		ShortSHA:            shortSHA,
		ReviewedSHA:         it.ReviewedSHA,
		Stale:               stale,
		Additions:           it.Additions,
		Deletions:           it.Deletions,
		Labels:              it.Labels,
		Verdict:             verdict,
		VerdictLabel:        vlabel,
		MergeRisk:           it.MergeRisk,
		MergeRiskConfidence: it.MergeRiskConfidence,
		FinalModel:          it.FinalModel,
		ModelsSummary:       formatReviewedModels(it.Models, it.FinalModel),
		Bullets:             extractMergeBullets(it.ReviewSummary, it.ReviewReport, it.ValueProp),
		FullSummary:         strings.TrimSpace(it.ReviewSummary),
		UpdatedAt:           it.UpdatedAt,
		ReviewedAt:          it.ReviewedAt,
	}
	if it.LatestRunID > 0 {
		card.RunURL = fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), it.LatestRunID)
	}
	if superRef.Set() && it.LatestRunID > 0 {
		card.SuperModelLabel = superRef.Model
		card.CanSuperReview = true
		if strings.EqualFold(it.FinalModel, superRef.Model) {
			card.AlreadySuper = true
		}
	}
	return card
}

// mergeReadyAll serves GET /merge-ready across all workspaces the signed-in user can access.
func (s *Server) mergeReadyAll(w http.ResponseWriter, r *http.Request) {
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.renderMergeReady(w, r, nil, wss)
}

// mergeReadyWorkspace serves GET /w/{owner}/{repo}/merge-ready for a single workspace.
func (s *Server) mergeReadyWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	s.renderMergeReady(w, r, ws, []store.Workspace{*ws})
}

func (s *Server) renderMergeReady(w http.ResponseWriter, r *http.Request, single *store.Workspace, allWSS []store.Workspace) {
	q := r.URL.Query()
	filterWS := strings.TrimSpace(q.Get("ws"))
	show := strings.TrimSpace(q.Get("show"))
	if show != "all" && show != "changes" {
		show = "ready"
	}
	freshOnly := q.Get("fresh") == "1"

	wsByID := map[int64]*store.Workspace{}
	superByWS := map[int64]workflow.ModelRef{}
	var ids []int64
	for i := range allWSS {
		ws := &allWSS[i]
		wsByID[ws.ID] = ws
		if filterWS != "" && !strings.EqualFold(ws.Name, filterWS) {
			continue
		}
		ids = append(ids, ws.ID)
		ref, _ := s.workspaceSuperModel(ws)
		superByWS[ws.ID] = ref
	}

	rawItems, err := s.st.MergeReadyPRs(ids)
	if err != nil {
		s.fail(w, err)
		return
	}

	var readyCount, freshReadyCount, changesCount int
	var cards []mergeCard
	for _, it := range rawItems {
		ws := wsByID[it.WorkspaceID]
		if ws == nil {
			continue
		}
		card := s.buildMergeCard(ws, it, superByWS[ws.ID])
		if card.Verdict == "ready" {
			readyCount++
			if !card.Stale {
				freshReadyCount++
			}
		} else if card.Verdict == "changes_requested" {
			changesCount++
		}
		switch show {
		case "ready":
			if card.Verdict != "ready" {
				continue
			}
		case "changes":
			if card.Verdict != "changes_requested" {
				continue
			}
		}
		if freshOnly && card.Stale {
			continue
		}
		cards = append(cards, card)
	}

	// Sort: fresh cards first, then ready before changes_requested, then newest updated.
	slices.SortStableFunc(cards, func(a, b mergeCard) int {
		if a.Stale != b.Stale {
			if !a.Stale {
				return -1
			}
			return 1
		}
		rank := func(v string) int {
			switch v {
			case "ready":
				return 0
			case "changes_requested":
				return 1
			default:
				return 2
			}
		}
		if ra, rb := rank(a.Verdict), rank(b.Verdict); ra != rb {
			return ra - rb
		}
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})

	title := "Merge ready"
	basePath := "/merge-ready"
	if single != nil {
		title = "Merge ready · " + single.Name
		basePath = single.Path() + "/merge-ready"
	}
	data := map[string]any{
		"Title":           title,
		"WS":              single,
		"Workspaces":      allWSS,
		"FilterWS":        filterWS,
		"BasePath":        basePath,
		"Show":            show,
		"FreshOnly":       freshOnly,
		"Cards":           cards,
		"ReadyCount":      readyCount,
		"FreshReadyCount": freshReadyCount,
		"ChangesCount":    changesCount,
		"Notice":          q.Get("notice"),
		"Error":           q.Get("error"),
	}
	s.render(w, r, http.StatusOK, "merge_ready.html", data)
}

// mergePR merges a pull request on GitHub from the Merge Ready dashboard (SHA-pinned for safety).
func (s *Server) mergePR(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	back := strings.TrimSpace(r.PostForm.Get("from"))
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") {
		back = ws.Path() + "/merge-ready"
	}
	redirectWith := func(key, msg string) {
		sep := "?"
		if strings.Contains(back, "?") {
			sep = "&"
		}
		http.Redirect(w, r, back+sep+key+"="+url.QueryEscape(msg), http.StatusSeeOther)
	}

	token, err := s.token(ws)
	if err != nil || token == "" {
		redirectWith("error", "This workspace has no GitHub token configured in Settings.")
		return
	}
	method := strings.TrimSpace(r.PostForm.Get("method"))
	if method != "merge" && method != "rebase" {
		method = "squash"
	}
	sha := strings.TrimSpace(r.PostForm.Get("sha"))

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	mergedSHA, err := s.gh.MergePullRequest(ctx, token, ws.Name, num, sha, method)
	if err != nil {
		redirectWith("error", fmt.Sprintf("Could not merge #%d: %v", num, err))
		return
	}
	_ = s.st.MarkItemMerged(ws.ID, num)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("merged pull request #%d (%s)", num, method))
	// Auto-archive any open Action-Only Merge Queue Forum post for this PR on Discord.
	go s.archiveMergeForumPost(context.Background(), ws, num, me(r).Name()+" (Autobot)", method, mergedSHA)
	short := mergedSHA
	if len(short) > 7 {
		short = short[:7]
	}
	msg := fmt.Sprintf("Merged %s #%d (%s)", ws.Name, num, method)
	if short != "" {
		msg += " at " + short
	}
	redirectWith("notice", msg+".")
}

// triggerMergeReadySuperReview launches a 1-click Deep / Super Agent re-adjudication for a PR
// directly from the Merge Ready dashboard (reusing launchSuperReview).
func (s *Server) triggerMergeReadySuperReview(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	back := strings.TrimSpace(r.PostForm.Get("from"))
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") {
		back = ws.Path() + "/merge-ready"
	}
	redirectErr := func(msg string) {
		sep := "?"
		if strings.Contains(back, "?") {
			sep = "&"
		}
		http.Redirect(w, r, back+sep+"error="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	newRunID, err := s.startSuperReviewForPR(r.Context(), ws, num, me(r).Username)
	if err != nil {
		redirectErr(err.Error())
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), newRunID), http.StatusSeeOther)
}

// startSuperReviewForPR finds the latest completed PR review run on (ws, num) and triggers a fast
// Super Agent re-adjudication using the workflow's configured Super Agent model.
func (s *Server) startSuperReviewForPR(ctx context.Context, ws *store.Workspace, num int, requestedBy string) (int64, error) {
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil || it.LatestRunID == 0 {
		return 0, fmt.Errorf("no completed review run found for PR #%d to escalate", num)
	}
	src, err := s.st.WorkflowRun(it.LatestRunID)
	if err != nil {
		return 0, fmt.Errorf("reading source run #%d: %v", it.LatestRunID, err)
	}
	var g workflow.Graph
	if err := json.Unmarshal([]byte(src.Graph), &g); err != nil {
		return 0, fmt.Errorf("unreadable workflow graph on run #%d", src.ID)
	}
	// Resolve Super Agent model from the current workspace workflow first, falling back to src's graph.
	superRef, curG := s.workspaceSuperModel(ws)
	if !superRef.Set() {
		superRef = g.Defaults.Super
	}
	if !superRef.Set() {
		return 0, errors.New("no Super Agent model configured on this workspace's PR workflow")
	}

	// Pick the review adjudication node that actually ran on src (Re-review or Final review).
	steps, err := s.st.WorkflowSteps(src.ID)
	if err != nil {
		return 0, err
	}
	targetID := ""
	escID := ""
	for _, n := range g.Nodes {
		if n.Type == workflow.PRSuperReview {
			escID = n.ID
			break
		}
	}
	// Prefer a completed non-NoTools review agent linked from PRSuperReview, else the last completed non-NoTools agent.
	for _, n := range g.Nodes {
		if n.Type != workflow.Agent {
			continue
		}
		st, ok := steps[n.ID]
		if !ok || st.Status != "done" || st.AgentRun == 0 {
			continue
		}
		a, aerr := s.agentSettings(n, workflow.PR)
		if aerr != nil || a.EffectiveNoTools() {
			continue
		}
		if escID != "" && g.ReachableFrom(escID)[n.ID] {
			targetID = n.ID
			break
		}
		low := strings.ToLower(workflow.DisplayName(n))
		if strings.Contains(low, "re-review") || strings.Contains(low, "final review") {
			targetID = n.ID
		}
	}
	if targetID == "" {
		// Try using current graph's super review link if src predated PRSuperReview.
		for _, n := range curG.Nodes {
			if n.Type == workflow.Agent {
				if st, ok := steps[n.ID]; ok && st.Status == "done" {
					low := strings.ToLower(workflow.DisplayName(n))
					if strings.Contains(low, "re-review") || strings.Contains(low, "final review") {
						targetID = n.ID
						break
					}
				}
			}
		}
	}
	if targetID == "" {
		return 0, fmt.Errorf("could not locate the review step on run #%d to escalate", src.ID)
	}
	return s.launchSuperReview(ctx, ws, src, g, escID, targetID, superRef, requestedBy)
}

// matchingMergeForumTags resolves optional forum tag IDs matching repo, status ("ready"/"merged"),
// and risk ("low"/"medium-high") on the Action-Only Merge Queue forum. Unmatched names are ignored.
func matchingMergeForumTags(ctx context.Context, b *discord.Bot, forumID, wsName, statusTag, mergeRisk string) []string {
	avail, err := b.ForumTags(ctx, forumID)
	if err != nil || len(avail) == 0 {
		return nil
	}
	repo := discordRepoPrefix(wsName)
	want := []string{repo, wsName}
	switch statusTag {
	case "ready":
		want = append(want, "ready-to-merge", "ready", "merge-ready")
	case "merged":
		want = append(want, "merged", "archived", "done")
	}
	switch strings.ToLower(strings.TrimSpace(mergeRisk)) {
	case "low":
		want = append(want, "low-risk", "low")
	case "medium_high", "high", "medium-high":
		want = append(want, "medium-high", "high-risk", "medium_high")
	}
	var ids []string
	seen := map[string]bool{}
	for _, t := range avail {
		if t.ID == "" || seen[t.ID] {
			continue
		}
		name := strings.TrimSpace(t.Name)
		for _, w := range want {
			if w != "" && strings.EqualFold(name, w) {
				ids = append(ids, t.ID)
				seen[t.ID] = true
				break
			}
		}
		if len(ids) >= 5 { // Discord allows at most 5 applied_tags per forum post
			break
		}
	}
	return ids
}

// notifyMergeReady opens (or updates in place) one Forum Post with a Discord Components V2 card in
// the workspace's configured Action-Only Merge Queue forum whenever a live PR review completes as
// "Ready To Merge". Deduplicated by (PR, head_sha, final_model) so re-runs never spam.
func (s *Server) notifyMergeReady(ctx context.Context, rs *runState) {
	if rs == nil || rs.run == nil || rs.run.DryRun || rs.run.Kind != workflow.PR || rs.run.Item <= 0 {
		return
	}
	forumID, _, _ := s.st.DiscordMergeChannel(rs.ws.ID)
	if forumID == "" {
		return
	}
	b, _ := s.bot(rs.ws)
	if b == nil {
		return
	}
	if s.facts(ctx, rs.ws).private {
		return
	}
	it, err := s.st.MergeReadyPR(rs.ws.ID, rs.run.Item)
	if err != nil {
		return
	}
	superRef, _ := s.workspaceSuperModel(rs.ws)
	card := s.buildMergeCard(rs.ws, *it, superRef)
	if card.Verdict != "ready" {
		return
	}
	// Deduplicate by (head_sha | final_model): notifies once when fast model says Ready, and updates
	// the existing forum post in place if a maintainer triggers a Deep Super Review that finishes Ready.
	dedupeKey := card.HeadSHA + "|" + card.FinalModel
	if dedupeKey == "|" {
		dedupeKey = strconv.FormatInt(rs.run.ID, 10)
	}
	vals, _ := s.st.CaseValues(it.CaseUUID)
	if vals["merge_ready:notified"] == dedupeKey {
		return
	}
	tags := matchingMergeForumTags(ctx, b, forumID, rs.ws.Name, "ready", card.MergeRisk)
	msg := s.mergeReadyDiscordMessage(rs.ws, card, "")
	msg.Tags = tags

	if existing := vals["merge_ready:forum_post"]; existing != "" && vals["merge_ready:archived"] != "1" {
		threadID, msgID, ok := strings.Cut(existing, ":")
		if ok && threadID != "" && msgID != "" {
			if err := b.Edit(ctx, threadID, msgID, msg); err == nil {
				_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
				return
			}
		}
	}

	title := discordItemTitle(rs.ws.Name, workflow.PR, card.Number, card.Title)
	posted, err := b.CreatePost(ctx, forumID, title, msg)
	if err != nil {
		log.Printf("workflow run %d: opening merge-ready forum post in %s: %v", rs.run.ID, forumID, err)
		return
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", posted.Channel+":"+posted.ID, "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "", "merge_ready")
}

// archiveMergeForumPost updates a PR's Action-Only Merge Queue forum post card to Merged and
// locks + archives the thread so it leaves the active forum list automatically.
func (s *Server) archiveMergeForumPost(ctx context.Context, ws *store.Workspace, num int, who, method, mergedSHA string) {
	short := mergedSHA
	if len(short) > 7 {
		short = short[:7]
	}
	note := fmt.Sprintf("Merged (%s) by **%s**", method, who)
	if short != "" {
		note += " (`" + short + "`)"
	}
	s.archiveMergeForumPostWithNote(ctx, ws, num, note)
}

// archiveMergeForumPostWithNote edits the starter card with note (e.g. "Merged on GitHub") and
// locks + archives the Discord forum thread idempotently.
func (s *Server) archiveMergeForumPostWithNote(ctx context.Context, ws *store.Workspace, num int, note string) {
	forumID, _, _ := s.st.DiscordMergeChannel(ws.ID)
	if forumID == "" {
		return
	}
	b, _ := s.bot(ws)
	if b == nil {
		return
	}
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil {
		return
	}
	vals, err := s.st.CaseValues(it.CaseUUID)
	if err != nil || vals["merge_ready:archived"] == "1" {
		return
	}
	threadID, msgID, ok := strings.Cut(vals["merge_ready:forum_post"], ":")
	if !ok || threadID == "" || msgID == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	superRef, _ := s.workspaceSuperModel(ws)
	card := s.buildMergeCard(ws, *it, superRef)
	_ = b.Edit(cctx, threadID, msgID, s.mergeReadyDiscordMessage(ws, card, note))
	mergedTags := matchingMergeForumTags(cctx, b, forumID, ws.Name, "merged", card.MergeRisk)
	if err := b.ArchiveThread(cctx, threadID, mergedTags, true); err != nil {
		log.Printf("archiving merge-ready forum thread %s for %s #%d: %v", threadID, ws.Name, num, err)
		return
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
}

// mergeReadyDiscordMessage builds a Discord Components V2 card (Container + Section + TextDisplay +
// Separator + ActionRow) with everything a maintainer needs to decide and act immediately.
func (s *Server) mergeReadyDiscordMessage(ws *store.Workspace, card mergeCard, mergedNote string) discord.Message {
	const (
		accentGreen = 0x22c55e // Ready + Super-reviewed or low risk
		accentAmber = 0xf59e0b // Ready via fast model with elevated risk (consider Deep Review)
		accentSlate = 0x64748b // Merged / archived
	)
	accent := accentGreen
	if mergedNote != "" {
		accent = accentSlate
	} else if !card.AlreadySuper && strings.Contains(strings.ToLower(card.MergeRisk), "high") {
		accent = accentAmber
	}

	// Header section with inline "View PR" link button accessory on the top right.
	heading := fmt.Sprintf("### [%s] #%d — %s", card.RepoShort, card.Number, card.Title)
	headerSection := map[string]any{
		"type": 9, // Section
		"components": []map[string]any{
			{"type": 10, "content": heading},
		},
		"accessory": map[string]any{
			"type":  2,
			"style": 5,
			"label": "View PR",
			"url":   card.PRURL,
		},
	}

	// Compact decision metadata block: status, author + standing, diff, risk, models reviewed.
	var metaLines []string
	statusLine := "**Status:** Ready to Merge"
	if mergedNote != "" {
		statusLine = "✅ " + mergedNote
	}
	if card.MergeRisk != "" {
		risk := card.MergeRisk
		if card.MergeRiskConfidence != "" {
			risk += " (" + card.MergeRiskConfidence + ")"
		}
		statusLine += " · **Merge risk:** `" + risk + "`"
	}
	metaLines = append(metaLines, statusLine)

	authorLine := fmt.Sprintf("**Author:** `%s`", card.Author)
	if card.AuthorStanding != "" {
		authorLine += " (" + card.AuthorStanding + ")"
	}
	authorLine += fmt.Sprintf(" · **Diff:** `+%d / -%d`", card.Additions, card.Deletions)
	if card.ShortSHA != "" {
		authorLine += " · `" + card.ShortSHA + "`"
	}
	metaLines = append(metaLines, authorLine)

	if card.ModelsSummary != "" {
		metaLines = append(metaLines, "**Reviewed by:** "+card.ModelsSummary)
	}

	// 2-3 concise bullet points.
	var bulletLines []string
	for _, b := range card.Bullets {
		bulletLines = append(bulletLines, "• "+b)
	}

	// Bottom action row buttons inside the card container.
	shaPrefix := card.HeadSHA
	if len(shaPrefix) > 12 {
		shaPrefix = shaPrefix[:12]
	}
	var actionButtons []map[string]any
	if mergedNote != "" {
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 2, "label": "Merged", "custom_id": "mr:done", "disabled": true,
		})
	} else {
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 3, "label": "Squash & Merge", "custom_id": fmt.Sprintf("mr:%d:%d:%s", ws.ID, card.Number, shaPrefix),
		})
		if card.CanSuperReview && !card.AlreadySuper {
			lbl := "Deep Review"
			if card.SuperModelLabel != "" {
				lbl = "Deep " + card.SuperModelLabel + " Review"
				if len(lbl) > 75 {
					lbl = "Deep Super Review"
				}
			}
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 1, "label": lbl, "custom_id": fmt.Sprintf("sr:%d:%d:%s", ws.ID, card.Number, shaPrefix),
			})
		}
	}
	if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 5, "label": "Merge Dashboard", "url": fmt.Sprintf("%s%s/merge-ready#pr-%d", base, ws.Path(), card.Number),
		})
	}

	inner := []any{
		headerSection,
		map[string]any{"type": 10, "content": strings.Join(metaLines, "\n")},
	}
	if len(bulletLines) > 0 {
		inner = append(inner,
			map[string]any{"type": 14, "divider": true, "spacing": 1},
			map[string]any{"type": 10, "content": strings.Join(bulletLines, "\n")},
		)
	}
	if len(actionButtons) > 0 {
		inner = append(inner,
			map[string]any{"type": 14, "divider": true, "spacing": 1},
			map[string]any{"type": 1, "components": actionButtons},
		)
	}

	container := map[string]any{
		"type":         17, // Container
		"accent_color": accent,
		"components":   inner,
	}
	return discord.Message{Components: []any{container}}
}

// discordMemberCanAct reports whether a Discord interaction caller is authorized to trigger
// privileged PR actions (Merge / Deep Super Review): server admin (ADMINISTRATOR=0x8 or
// MANAGE_GUILD=0x20) OR holder of the workspace's configured DiscordMergeRole.
func discordMemberCanAct(permsStr string, roles []string, requiredRole string) bool {
	if requiredRole != "" && slices.Contains(roles, requiredRole) {
		return true
	}
	if perms, err := strconv.ParseUint(permsStr, 10, 64); err == nil {
		const permAdmin = 0x8
		const permManageGuild = 0x20
		if perms&(permAdmin|permManageGuild) != 0 {
			return true
		}
	}
	return false
}

// mergeReadyClick handles interactive Discord button clicks for "mr:<num>:<sha>" (Squash & Merge)
// and "sr:<num>:<sha>" (Deep Super Review) from the low-noise Ready-to-Merge channel.
func (s *Server) mergeReadyClick(w http.ResponseWriter, ws *store.Workspace, body []byte) {
	var in struct {
		ChannelID string `json:"channel_id"`
		Data      struct{ CustomID string `json:"custom_id"` } `json:"data"`
		Member    *struct {
			User        discordUser `json:"user"`
			Permissions string      `json:"permissions"`
			Roles       []string    `json:"roles"`
		} `json:"member"`
		User *discordUser `json:"user"`
	}
	_ = json.Unmarshal(body, &in)
	var u discordUser
	var perms string
	var roles []string
	if in.Member != nil {
		u, perms, roles = in.Member.User, in.Member.Permissions, in.Member.Roles
	} else if in.User != nil {
		u = *in.User
	}
	if u.ID == "" || u.Bot {
		w.Write(discord.Private("Only a human maintainer can use this button."))
		return
	}
	parts := strings.Split(in.Data.CustomID, ":")
	if len(parts) < 4 {
		w.Write(discord.Private("This button is no longer valid."))
		return
	}
	action := parts[0]
	targetWSID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || targetWSID <= 0 {
		w.Write(discord.Private("Invalid workspace on button."))
		return
	}
	// Resolve target workspace; when multiple repos share one Discord bot application (same public
	// key), Discord sends clicks to that app's single Interactions Endpoint URL, so allow cross-repo
	// dispatch strictly when both workspaces share the exact verified public key.
	targetWS := ws
	if targetWSID != ws.ID {
		other, oerr := s.st.WorkspaceByID(targetWSID)
		if oerr != nil {
			w.Write(discord.Private("That workspace no longer exists."))
			return
		}
		_, sigKey, _ := s.st.DiscordBot(ws.ID)
		_, otherKey, _ := s.st.DiscordBot(other.ID)
		if sigKey == "" || otherKey != sigKey {
			w.Write(discord.Private("This button does not belong to this Discord application."))
			return
		}
		targetWS = other
	}
	_, _, reqRole := s.st.DiscordMergeChannel(targetWS.ID)
	if !discordMemberCanAct(perms, roles, reqRole) {
		w.Write(discord.Private("Only Discord server admins or the configured maintainer role can run this action from Discord. Use the Autobot Merge Dashboard instead."))
		return
	}
	num, err := strconv.Atoi(parts[2])
	if err != nil || num <= 0 {
		w.Write(discord.Private("Invalid pull request number."))
		return
	}
	btnSHA := parts[3]
	who := u.GlobalName
	if who == "" {
		who = u.Username
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	switch action {
	case "mr":
		token, err := s.token(targetWS)
		if err != nil || token == "" {
			w.Write(discord.Private("This workspace has no GitHub token configured."))
			return
		}
		it, err := s.st.MergeReadyPR(targetWS.ID, num)
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Pull request #%d could not be loaded (it may already be closed).", num)))
			return
		}
		if btnSHA != "" && it.HeadSHA != "" && !strings.HasPrefix(it.HeadSHA, btnSHA) {
			w.Write(discord.Private(fmt.Sprintf("New commits were pushed to PR #%d since this alert (expected `%s`, now `%s`). Review the latest run in Autobot before merging.", num, btnSHA, it.HeadSHA[:min(7, len(it.HeadSHA))])))
			return
		}
		mergedSHA, err := s.gh.MergePullRequest(ctx, token, targetWS.Name, num, it.HeadSHA, "squash")
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Could not merge PR #%d: %v", num, err)))
			return
		}
		_ = s.st.MarkItemMerged(targetWS.ID, num)
		_ = s.st.AddEvent(targetWS.ID, nil, fmt.Sprintf("merged pull request #%d (squash) via Discord by %s", num, who))
		superRef, _ := s.workspaceSuperModel(targetWS)
		card := s.buildMergeCard(targetWS, *it, superRef)
		short := mergedSHA
		if len(short) > 7 {
			short = short[:7]
		}
		note := fmt.Sprintf("Merged (squash) by **%s** on Discord", who)
		if short != "" {
			note += " (`" + short + "`)"
		}
		w.Write(discord.Update(s.mergeReadyDiscordMessage(targetWS, card, note)))
		// Auto-archive and lock the Forum thread right after Discord applies the starter card update.
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
		go func(fallbackThread string) {
			if strings.HasPrefix(discord.API, "https://discord.com") {
				time.Sleep(1500 * time.Millisecond)
			}
			forumID, _, _ := s.st.DiscordMergeChannel(targetWS.ID)
			b, _ := s.bot(targetWS)
			if forumID == "" || b == nil {
				return
			}
			vals, _ := s.st.CaseValues(it.CaseUUID)
			threadID, _, _ := strings.Cut(vals["merge_ready:forum_post"], ":")
			if threadID == "" {
				threadID = fallbackThread
			}
			if threadID == "" {
				return
			}
			actx, acancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer acancel()
			mergedTags := matchingMergeForumTags(actx, b, forumID, targetWS.Name, "merged", card.MergeRisk)
			if err := b.ArchiveThread(actx, threadID, mergedTags, true); err != nil {
				log.Printf("archiving merge-ready forum thread %s: %v", threadID, err)
			}
		}(in.ChannelID)

	case "sr":
		newRunID, err := s.startSuperReviewForPR(ctx, targetWS, num, who+" (Discord)")
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Could not start Deep Super Review for PR #%d: %v", num, err)))
			return
		}
		runLink := fmt.Sprintf("run #%d", newRunID)
		if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
			runLink = fmt.Sprintf("[run #%d](%s%s/workflow-runs/%d)", newRunID, base, targetWS.Path(), newRunID)
		}
		w.Write(discord.Private(fmt.Sprintf("Started Deep Super Review for PR #%d (%s). You will get an updated alert here once it finishes.", num, runLink)))

	default:
		w.Write(discord.Private("Unknown action."))
	}
}
