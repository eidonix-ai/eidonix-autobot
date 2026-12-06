package web

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// labelChip is one GitHub-style clickable label pill on a PR scorecard or filter bar.
type labelChip struct {
	Name   string
	Tone   string // CSS tone class: prio-p1, prio-p2, prio-p3, bug, feat, perf, docs, exp, area, model, triage, neutral
	Active bool
	URL    string
}

// findingStat is one parsed finding counter (Blockers, Should fix, Subtract/Simplify, Nits).
type findingStat struct {
	Label string
	Count int
	Tone  string // "ok", "bad", "warn", "muted"
}

// modelChip is one clean reviewer model badge (adjudication model first).
type modelChip struct {
	Model   string
	Role    string
	IsSuper bool
}

// filterChip is one clickable filter pill in the top toolbar (repo or tag).
type filterChip struct {
	Label  string
	Value  string
	Count  int
	Tone   string
	Active bool
	URL    string
}

// gatePill is one GitHub mergeability or CI status badge shown on a PR scorecard.
type gatePill struct {
	Label string
	Tone  string // "ok", "warn", "bad", "muted"
	URL   string // optional direct GitHub anchor (e.g. Actions run, /checks, or #partial-pull-merging)
}

// touchedFile pairs a changed file with its direct GitHub diff anchor (/files#diff-<sha256>).
type touchedFile struct {
	Path      string
	Additions int
	Deletions int
	DiffURL   string
}

type prGateEntry struct {
	gate *github.PRGate
	at   time.Time
}

type memberCacheEntry struct {
	userID string
	at     time.Time
}

type prGateCache struct {
	mu           sync.Mutex
	entries      map[string]prGateEntry
	inFlight     map[string]bool
	isForum      map[string]bool               // cached Discord channelID -> Forum(true) / Text(false)
	channelGuild map[string]string             // cached Discord channelID -> guildID
	memberIDs    map[string]memberCacheEntry   // cached "guildID:lower(handle)" -> userID
}

func (s *Server) rememberMergeChannelType(channelID string, forum bool) {
	if channelID == "" {
		return
	}
	s.mergeGates.mu.Lock()
	if s.mergeGates.isForum == nil {
		s.mergeGates.isForum = map[string]bool{}
	}
	s.mergeGates.isForum[channelID] = forum
	s.mergeGates.mu.Unlock()
}

// isMergeChannelForum reports whether channelID is a Discord Forum channel (true) or a regular
// #text channel (false), caching the lookup in RAM so repeated syncs make zero extra API calls.
func (s *Server) isMergeChannelForum(ctx context.Context, b *discord.Bot, channelID string) bool {
	if channelID == "" {
		return false
	}
	s.mergeGates.mu.Lock()
	if v, ok := s.mergeGates.isForum[channelID]; ok {
		s.mergeGates.mu.Unlock()
		return v
	}
	s.mergeGates.mu.Unlock()
	if b == nil {
		return true
	}
	info, err := b.ChannelInfo(ctx, channelID)
	if err != nil || info == nil {
		return true // conservative fallback for legacy forum configs
	}
	s.mergeGates.mu.Lock()
	if s.mergeGates.isForum == nil {
		s.mergeGates.isForum = map[string]bool{}
	}
	s.mergeGates.isForum[channelID] = info.Forum
	if info.GuildID != "" {
		if s.mergeGates.channelGuild == nil {
			s.mergeGates.channelGuild = map[string]string{}
		}
		s.mergeGates.channelGuild[channelID] = info.GuildID
	}
	s.mergeGates.mu.Unlock()
	return info.Forum
}

// resolveDiscordMemberID resolves a contributor's Discord handle (from their PR description) to a
// Discord user snowflake in channelID's guild so the card can render a clickable, non-pinging
// <@userID> mention pill (click -> open profile & DM). Cached in RAM.
func (s *Server) resolveDiscordMemberID(ctx context.Context, b *discord.Bot, channelID, handle string) string {
	handle = strings.TrimSpace(strings.TrimPrefix(handle, "@"))
	if b == nil || channelID == "" || handle == "" {
		return ""
	}
	s.mergeGates.mu.Lock()
	guildID := s.mergeGates.channelGuild[channelID]
	s.mergeGates.mu.Unlock()
	if guildID == "" {
		info, err := b.ChannelInfo(ctx, channelID)
		if err != nil || info == nil || info.GuildID == "" {
			return ""
		}
		guildID = info.GuildID
		s.mergeGates.mu.Lock()
		if s.mergeGates.channelGuild == nil {
			s.mergeGates.channelGuild = map[string]string{}
		}
		s.mergeGates.channelGuild[channelID] = guildID
		s.mergeGates.mu.Unlock()
	}
	key := guildID + ":" + strings.ToLower(handle)
	s.mergeGates.mu.Lock()
	if ent, ok := s.mergeGates.memberIDs[key]; ok {
		ttl := 10 * time.Minute
		if ent.userID != "" {
			ttl = 24 * time.Hour
		}
		if time.Since(ent.at) < ttl {
			s.mergeGates.mu.Unlock()
			return ent.userID
		}
	}
	s.mergeGates.mu.Unlock()

	uid, err := b.LookupGuildMemberID(ctx, guildID, handle)
	if err != nil {
		return ""
	}
	s.mergeGates.mu.Lock()
	if s.mergeGates.memberIDs == nil {
		s.mergeGates.memberIDs = map[string]memberCacheEntry{}
	}
	s.mergeGates.memberIDs[key] = memberCacheEntry{userID: uid, at: time.Now()}
	s.mergeGates.mu.Unlock()
	return uid
}

const (
	prGateFresh    = 90 * time.Second // serve immediately with no refresh; guarantees 2m warmer refreshes every tick
	prGateMaxStale = 30 * time.Minute // serve stale immediately and refresh in background
)

func (c *prGateCache) clearPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
}

func (c *prGateCache) lookup(key string) (gate *github.PRGate, found, needsRefresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false, true
	}
	e, ok := c.entries[key]
	if !ok {
		return nil, false, true
	}
	age := time.Since(e.at)
	if age <= prGateFresh {
		return e.gate, true, false
	}
	if age <= prGateMaxStale {
		return e.gate, true, true
	}
	return nil, false, true
}

func (c *prGateCache) claimRefresh(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight == nil {
		c.inFlight = map[string]bool{}
	}
	if c.inFlight[key] {
		return false
	}
	c.inFlight[key] = true
	return true
}

func gateMergeableUnknown(g *github.PRGate) bool {
	if g == nil || g.State == "closed" || g.Merged || g.Draft {
		return false
	}
	return g.Mergeable == nil && (g.MergeableState == "" || g.MergeableState == "unknown")
}

func (c *prGateCache) finishRefresh(key string, g *github.PRGate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inFlight, key)
	if g != nil {
		if c.entries == nil {
			c.entries = map[string]prGateEntry{}
		}
		at := time.Now()
		if gateMergeableUnknown(g) {
			// Never regress a previously known mergeability (e.g. dirty) back to unknown right after
			// main advances, and mark the entry stale so the next tick refreshes it immediately.
			if prev, ok := c.entries[key]; ok && prev.gate != nil && !gateMergeableUnknown(prev.gate) &&
				(g.HeadSHA == "" || prev.gate.HeadSHA == "" || strings.EqualFold(g.HeadSHA, prev.gate.HeadSHA)) {
				cp := *g
				cp.Mergeable = prev.gate.Mergeable
				cp.MergeableState = prev.gate.MergeableState
				g = &cp
			}
			at = at.Add(-prGateFresh)
		}
		c.entries[key] = prGateEntry{gate: g, at: at}
	}
}

func evaluatePRGate(g *github.PRGate, prURL string) (blocked, awaitingCI, ciFailed, hasConflict bool, ciURL string, pills []gatePill) {
	if g == nil {
		return false, false, false, false, "", nil
	}
	mergeURL := prURL + "#partial-pull-merging"
	checksURL := prURL + "/checks"
	ciURL = g.CIURL
	if ciURL == "" {
		ciURL = checksURL
	}
	mergeableUnknown := gateMergeableUnknown(g)
	hasConflict = g.MergeableState == "dirty" || (g.Mergeable != nil && !*g.Mergeable)
	if hasConflict {
		blocked = true
		pills = append(pills, gatePill{Label: "✗ Merge conflicts", Tone: "bad", URL: mergeURL})
	} else if mergeableUnknown {
		// Never assume a PR is conflict-free while GitHub is still computing mergeability.
		blocked = true
		pills = append(pills, gatePill{Label: "⏳ Checking mergeability…", Tone: "muted", URL: mergeURL})
	} else if g.MergeableState == "clean" || (g.Mergeable != nil && *g.Mergeable) {
		pills = append(pills, gatePill{Label: "✓ Clean merge", Tone: "ok", URL: mergeURL})
	}
	switch g.CIState {
	case "passed":
		pills = append(pills, gatePill{Label: "✓ CI Done", Tone: "ok", URL: ciURL})
	case "failed":
		// CI completed with failures: keep visible in Ready to Merge (unless conflicted) so broken/flaky
		// CI is elevated clearly in the status row rather than silently buried.
		ciFailed = true
		lbl := "✗ CI Failed"
		if g.FailedRuns > 1 {
			lbl = fmt.Sprintf("✗ %d CI checks failed", g.FailedRuns)
			ciURL = checksURL
		}
		pills = append(pills, gatePill{Label: lbl, Tone: "bad", URL: ciURL})
	case "awaiting_approval":
		blocked = true
		// Only surface as Pending CI Approval once mergeability is confirmed conflict-free.
		if !hasConflict && !mergeableUnknown {
			awaitingCI = true
		}
		// GitHub's "Approve and run" banner for fork PR workflows lives in the PR's merge box,
		// not the individual Actions run page.
		ciURL = mergeURL
		lbl := "✗ CI awaiting approval"
		if g.AwaitingApproval > 1 {
			lbl = fmt.Sprintf("✗ %d workflows awaiting approval", g.AwaitingApproval)
		}
		pills = append(pills, gatePill{Label: lbl, Tone: "warn", URL: mergeURL})
	case "pending":
		blocked = true
		lbl := "✗ CI Running"
		if g.PendingRuns > 1 {
			lbl = fmt.Sprintf("✗ %d CI workflows running", g.PendingRuns)
			ciURL = checksURL
		}
		pills = append(pills, gatePill{Label: lbl, Tone: "warn", URL: ciURL})
	case "none":
		if g.MergeableState == "unstable" {
			ciFailed = true
			pills = append(pills, gatePill{Label: "✗ CI Failed", Tone: "bad", URL: checksURL})
		} else if g.MergeableState == "blocked" {
			blocked = true
			pills = append(pills, gatePill{Label: "✗ Blocked by branch checks", Tone: "warn", URL: mergeURL})
		} else {
			pills = append(pills, gatePill{Label: "CI: none", Tone: "muted"})
		}
	}
	return blocked, awaitingCI, ciFailed, hasConflict, ciURL, pills
}

// applyPRGateLifecycle mirrors closed/merged or newly-pushed state discovered by PRMergeGate back
// into local SQLite and Discord immediately so merged PRs vanish without waiting for index sync.
func (s *Server) applyPRGateLifecycle(ws *store.Workspace, num int, prevSHA string, g *github.PRGate) {
	if g == nil || ws == nil {
		return
	}
	if g.State == "closed" || g.Merged {
		note := "Closed on GitHub"
		if g.Merged {
			_ = s.st.MarkItemMerged(ws.ID, num)
			note = "Merged on GitHub"
		} else {
			_ = s.st.MarkItemClosed(ws.ID, num)
		}
		go s.removeMergeForumPost(context.Background(), ws, num, "", note)
		return
	}
	if g.HeadSHA != "" && prevSHA != "" && g.HeadSHA != prevSHA {
		_ = s.st.UpdateItemHeadSHA(ws.ID, num, g.HeadSHA)
		go s.removeMergeForumPost(context.Background(), ws, num, "", "New commits pushed — waiting for re-review")
	}
}

// syncRecentPRStates performs a fast 1-request-per-workspace check of the most recently updated
// PRs on GitHub and immediately updates local SQLite + Discord for any PRs that were merged,
// closed, or received new commits.
func (s *Server) syncRecentPRStates(ctx context.Context, wss []store.Workspace) (closedCount, updatedCount int) {
	if len(wss) == 0 {
		return 0, 0
	}
	ids := make([]int64, 0, len(wss))
	wsByID := make(map[int64]*store.Workspace, len(wss))
	for i := range wss {
		ids = append(ids, wss[i].ID)
		wsByID[wss[i].ID] = &wss[i]
	}
	openItems, err := s.st.MergeReadyPRs(ids)
	if err != nil || len(openItems) == 0 {
		return 0, 0
	}
	type prKey struct {
		ws  int64
		num int
	}
	openByPR := make(map[prKey]store.MergeReadyItem, len(openItems))
	activeWS := map[int64]bool{}
	for _, it := range openItems {
		openByPR[prKey{it.WorkspaceID, it.Number}] = it
		activeWS[it.WorkspaceID] = true
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for wsID := range activeWS {
		ws := wsByID[wsID]
		if ws == nil {
			continue
		}
		wg.Add(1)
		go func(ws *store.Workspace) {
			defer wg.Done()
			tok, _ := s.token(ws)
			pulls, perr := s.gh.ListPulls(ctx, tok, ws.Name, "all", 1)
			if perr != nil {
				return
			}
			for _, l := range pulls {
				if l.Kind != workflow.PR {
					continue
				}
				it, ok := openByPR[prKey{ws.ID, l.Number}]
				if !ok {
					continue
				}
				if !l.Open {
					note := "Closed on GitHub"
					if l.Merged {
						_ = s.st.MarkItemMerged(ws.ID, l.Number)
						note = "Merged on GitHub"
					} else {
						_ = s.st.MarkItemClosed(ws.ID, l.Number)
					}
					s.mergeGates.clearPrefix(fmt.Sprintf("%d:%d:", ws.ID, l.Number))
					go s.removeMergeForumPost(context.Background(), ws, l.Number, "", note)
					mu.Lock()
					closedCount++
					mu.Unlock()
					continue
				}
				if l.HeadSHA != "" && it.HeadSHA != "" && l.HeadSHA != it.HeadSHA {
					_ = s.st.UpdateItemHeadSHA(ws.ID, l.Number, l.HeadSHA)
					s.mergeGates.clearPrefix(fmt.Sprintf("%d:%d:", ws.ID, l.Number))
					go s.removeMergeForumPost(context.Background(), ws, l.Number, "", "New commits pushed — waiting for re-review")
					mu.Lock()
					updatedCount++
					mu.Unlock()
				}
			}
		}(ws)
	}
	wg.Wait()
	return closedCount, updatedCount
}

// fetchPRGates returns live GitHub CI & merge-conflict status for candidate Ready-to-Merge PRs
// using stale-while-revalidate caching: cached entries return in 0ms (refreshing asynchronously
// in the background once past prGateFresh), while cold misses fetch concurrently up to coldWait.
func (s *Server) fetchPRGates(ctx context.Context, wsByID map[int64]*store.Workspace, items []store.MergeReadyItem, coldWait time.Duration) map[string]*github.PRGate {
	out := make(map[string]*github.PRGate, len(items))
	type job struct {
		key   string
		ws    *store.Workspace
		token string
		num   int
		sha   string
	}
	tokCache := map[int64]string{}
	getTok := func(ws *store.Workspace) string {
		if t, ok := tokCache[ws.ID]; ok {
			return t
		}
		t, _ := s.token(ws)
		tokCache[ws.ID] = t
		return t
	}
	var coldJobs, bgJobs []job
	for _, it := range items {
		ws := wsByID[it.WorkspaceID]
		if ws == nil {
			continue
		}
		key := fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)
		g, found, needsRefresh := s.mergeGates.lookup(key)
		if found {
			out[key] = g
			if needsRefresh && s.mergeGates.claimRefresh(key) {
				bgJobs = append(bgJobs, job{key: key, ws: ws, token: getTok(ws), num: it.Number, sha: it.HeadSHA})
			}
			continue
		}
		if s.mergeGates.claimRefresh(key) {
			coldJobs = append(coldJobs, job{key: key, ws: ws, token: getTok(ws), num: it.Number, sha: it.HeadSHA})
		}
	}
	// Refresh stale entries strictly in the background so user clicks never wait on GitHub.
	if len(bgJobs) > 0 {
		go func(jobs []job) {
			bctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sem := make(chan struct{}, 6)
			var wg sync.WaitGroup
			for _, j := range jobs {
				wg.Add(1)
				go func(j job) {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-bctx.Done():
						s.mergeGates.finishRefresh(j.key, nil)
						return
					}
					g, err := s.gh.PRMergeGate(bctx, j.token, j.ws.Name, j.num, j.sha)
					if err != nil {
						g = nil
					}
					s.mergeGates.finishRefresh(j.key, g)
					s.applyPRGateLifecycle(j.ws, j.num, j.sha, g)
				}(j)
			}
			wg.Wait()
		}(bgJobs)
	}
	if len(coldJobs) == 0 {
		return out
	}
	if coldWait <= 0 {
		coldWait = 3 * time.Second
	}
	gctx, cancel := context.WithTimeout(ctx, coldWait)
	defer cancel()
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, j := range coldJobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-gctx.Done():
				s.mergeGates.finishRefresh(j.key, nil)
				return
			}
			g, err := s.gh.PRMergeGate(gctx, j.token, j.ws.Name, j.num, j.sha)
			if err != nil {
				s.mergeGates.finishRefresh(j.key, nil)
				return
			}
			s.mergeGates.finishRefresh(j.key, g)
			s.applyPRGateLifecycle(j.ws, j.num, j.sha, g)
			if g != nil {
				mu.Lock()
				out[j.key] = g
				mu.Unlock()
			}
		}(j)
	}
	wg.Wait()
	return out
}

// WarmMergeGates pre-populates and periodically refreshes the in-memory GitHub CI & conflict gate
// cache in the background so every click on /merge-ready is served straight from RAM + local SQLite.
func (s *Server) WarmMergeGates(ctx context.Context) {
	warm := func() {
		defer survive("merge gate warmer", nil)
		wss, err := s.st.AllWorkspaces()
		if err != nil || len(wss) == 0 {
			return
		}
		wsByID := map[int64]*store.Workspace{}
		ids := make([]int64, 0, len(wss))
		for i := range wss {
			wsByID[wss[i].ID] = &wss[i]
			ids = append(ids, wss[i].ID)
		}
		wctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		// Fast 1-call-per-repo scan catches externally merged/closed PRs before fetching per-PR gates.
		s.syncRecentPRStates(wctx, wss)
		rawItems, err := s.st.MergeReadyPRs(ids)
		if err != nil || len(rawItems) == 0 {
			return
		}
		var ready []store.MergeReadyItem
		for _, it := range rawItems {
			verdict, _ := effectiveMergeVerdict(it)
			if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
				ready = append(ready, it)
			}
		}
		var gatesByKey map[string]*github.PRGate
		if len(ready) > 0 {
			gatesByKey = s.fetchPRGates(wctx, wsByID, ready, 35*time.Second)
		}
		dctx, dcancel := context.WithTimeout(ctx, 60*time.Second)
		defer dcancel()
		s.reconcileMergeQueueDiscord(dctx, wsByID, rawItems, gatesByKey)
		hctx, hcancel := context.WithTimeout(ctx, 45*time.Second)
		defer hcancel()
		s.herdConflictedPRs(hctx, wsByID)
	}
	warm()
	t := time.NewTicker(2 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			warm()
		}
	}
}

// followUpView is one rendered Frontier Follow-up Q&A drawer on a Merge Ready scorecard.
type followUpView struct {
	RunID         int64
	RunURL        string
	ShortQuestion string
	Question      string
	AskedBy       string
	Model         string
	Status        string // "running", "queued", "done", "failed", "stopped"
	StatusTone    string // "ok", "warn", "bad", "muted"
	AnswerHTML    template.HTML
	CreatedAt     time.Time
}

// mergeCard is one pull request scorecard on the Merge Ready dashboard (and feeds low-noise Discord alerts).
type mergeCard struct {
	WorkspaceID         int64
	WorkspaceName       string
	WorkspacePath       string
	RepoShort           string
	RepoFilterURL       string
	Number              int
	Title               string
	Author              string
	AuthorDiscord       string // parsed from PR body ("Discord: ...") or recent PRs by same author
	AuthorDiscordID     string // resolved Discord snowflake for clickable <@id> mention (non-pinging)
	AuthorStanding      string // e.g. "First-time contributor", "Contributor", "Org member"
	AuthorHistory       string // concise author context from explore.summary, if present
	PRURL               string
	CaseURL             string
	ValuePropURL        string
	RunURL              string
	LatestRunID         int64
	RunCount            int
	HeadSHA             string
	ShortSHA            string
	ReviewedSHA         string
	Stale               bool // true when PR head_sha moved past the last completed review SHA
	Additions           int
	Deletions           int
	FileCount           int
	Files               []touchedFile
	Touches             []string // concise subsystems touched, e.g. ["helios", "selene", "tests"]
	Labels              []string
	LabelChips          []labelChip
	Priority            string // "P0", "P1", "P2", "P3", ""
	PriorityRank        int    // 0..3 for P0..P3, 99 for none
	PriorityTone        string
	PriorityLabel       string
	PriorityFilterURL   string
	Verdict             string // "ready", "changes_requested", "do_not_merge", "other"
	VerdictLabel        string
	MergeRisk           string // raw risk key ("low", "medium_high", etc.)
	MergeRiskLabel      string // formatted human label ("Low", "Medium-High", "High")
	MergeRiskTone       string // "risk-low", "risk-med", "risk-high"
	MergeRiskConfidence string
	MergeRiskNote       string
	FinalModel          string
	ModelsSummary       string
	ModelChips          []modelChip
	SuperModelLabel     string // workflow's configured Super Agent model (for the Frontier Review button)
	CanSuperReview      bool
	AlreadySuper        bool
	CanFollowUp         bool
	FollowUps           []followUpView
	CanSendToTest       bool
	TestHardwareHint    string
	GitHubBlocked       bool
	CIAwaitingApproval  bool
	CIFailed            bool
	HasConflicts        bool
	MaintainerCanModify bool
	CanPush             bool
	RebaseRequested     bool
	CIURL               string
	GitHubGatePills     []gatePill
	PurposePlain        string // 2-line plain-English purpose of the PR
	AssessmentLine      string // e.g. "gemini-4-neon reviewed, ready to merge"
	HasTests                bool
	ShowExperimentalTesting bool
	TestRecommended         bool
	TestRecommendationHTML  template.HTML
	TestOutcome             string // "passed", "failed", "running", "recommended", ""
	TestAlreadyPassed       bool
	TestFailed              bool
	ActiveTestRunID         int64
	ActiveTestRunURL        string
	ActiveTestRunStatus     string
	TestRunID               int64
	TestRunURL              string
	TestState               string
	TestStateTone           string // "ok", "bad", "warn", "muted"
	TestHTML                template.HTML
	Findings            []findingStat
	BlockersCount       int
	BlockersHTML        template.HTML
	ShouldFixCount      int
	ShouldFixHTML       template.HTML
	SimplifyCount       int
	SimplifyHTML        template.HTML
	NitsCount           int
	NitsHTML            template.HTML
	Bullets             []string
	BackgroundHTML      template.HTML
	RecommendationHTML  template.HTML
	FullSummary         string
	FullSummaryHTML     template.HTML
	ValuePropHTML       template.HTML
	HasValueProp        bool
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ReviewedAt          time.Time
}

var (
	mdBoldRE       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	mdLinkRE       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	htmlTagRE      = regexp.MustCompile(`<[^>]+>`)
	detailsSummary = regexp.MustCompile(`(?is)<details[^>]*>\s*<summary[^>]*>(.*?)</summary>`)
	detailsClose   = regexp.MustCompile(`(?i)</details>`)
	postRiskRE     = regexp.MustCompile(`(?i)Merge\s+Risk\s*:?\s*(Low|Medium[- ]High|Medium|High)\b`)
	findingPairRE  = regexp.MustCompile(`(?i)(Blockers|Should\s*fix|Subtract\s*/?\s*Simplify|Nits)\s*:\s*(\d+)`)
)

// labelTone classifies a GitHub label into a semantic GitHub-like pill color class.
func labelTone(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case low == "priority:p0" || low == "priority:p1" || low == "p0" || low == "p1":
		return "prio-p1"
	case low == "priority:p2" || low == "p2":
		return "prio-p2"
	case low == "priority:p3" || low == "p3":
		return "prio-p3"
	case low == "bug" || strings.HasPrefix(low, "bug:") || low == "regression":
		return "bug"
	case low == "enhancement" || low == "feature":
		return "feat"
	case low == "performance" || low == "perf":
		return "perf"
	case low == "documentation" || low == "docs":
		return "docs"
	case low == "experimental":
		return "exp"
	case strings.HasPrefix(low, "area:"):
		return "area"
	case strings.HasPrefix(low, "model:"):
		return "model"
	case strings.HasPrefix(low, "triage:"):
		return "triage"
	default:
		return "neutral"
	}
}

func extractPriority(labels []string) (badge string, rank int, tone, exactLabel string) {
	rank = 99
	for _, l := range labels {
		low := strings.ToLower(strings.TrimSpace(l))
		switch low {
		case "priority:p0", "p0":
			return "P0", 0, "prio-p1", l
		case "priority:p1", "p1":
			if 1 < rank {
				badge, rank, tone, exactLabel = "P1", 1, "prio-p1", l
			}
		case "priority:p2", "p2":
			if 2 < rank {
				badge, rank, tone, exactLabel = "P2", 2, "prio-p2", l
			}
		case "priority:p3", "p3":
			if 3 < rank {
				badge, rank, tone, exactLabel = "P3", 3, "prio-p3", l
			}
		}
	}
	return badge, rank, tone, exactLabel
}

func formatMergeRisk(raw string) (label, tone string) {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case low == "":
		return "", ""
	case low == "low":
		return "Low", "risk-low"
	case low == "medium":
		return "Medium", "risk-med"
	case low == "medium_high" || low == "medium-high" || low == "medium high":
		return "Medium-High", "risk-high"
	case low == "high" || low == "critical":
		return "High", "risk-high"
	default:
		return strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"), "risk-med"
	}
}

// parsePostReviewRisk extracts an explicit post-review "Merge Risk: Low|Medium|High" heading if present.
func parsePostReviewRisk(summary string) string {
	clean := htmlTagRE.ReplaceAllString(summary, "")
	if m := postRiskRE.FindStringSubmatch(clean); len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// parseFindings extracts structured Blockers / Should fix / Subtract/Simplify / Nits counts.
func parseFindings(texts ...string) []findingStat {
	for _, raw := range texts {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		for _, line := range strings.Split(raw, "\n") {
			low := strings.ToLower(line)
			if !strings.Contains(low, "blockers:") {
				continue
			}
			clean := strings.ReplaceAll(line, "**", "")
			matches := findingPairRE.FindAllStringSubmatch(clean, -1)
			if len(matches) == 0 {
				continue
			}
			var stats []findingStat
			for _, m := range matches {
				lbl := strings.TrimSpace(m[1])
				cnt, _ := strconv.Atoi(m[2])
				lowLbl := strings.ToLower(lbl)
				tone := "muted"
				switch {
				case strings.HasPrefix(lowLbl, "blocker"):
					lbl = "Blockers"
					if cnt == 0 {
						tone = "ok"
					} else {
						tone = "bad"
					}
				case strings.HasPrefix(lowLbl, "should"):
					lbl = "Should fix"
					if cnt == 0 {
						tone = "ok"
					} else {
						tone = "warn"
					}
				case strings.HasPrefix(lowLbl, "subtract"):
					lbl = "Simplify"
				case strings.HasPrefix(lowLbl, "nit"):
					lbl = "Nits"
				}
				stats = append(stats, findingStat{Label: lbl, Count: cnt, Tone: tone})
			}
			return stats
		}
	}
	return nil
}

// parseExploreBackground extracts concise Author context and Motivation prose from explore.summary.
func parseExploreBackground(explore string) (authorNote, motivationMD string) {
	if strings.TrimSpace(explore) == "" {
		return "", ""
	}
	var motLines []string
	inMotivation := false
	for _, raw := range strings.Split(explore, "\n") {
		l := strings.TrimSpace(raw)
		if l == "" {
			if inMotivation && len(motLines) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(l, "#") {
			if inMotivation {
				break
			}
			continue
		}
		clean := strings.ReplaceAll(l, "**", "")
		low := strings.ToLower(clean)
		if strings.HasPrefix(low, "author:") && authorNote == "" {
			rest := strings.TrimSpace(clean[len("author:"):])
			if i := strings.Index(rest, "("); i >= 0 {
				if j := strings.LastIndex(rest, ")"); j > i {
					note := strings.TrimSpace(rest[i+1 : j])
					note = strings.ReplaceAll(note, "`", "")
					note = strings.ReplaceAll(note, "; ", " · ")
					if len(note) > 0 && note[0] >= 'a' && note[0] <= 'z' {
						note = strings.ToUpper(note[:1]) + note[1:]
					}
					if len(note) > 160 {
						note = strings.TrimSpace(note[:157]) + "…"
					}
					authorNote = note
				}
			}
			continue
		}
		if strings.HasPrefix(low, "motivation:") {
			inMotivation = true
			// Preserve inline markdown (like `code`) after stripping **Motivation:** prefix.
			idx := strings.Index(l, ":")
			after := ""
			if idx >= 0 {
				after = strings.TrimSpace(strings.TrimPrefix(l[idx+1:], "**"))
			}
			if after != "" {
				motLines = append(motLines, after)
			}
			continue
		}
		if inMotivation {
			if strings.HasPrefix(l, "**") && strings.Contains(l, ":") {
				break
			}
			motLines = append(motLines, l)
		}
	}
	return authorNote, strings.Join(motLines, "\n")
}

// extractRecommendationMD returns the clean opening verdict rationale paragraphs from the review
// summary (stopping cleanly before any <details> block and skipping the findings line / heading).
func extractRecommendationMD(summary, report string) string {
	src := strings.TrimSpace(summary)
	if src == "" {
		src = strings.TrimSpace(report)
	}
	if src == "" {
		return ""
	}
	var paras []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			paras = append(paras, strings.Join(cur, " "))
			cur = nil
		}
	}
	for _, raw := range strings.Split(src, "\n") {
		l := strings.TrimSpace(raw)
		low := strings.ToLower(l)
		if strings.HasPrefix(low, "<details") || strings.HasPrefix(low, "<summary") || strings.HasPrefix(low, "</details") {
			break
		}
		if l == "" {
			flush()
			if len(paras) >= 2 {
				break
			}
			continue
		}
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "---") {
			flush()
			if len(paras) > 0 {
				break
			}
			continue
		}
		if strings.Contains(low, "blockers:") && (strings.Contains(low, "should fix:") || strings.Contains(low, "nits:")) {
			flush()
			continue
		}
		if strings.HasPrefix(low, "to opt out") || strings.HasPrefix(low, "have your agent") || strings.HasPrefix(low, "_final review") || strings.HasPrefix(low, "_re-review") {
			continue
		}
		cur = append(cur, l)
	}
	flush()
	return strings.Join(paras, "\n\n")
}

// extractSectionMD extracts the markdown body under one of headings (e.g. "Should Fix", "Nits")
// from a review report, stopping at the next heading of same or higher level. Returns "" when the
// section is absent or only says "None".
func extractSectionMD(report string, headings ...string) string {
	if strings.TrimSpace(report) == "" {
		return ""
	}
	var out []string
	capturing := false
	capLevel := 0
	for _, raw := range strings.Split(report, "\n") {
		t := strings.TrimSpace(raw)
		if strings.HasPrefix(t, "#") {
			lvl := 0
			for lvl < len(t) && t[lvl] == '#' {
				lvl++
			}
			title := strings.TrimSpace(t[lvl:])
			if capturing && lvl <= capLevel {
				break
			}
			if !capturing {
				for _, h := range headings {
					if strings.EqualFold(title, h) || strings.HasPrefix(strings.ToLower(title), strings.ToLower(h)+" ") || strings.HasPrefix(strings.ToLower(title), strings.ToLower(h)+"(") || strings.HasPrefix(strings.ToLower(title), strings.ToLower(h)+":") {
						capturing = true
						capLevel = lvl
						break
					}
				}
			}
			continue
		}
		if capturing {
			out = append(out, raw)
		}
	}
	body := strings.TrimSpace(strings.Join(out, "\n"))
	low := strings.ToLower(strings.Trim(body, ".*-_ "))
	if low == "" || low == "none" || low == "none found" || low == "no items" || low == "n/a" {
		return ""
	}
	return body
}

// plainPurpose distills motivation or review summary prose into a crisp ~2-line plain-English
// description of what the PR does and why, ending cleanly on a sentence boundary.
func plainPurpose(motivationMD, recMD string) string {
	src := strings.TrimSpace(motivationMD)
	if src == "" {
		src = strings.TrimSpace(recMD)
	}
	if src == "" {
		return ""
	}
	// Flatten to clean plain English without markdown noise.
	s := mdLinkRE.ReplaceAllString(src, "$1")
	s = htmlTagRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.Join(strings.Fields(s), " ")
	// Keep at most 2 crisp sentences within ~280 chars.
	sentences := 0
	end := len(s)
	for i := 0; i < len(s); i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && (i+1 == len(s) || s[i+1] == ' ') {
			sentences++
			if sentences == 2 || (sentences == 1 && i >= 160) {
				end = i + 1
				break
			}
		}
	}
	s = strings.TrimSpace(s[:end])
	if r := []rune(s); len(r) > 300 {
		// Trim cleanly on word boundary.
		cut := string(r[:297])
		if sp := strings.LastIndex(cut, " "); sp > 180 {
			cut = cut[:sp]
		}
		s = strings.TrimRight(cut, ",;: ") + "…"
	}
	return s
}

// fileRelevanceTier orders touched files & subsystems from highest blast-radius / most relevant
// first to lowest last:
//   0 = core production code / kernels / runtime subsystems (helios, selene, ignition, b12x, etc.)
//   1 = build, packaging, CI, scripts, config files
//   2 = tests and benchmarks
//   3 = documentation and markdown files
func fileRelevanceTier(path string) int {
	p := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(path), "/"))
	parts := strings.Split(p, "/")
	base := parts[len(parts)-1]
	top := parts[0]

	if top == "docs" || top == "doc" || strings.HasSuffix(base, ".md") || strings.HasSuffix(base, ".rst") || strings.HasPrefix(base, "readme") || strings.HasPrefix(base, "license") {
		return 3
	}
	if top == "tests" || top == "test" || top == "benchmarks" || top == "bench" ||
		strings.Contains(p, "/tests/") || strings.Contains(p, "/test/") ||
		strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.py") || strings.HasSuffix(base, "_test.rs") || strings.HasSuffix(base, "_test.cu") {
		return 2
	}
	if top == ".github" || top == "scripts" || top == "ci" || top == "docker" || top == "cmake" ||
		base == "cargo.toml" || base == "cargo.lock" || base == "pyproject.toml" || base == "setup.py" ||
		base == "makefile" || base == "cmakelists.txt" || strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml") {
		return 1
	}
	return 0
}

// sortFilesByRelevance returns a copy of files ordered most critical / dangerous first (core code
// before build/CI before tests before docs), breaking ties by largest diff then path.
func sortFilesByRelevance(files []store.ItemFile) []store.ItemFile {
	if len(files) <= 1 {
		return files
	}
	out := append([]store.ItemFile(nil), files...)
	slices.SortStableFunc(out, func(a, b store.ItemFile) int {
		if ta, tb := fileRelevanceTier(a.Path), fileRelevanceTier(b.Path); ta != tb {
			return ta - tb
		}
		da, db := a.Additions+a.Deletions, b.Additions+b.Deletions
		if da != db {
			return db - da
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

// summarizeTouches derives concise subsystem / area names (e.g. "helios", "selene", "ignition",
// "b12x/moe", "tests", "docs") ordered from highest risk / most relevant first.
func summarizeTouches(files []store.ItemFile) []string {
	if len(files) == 0 {
		return nil
	}
	type touchItem struct {
		name string
		tier int
		diff int
	}
	byName := map[string]*touchItem{}
	var order []string
	record := func(name string, tier, diff int) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if cur, ok := byName[name]; ok {
			if tier < cur.tier {
				cur.tier = tier
			}
			cur.diff += diff
			return
		}
		byName[name] = &touchItem{name: name, tier: tier, diff: diff}
		order = append(order, name)
	}
	for _, f := range files {
		p := strings.TrimPrefix(strings.TrimSpace(f.Path), "/")
		parts := strings.Split(p, "/")
		if len(parts) == 0 || parts[0] == "" {
			continue
		}
		tier := fileRelevanceTier(p)
		diff := f.Additions + f.Deletions
		top := parts[0]
		switch {
		case len(parts) == 1:
			record(top, tier, diff)
		case top == "flashinfer" && len(parts) >= 4 && parts[1] == "experimental":
			record(parts[2]+"/"+parts[3], tier, diff)
		case top == "flashinfer" && len(parts) >= 3 && parts[1] == "experimental":
			record(parts[2], tier, diff)
		case (top == "flashinfer" || top == "src" || top == "crates" || top == "packages" || top == "python" || top == "internal") && len(parts) >= 2:
			record(parts[1], tier, diff)
		case top == "tests" || top == "test":
			record("tests", tier, diff)
		case top == "docs" || top == "doc":
			record("docs", tier, diff)
		case top == ".github":
			record("ci/github", tier, diff)
		default:
			record(top, tier, diff)
		}
	}
	slices.SortStableFunc(order, func(a, b string) int {
		ia, ib := byName[a], byName[b]
		if ia.tier != ib.tier {
			return ia.tier - ib.tier
		}
		if ia.diff != ib.diff {
			return ib.diff - ia.diff
		}
		return strings.Compare(a, b)
	})
	if len(order) > 6 {
		order = order[:6]
	}
	return order
}

// workspaceTestingHardware resolves enabled & online test hardware for a workspace's dedicated
// Testing canvas (checking machine filters on any Agent/TestRun nodes in g; if none filter
// specific machines, all enabled & online workspace machines qualify).
func (s *Server) workspaceTestingHardware(ws *store.Workspace, g workflow.Graph) []string {
	views, err := s.machineViews(ws)
	if err != nil || len(views) == 0 {
		return nil
	}
	allowedSet := map[int64]bool{}
	hasFilter := false
	for _, n := range g.Nodes {
		switch n.Type {
		case workflow.Agent:
			if a, err := s.agentSettings(n, workflow.Testing); err == nil && len(a.Machines) > 0 {
				hasFilter = true
				for _, id := range a.Machines {
					allowedSet[id] = true
				}
			}
		case workflow.TestRun:
			if ts, err := workflow.SettingsOf(n, workflow.DefaultTestRun()); err == nil && ts.Machine > 0 {
				hasFilter = true
				allowedSet[ts.Machine] = true
			}
		}
	}
	var online []string
	for _, mv := range views {
		if !mv.Enabled || !mv.Online || mv.Live.Problem != "" {
			continue
		}
		if hasFilter && !allowedSet[mv.ID] {
			continue
		}
		online = append(online, mv.Name)
	}
	return online
}

// workspaceTestNode returns the workflow's Test Engineer (or TestRun) node and its online
// suitable hardware names if configured on ws. Prefers a live dedicated Testing canvas
// (TestRequested event block) first, falling back to legacy PR-canvas Test Engineer nodes.
func (s *Server) workspaceTestNode(ws *store.Workspace) (nodeID string, g workflow.Graph, onlineMachines []string) {
	if evID, tg := s.findTestingEventNode(ws, workflow.TestRequested); evID != "" {
		return evID, tg, s.workspaceTestingHardware(ws, tg)
	}
	_, g, err := s.loadWorkflow(ws, workflow.PR)
	if err != nil {
		return "", workflow.Graph{}, nil
	}
	var target *workflow.Node
	for i := range g.Nodes {
		n := &g.Nodes[i]
		low := strings.ToLower(workflow.DisplayName(*n))
		if n.Type == workflow.Agent && strings.Contains(low, "test engineer") {
			target = n
			break
		}
	}
	if target == nil {
		for i := range g.Nodes {
			if g.Nodes[i].Type == workflow.TestRun {
				target = &g.Nodes[i]
				break
			}
		}
	}
	if target == nil {
		return "", g, nil
	}
	views, err := s.machineViews(ws)
	if err != nil || len(views) == 0 {
		return target.ID, g, nil
	}
	var allowed []int64
	switch target.Type {
	case workflow.Agent:
		if a, err := s.agentSettings(*target, workflow.PR); err == nil {
			allowed = a.Machines
		}
	case workflow.TestRun:
		if ts, err := workflow.SettingsOf(*target, workflow.DefaultTestRun()); err == nil && ts.Machine > 0 {
			allowed = []int64{ts.Machine}
		}
	}
	for _, mv := range views {
		if !mv.Enabled || !mv.Online || mv.Live.Problem != "" {
			continue
		}
		if len(allowed) > 0 && !slices.Contains(allowed, mv.ID) {
			continue
		}
		onlineMachines = append(onlineMachines, mv.Name)
	}
	return target.ID, g, onlineMachines
}

// renderMarkdownSafe converts Markdown (including GitHub-style <details><summary> blocks used in
// review summaries) into safe HTML via Goldmark without enabling raw HTML passthrough.
func (s *Server) renderMarkdownSafe(raw string) template.HTML {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	cleaned := detailsSummary.ReplaceAllStringFunc(raw, func(m string) string {
		sub := detailsSummary.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		heading := strings.TrimSpace(htmlTagRE.ReplaceAllString(sub[1], ""))
		if heading == "" {
			return ""
		}
		return "\n\n#### " + heading + "\n\n"
	})
	cleaned = detailsClose.ReplaceAllString(cleaned, "\n")
	var buf bytes.Buffer
	if err := s.md.Convert([]byte(cleaned), &buf); err != nil {
		return template.HTML("<p>" + template.HTMLEscapeString(raw) + "</p>")
	}
	return template.HTML(buf.String())
}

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
// high-signal bullets for Discord cards (stopping cleanly before <details> HTML blocks).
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
		s = htmlTagRE.ReplaceAllString(s, "")
		s = strings.ReplaceAll(s, "**", "")
		s = strings.Join(strings.Fields(s), " ")
		if s == "" {
			return
		}
		if r := []rune(s); len(r) > 260 {
			s = strings.TrimSpace(string(r[:257])) + "…"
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
			low := strings.ToLower(l)
			if strings.HasPrefix(low, "<details") || strings.HasPrefix(low, "<summary") || strings.HasPrefix(low, "</details") {
				break
			}
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "---") || strings.HasPrefix(l, ">") {
				continue
			}
			if strings.Contains(low, "blockers:") && (strings.Contains(low, "should fix:") || strings.Contains(low, "nits:")) {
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
			low := strings.ToLower(l)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "---") || strings.HasPrefix(low, "*(no attempts") {
				continue
			}
			add("Value: " + strings.ReplaceAll(l, "**", ""))
			break
		}
	}
	return bullets
}

func buildModelChips(models []store.ReviewedModel, finalModel, superModel string) ([]modelChip, string) {
	if len(models) == 0 {
		if finalModel == "" {
			return nil, ""
		}
		chip := modelChip{Model: finalModel, Role: "Final review", IsSuper: superModel != "" && strings.EqualFold(finalModel, superModel)}
		return []modelChip{chip}, finalModel
	}
	// Put the adjudication / final review model first so the primary decision maker leads.
	ordered := append([]store.ReviewedModel(nil), models...)
	slices.SortStableFunc(ordered, func(a, b store.ReviewedModel) int {
		score := func(m store.ReviewedModel) int {
			if finalModel != "" && strings.EqualFold(m.Model, finalModel) {
				return 0
			}
			for _, r := range m.Roles {
				low := strings.ToLower(r)
				if strings.Contains(low, "re-review") || strings.Contains(low, "final review") {
					return 1
				}
			}
			return 2
		}
		return score(a) - score(b)
	})
	var chips []modelChip
	var parts []string
	for _, m := range ordered {
		var keyRoles []string
		for _, r := range m.Roles {
			low := strings.ToLower(r)
			if strings.Contains(low, "re-review") || strings.Contains(low, "final review") {
				keyRoles = append(keyRoles, r)
			}
		}
		roleText := ""
		switch {
		case len(keyRoles) > 0:
			roleText = strings.Join(keyRoles, ", ")
			if extra := len(m.Roles) - len(keyRoles); extra > 0 {
				roleText += fmt.Sprintf(" +%d steps", extra)
			}
		case len(m.Roles) == 1:
			roleText = m.Roles[0]
		case len(m.Roles) > 1:
			roleText = fmt.Sprintf("%d review steps", len(m.Roles))
		}
		chips = append(chips, modelChip{
			Model:   m.Model,
			Role:    roleText,
			IsSuper: superModel != "" && strings.EqualFold(m.Model, superModel),
		})
		if roleText != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", m.Model, roleText))
		} else {
			parts = append(parts, m.Model)
		}
	}
	return chips, strings.Join(parts, " · ")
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

func mergeFilterURL(basePath, show, ws, label string) string {
	v := url.Values{}
	if show != "" && show != "ready" {
		v.Set("show", show)
	}
	if ws != "" {
		v.Set("ws", ws)
	}
	if label != "" {
		v.Set("label", label)
	}
	if enc := v.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}

type wsTestInfo struct {
	canTest      bool
	hardwareHint string
}

func prIsStale(headSHA, reviewedSHA string) bool {
	if headSHA == "" || reviewedSHA == "" {
		return false
	}
	shortRev := reviewedSHA
	if len(shortRev) > 7 {
		shortRev = shortRev[:7]
	}
	return !strings.HasPrefix(headSHA, shortRev)
}

// shaMatches reports whether artifactSHA applies to headSHA (empty artifactSHA is treated as
// matching for legacy pre-SHA-stamped records).
func shaMatches(headSHA, artifactSHA string) bool {
	if headSHA == "" || artifactSHA == "" {
		return true
	}
	return !prIsStale(headSHA, artifactSHA)
}

// testOutcomeForItem computes the atomic testing state for it's current commit:
//   - "failed": hardware test_runs failed/errored OR Test Engineer report explicitly reported FAIL on current SHA
//   - "running": Testing canvas workflow run or test_runs row is currently queued/running
//   - "passed": hardware test passed on current SHA
//   - "recommended": durable optional TestRecommendation exists for current SHA (not yet executed)
//   - "": no testing activity or recommendation for current SHA
func testOutcomeForItem(it store.MergeReadyItem) string {
	runState := strings.ToLower(strings.TrimSpace(it.TestRunState))
	reportApplies := strings.TrimSpace(it.TestEngineerReport) != "" && shaMatches(it.HeadSHA, it.TestReportSHA)
	reportOutcome := ""
	if reportApplies {
		reportOutcome = it.TestOutcome
		if reportOutcome == "" {
			reportOutcome = store.ParseTestReportOutcome(it.TestEngineerReport)
		}
	}
	if runState == "failed" || runState == "error" || reportOutcome == "failed" {
		return "failed"
	}
	if it.ActiveTestRunID > 0 || runState == "running" || runState == "queued" {
		return "running"
	}
	if runState == "passed" || reportOutcome == "passed" || reportApplies {
		return "passed"
	}
	if strings.TrimSpace(it.TestRecommendation) != "" && shaMatches(it.HeadSHA, it.TestRecommendationSHA) {
		return "recommended"
	}
	return ""
}

// effectiveMergeVerdict combines the code review verdict with any durable test outcome on the
// current commit so a PR with a failed test outcome can NEVER remain in Ready to merge — it is
// automatically demoted to changes_requested (rework required to address test failures).
func effectiveMergeVerdict(it store.MergeReadyItem) (verdict, label string) {
	verdict, label = parseReviewVerdict(it.ReviewSummary, it.ReviewReport)
	if verdict == "ready" && testOutcomeForItem(it) == "failed" {
		return "changes_requested", "Changes requested (test failed)"
	}
	return verdict, label
}

func (s *Server) buildMergeCard(ws *store.Workspace, it store.MergeReadyItem, superRef workflow.ModelRef, testInfo wsTestInfo) mergeCard {
	verdict, vlabel := effectiveMergeVerdict(it)
	testOutcome := testOutcomeForItem(it)
	stale := prIsStale(it.HeadSHA, it.ReviewedSHA)
	shortSHA := it.HeadSHA
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	prio, prioRank, prioTone, prioLabel := extractPriority(it.Labels)

	// Prefer post-review Merge Risk from the summary if present, falling back to pre-review routing risk.
	rawRisk := it.MergeRisk
	riskLabel, riskTone := formatMergeRisk(it.MergeRisk)
	riskNote := ""
	if it.MergeRiskConfidence != "" {
		riskNote = it.MergeRiskConfidence
	}
	if postRisk := parsePostReviewRisk(it.ReviewSummary); postRisk != "" {
		pLabel, pTone := formatMergeRisk(postRisk)
		if riskLabel != "" && !strings.EqualFold(riskLabel, pLabel) {
			if riskNote != "" {
				riskNote = fmt.Sprintf("pre-review routing: %s (%s)", riskLabel, riskNote)
			} else {
				riskNote = fmt.Sprintf("pre-review routing: %s", riskLabel)
			}
		} else {
			riskNote = ""
		}
		rawRisk, riskLabel, riskTone = strings.ToLower(strings.ReplaceAll(pLabel, "-", "_")), pLabel, pTone
	}

	authorHistory, motivationMD := parseExploreBackground(it.ExploreSummary)
	recMD := extractRecommendationMD(it.ReviewSummary, it.ReviewReport)
	modelChips, modelsSummary := buildModelChips(it.Models, it.FinalModel, superRef.Model)
	findings := parseFindings(it.ReviewSummary, it.ReviewReport)

	var blockersCnt, shouldFixCnt, simplifyCnt, nitsCnt int
	for _, f := range findings {
		switch f.Label {
		case "Blockers":
			blockersCnt = f.Count
		case "Should fix":
			shouldFixCnt = f.Count
		case "Simplify":
			simplifyCnt = f.Count
		case "Nits":
			nitsCnt = f.Count
		}
	}
	blockersMD := extractSectionMD(it.ReviewReport, "Blockers", "Blocking", "Must Fix", "Must-Fix")
	shouldFixMD := extractSectionMD(it.ReviewReport, "Should Fix", "Should-Fix")
	simplifyMD := extractSectionMD(it.ReviewReport, "Subtract / Simplify", "Subtract/Simplify", "Simplification")
	nitsMD := extractSectionMD(it.ReviewReport, "Nits", "Minor / Nits")

	leadModel := it.FinalModel
	if leadModel == "" && len(modelChips) > 0 {
		leadModel = modelChips[0].Model
	}
	verdictPhrase := strings.ToLower(vlabel)
	if stale {
		verdictPhrase = "stale — new commits pushed since review"
	} else if testOutcome == "failed" {
		verdictPhrase = "rework required — hardware test failed on this commit"
	} else if verdict == "ready" && testOutcome == "passed" {
		verdictPhrase = "ready to merge (tests passed)"
	} else if verdict == "ready" && testOutcome == "running" {
		verdictPhrase = "ready to merge (optional tests running)"
	} else if verdict == "ready" && testOutcome == "recommended" {
		verdictPhrase = "ready to merge (optional testing recommended)"
	}
	assessment := vlabel
	if leadModel != "" {
		assessment = fmt.Sprintf("%s reviewed, %s", leadModel, verdictPhrase)
	} else if verdictPhrase != "" {
		assessment = verdictPhrase
	}

	reportApplies := strings.TrimSpace(it.TestEngineerReport) != "" && shaMatches(it.HeadSHA, it.TestReportSHA)
	testRecMD := ""
	if shaMatches(it.HeadSHA, it.TestRecommendationSHA) {
		testRecMD = strings.TrimSpace(it.TestRecommendation)
	}
	hasTests := it.TestRunID > 0 || reportApplies
	testState := ""
	testTone := "muted"
	testRunURL := ""
	if it.TestRunID > 0 {
		testRunURL = fmt.Sprintf("%s/test-runs/%d", ws.Path(), it.TestRunID)
	}
	switch testOutcome {
	case "failed":
		testState, testTone = "Failed · rework needed", "bad"
	case "running":
		testState, testTone = "Running", "warn"
	case "passed":
		testState, testTone = "Passed", "ok"
	case "recommended":
		testState, testTone = "Testing recommended (optional)", "warn"
	}
	testMD := ""
	if reportApplies {
		testMD = strings.TrimSpace(it.TestEngineerReport)
	}
	if testMD == "" && strings.TrimSpace(it.TestRunSummary) != "" {
		testMD = strings.TrimSpace(it.TestRunSummary)
	}
	activeTestRunURL := ""
	if it.ActiveTestRunID > 0 {
		activeTestRunURL = fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), it.ActiveTestRunID)
	}

	valURL := ""
	if it.ValuePropPageUUID != "" {
		valURL = "/p/" + it.ValuePropPageUUID + ".html"
	} else if strings.TrimSpace(it.ValueProp) != "" {
		valURL = fmt.Sprintf("%s/cases/%d/value-proposition", ws.Path(), it.Number)
	}

	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", it.WorkspaceName, it.Number)
	sortedFiles := sortFilesByRelevance(it.Files)
	touchedFiles := make([]touchedFile, 0, len(sortedFiles))
	for _, f := range sortedFiles {
		sum := sha256.Sum256([]byte(f.Path))
		touchedFiles = append(touchedFiles, touchedFile{
			Path:      f.Path,
			Additions: f.Additions,
			Deletions: f.Deletions,
			DiffURL:   prURL + "/files#diff-" + hex.EncodeToString(sum[:]),
		})
	}
	card := mergeCard{
		WorkspaceID:         it.WorkspaceID,
		WorkspaceName:       it.WorkspaceName,
		WorkspacePath:       ws.Path(),
		RepoShort:           discordRepoPrefix(it.WorkspaceName),
		Number:              it.Number,
		Title:               it.Title,
		Author:              it.Author,
		AuthorDiscord:       it.AuthorDiscord,
		AuthorStanding:      formatAuthorStanding(it.Association),
		AuthorHistory:       authorHistory,
		PRURL:               prURL,
		CaseURL:             fmt.Sprintf("%s/cases/%d", ws.Path(), it.Number),
		ValuePropURL:        valURL,
		LatestRunID:         it.LatestRunID,
		RunCount:            it.RunCount,
		HeadSHA:             it.HeadSHA,
		ShortSHA:            shortSHA,
		ReviewedSHA:         it.ReviewedSHA,
		Stale:               stale,
		Additions:           it.Additions,
		Deletions:           it.Deletions,
		FileCount:           len(touchedFiles),
		Files:               touchedFiles,
		Touches:             summarizeTouches(sortedFiles),
		Labels:              it.Labels,
		Priority:            prio,
		PriorityRank:        prioRank,
		PriorityTone:        prioTone,
		PriorityLabel:       prioLabel,
		Verdict:             verdict,
		VerdictLabel:        vlabel,
		MergeRisk:           rawRisk,
		MergeRiskLabel:      riskLabel,
		MergeRiskTone:       riskTone,
		MergeRiskConfidence: it.MergeRiskConfidence,
		MergeRiskNote:       riskNote,
		FinalModel:          it.FinalModel,
		ModelsSummary:       modelsSummary,
		ModelChips:          modelChips,
		CanSendToTest:       testInfo.canTest && it.LatestRunID > 0,
		TestHardwareHint:    testInfo.hardwareHint,
		PurposePlain:            plainPurpose(motivationMD, recMD),
		AssessmentLine:          assessment,
		HasTests:                hasTests,
		ShowExperimentalTesting: hasTests || testRecMD != "" || it.ActiveTestRunID > 0,
		TestRecommended:         testRecMD != "",
		TestRecommendationHTML:  s.renderMarkdownSafe(testRecMD),
		TestOutcome:             testOutcome,
		TestAlreadyPassed:       testOutcome == "passed",
		TestFailed:              testOutcome == "failed",
		ActiveTestRunID:         it.ActiveTestRunID,
		ActiveTestRunURL:        activeTestRunURL,
		ActiveTestRunStatus:     it.ActiveTestRunStatus,
		TestRunID:               it.TestRunID,
		TestRunURL:              testRunURL,
		TestState:               testState,
		TestStateTone:           testTone,
		TestHTML:                s.renderMarkdownSafe(testMD),
		Findings:            findings,
		BlockersCount:       blockersCnt,
		BlockersHTML:        s.renderMarkdownSafe(blockersMD),
		ShouldFixCount:      shouldFixCnt,
		ShouldFixHTML:       s.renderMarkdownSafe(shouldFixMD),
		SimplifyCount:       simplifyCnt,
		SimplifyHTML:        s.renderMarkdownSafe(simplifyMD),
		NitsCount:           nitsCnt,
		NitsHTML:            s.renderMarkdownSafe(nitsMD),
		Bullets:             extractMergeBullets(it.ReviewSummary, it.ReviewReport, it.ValueProp),
		BackgroundHTML:      s.renderMarkdownSafe(motivationMD),
		RecommendationHTML:  s.renderMarkdownSafe(recMD),
		FullSummary:         strings.TrimSpace(it.ReviewSummary),
		FullSummaryHTML:     s.renderMarkdownSafe(it.ReviewSummary),
		ValuePropHTML:       s.renderMarkdownSafe(it.ValueProp),
		HasValueProp:        strings.TrimSpace(it.ValueProp) != "",
		CreatedAt:           it.CreatedAt,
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
	if rawFU := parseFollowUps(it.FollowUpsRaw); len(rawFU) > 0 {
		for _, f := range rawFU {
			status := f.Status
			if (status == "" || status == "running" || status == "queued") && f.RunID > 0 {
				if r, rerr := s.st.WorkflowRun(f.RunID); rerr == nil && r != nil {
					status = r.Status
				}
			}
			tone := "muted"
			switch status {
			case "done":
				tone = "ok"
			case "running", "queued":
				tone = "warn"
			case "failed", "stopped":
				tone = "bad"
			}
			shortQ := strings.Join(strings.Fields(f.Question), " ")
			if r := []rune(shortQ); len(r) > 84 {
				shortQ = string(r[:83]) + "…"
			}
			runURL := ""
			if f.RunID > 0 {
				runURL = fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), f.RunID)
			}
			card.FollowUps = append(card.FollowUps, followUpView{
				RunID:         f.RunID,
				RunURL:        runURL,
				ShortQuestion: shortQ,
				Question:      f.Question,
				AskedBy:       f.AskedBy,
				Model:         f.Model,
				Status:        status,
				StatusTone:    tone,
				AnswerHTML:    s.renderMarkdownSafe(f.Answer),
				CreatedAt:     f.CreatedAt,
			})
		}
	}
	return card
}

// caseValuePropPage serves GET /w/{owner}/{repo}/cases/{number}/value-proposition as a cleanly
// rendered Markdown page for PRs that have a value_proposition case value without a /p/ link.
func (s *Server) caseValuePropPage(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil || strings.TrimSpace(it.ValueProp) == "" {
		http.NotFound(w, r)
		return
	}
	s.publicPage(w, r, fmt.Sprintf("Value Proposition — %s #%d", ws.Name, num), it.ValueProp, fmt.Sprintf("Back to Merge ready: %s%s/merge-ready#pr-%d", s.addressOf(r), ws.Path(), num))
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

// refreshMergeReadyAll handles POST /merge-ready/refresh to immediately sync merged/closed/updated
// PR states from GitHub across all accessible workspaces (~200ms parallel 1-page scan).
func (s *Server) refreshMergeReadyAll(w http.ResponseWriter, r *http.Request) {
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.runMergeReadyRefresh(w, r, "/merge-ready", wss)
}

// refreshMergeReadyWorkspace handles POST /w/{owner}/{repo}/merge-ready/refresh for one workspace.
func (s *Server) refreshMergeReadyWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	s.runMergeReadyRefresh(w, r, ws.Path()+"/merge-ready", []store.Workspace{*ws})
}

func (s *Server) runMergeReadyRefresh(w http.ResponseWriter, r *http.Request, defaultBack string, wss []store.Workspace) {
	back := strings.TrimSpace(r.PostForm.Get("from"))
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") {
		back = defaultBack
	}
	// Strip any stale notice/error query params before appending the fresh sync status.
	if u, err := url.Parse(back); err == nil {
		q := u.Query()
		q.Del("notice")
		q.Del("error")
		u.RawQuery = q.Encode()
		back = u.String()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	closedCnt, updatedCnt := s.syncRecentPRStates(ctx, wss)
	msg := "Up to date with GitHub."
	if closedCnt > 0 || updatedCnt > 0 {
		var parts []string
		if closedCnt > 0 {
			parts = append(parts, fmt.Sprintf("%d merged/closed", closedCnt))
		}
		if updatedCnt > 0 {
			parts = append(parts, fmt.Sprintf("%d updated", updatedCnt))
		}
		msg = "Synced with GitHub: " + strings.Join(parts, ", ") + "."
	}
	sep := "?"
	if strings.Contains(back, "?") {
		sep = "&"
	}
	http.Redirect(w, r, back+sep+"notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) renderMergeReady(w http.ResponseWriter, r *http.Request, single *store.Workspace, allWSS []store.Workspace) {
	q := r.URL.Query()
	filterWS := strings.TrimSpace(q.Get("ws"))
	filterLabel := strings.TrimSpace(q.Get("label"))
	show := strings.TrimSpace(q.Get("show"))
	if show != "all" && show != "changes" && show != "stale" && show != "blocked" && show != "awaiting_ci" {
		show = "ready"
	}

	title := "Merge ready"
	basePath := "/merge-ready"
	if single != nil {
		title = "Merge ready · " + single.Name
		basePath = single.Path() + "/merge-ready"
		filterWS = ""
	}

	wsByID := map[int64]*store.Workspace{}
	superByWS := map[int64]workflow.ModelRef{}
	followUpByWS := map[int64]string{}
	testByWS := map[int64]wsTestInfo{}
	var allIDs []int64
	for i := range allWSS {
		ws := &allWSS[i]
		wsByID[ws.ID] = ws
		allIDs = append(allIDs, ws.ID)
		ref, _ := s.workspaceSuperModel(ws)
		superByWS[ws.ID] = ref
		followUpByWS[ws.ID] = s.findFollowUpEventNode(ws)
		nodeID, _, online := s.workspaceTestNode(ws)
		testByWS[ws.ID] = wsTestInfo{
			canTest:      nodeID != "" && len(online) > 0,
			hardwareHint: strings.Join(online, ", "),
		}
	}

	rawItems, err := s.st.MergeReadyPRs(allIDs)
	if err != nil {
		s.fail(w, err)
		return
	}

	// Fetch live GitHub CI + merge-conflict status (2-min TTL cache, concurrent) ONLY for fresh
	// Autobot-Ready PRs so we never waste maintainer clicks on PRs with conflicts or unrun/failed CI.
	var readyCandidates []store.MergeReadyItem
	for _, it := range rawItems {
		if wsByID[it.WorkspaceID] == nil {
			continue
		}
		verdict, _ := effectiveMergeVerdict(it)
		if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
			readyCandidates = append(readyCandidates, it)
		}
	}
	gatesByKey := s.fetchPRGates(r.Context(), wsByID, readyCandidates, 400*time.Millisecond)

	matchesStatus := func(verdict string, stale, ghBlocked, awaitingCI, hasConflict bool, mode string) bool {
		switch mode {
		case "ready":
			return verdict == "ready" && !stale && !ghBlocked
		case "awaiting_ci":
			return verdict == "ready" && !stale && awaitingCI && !hasConflict
		case "blocked":
			return verdict == "ready" && !stale && ghBlocked && (hasConflict || !awaitingCI)
		case "stale":
			return verdict == "ready" && stale
		case "changes":
			return verdict == "changes_requested"
		default:
			return true
		}
	}
	hasLabel := func(labels []string, want string) bool {
		if want == "" {
			return true
		}
		for _, l := range labels {
			if strings.EqualFold(l, want) {
				return true
			}
		}
		return false
	}

	// Phase 1: compute tab counts, repo counts, and tag facets from the lightweight batch rows
	// (zero scratchpad reads, zero Goldmark rendering on filtered-out PRs).
	var freshReadyCount, awaitingCICount, blockedCount, staleReadyCount, changesCount, allCount int
	repoCounts := map[string]int{}
	repoTotals := map[string]int{}
	labelCounts := map[string]int{}
	type matchedItem struct {
		it          store.MergeReadyItem
		blocked     bool
		awaitingCI  bool
		ciFailed    bool
		hasConflict bool
		maintModify bool
		canPush     bool
		ciURL       string
		pills       []gatePill
	}
	var matched []matchedItem

	for _, it := range rawItems {
		ws := wsByID[it.WorkspaceID]
		if ws == nil {
			continue
		}
		repoTotals[it.WorkspaceName]++
		verdict, _ := effectiveMergeVerdict(it)
		stale := prIsStale(it.HeadSHA, it.ReviewedSHA)
		gateKey := fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)
		prURL := fmt.Sprintf("https://github.com/%s/pull/%d", it.WorkspaceName, it.Number)
		gate := gatesByKey[gateKey]
		if gate != nil && (gate.State == "closed" || gate.Merged || gate.Draft) {
			continue
		}
		ghBlocked, awaitingCI, ciFailed, hasConflict, ciURL, ghPills := evaluatePRGate(gate, prURL)
		maintModify, canPush := false, false
		if gate != nil {
			maintModify, canPush = gate.MaintainerCanModify, gate.CanPush
		}

		if matchesStatus(verdict, stale, ghBlocked, awaitingCI, hasConflict, show) && hasLabel(it.Labels, filterLabel) {
			repoCounts[it.WorkspaceName]++
		}
		if filterWS != "" && !strings.EqualFold(it.WorkspaceName, filterWS) {
			continue
		}
		if hasLabel(it.Labels, filterLabel) {
			allCount++
			if verdict == "ready" && !stale && !ghBlocked {
				freshReadyCount++
			} else if verdict == "ready" && !stale && awaitingCI && !hasConflict {
				awaitingCICount++
			} else if verdict == "ready" && !stale && ghBlocked {
				blockedCount++
			} else if verdict == "ready" && stale {
				staleReadyCount++
			} else if verdict == "changes_requested" {
				changesCount++
			}
		}
		if !matchesStatus(verdict, stale, ghBlocked, awaitingCI, hasConflict, show) {
			continue
		}
		for _, l := range it.Labels {
			labelCounts[l]++
		}
		if !hasLabel(it.Labels, filterLabel) {
			continue
		}
		matched = append(matched, matchedItem{
			it: it, blocked: ghBlocked, awaitingCI: awaitingCI, ciFailed: ciFailed,
			hasConflict: hasConflict, maintModify: maintModify, canPush: canPush,
			ciURL: ciURL, pills: ghPills,
		})
	}

	// Phase 2: enrich & render Markdown ONLY for the PRs actually displayed on this page.
	cards := make([]mergeCard, 0, len(matched))
	for i := range matched {
		m := matched[i]
		it := m.it
		ws := wsByID[it.WorkspaceID]
		_ = s.st.EnrichMergeReadyItem(&it)
		card := s.buildMergeCard(ws, it, superByWS[ws.ID], testByWS[ws.ID])
		card.CanFollowUp = card.AlreadySuper && followUpByWS[ws.ID] != ""
		card.GitHubBlocked = m.blocked
		card.CIAwaitingApproval = m.awaitingCI
		card.CIFailed = m.ciFailed
		card.HasConflicts = m.hasConflict
		card.MaintainerCanModify = m.maintModify
		card.CanPush = m.canPush
		card.RebaseRequested = it.RebaseRequestedSHA != "" && (it.HeadSHA == "" || strings.EqualFold(it.RebaseRequestedSHA, it.HeadSHA))
		card.CIURL = m.ciURL
		card.GitHubGatePills = m.pills
		if card.HasConflicts && card.RebaseRequested {
			card.GitHubGatePills = append(card.GitHubGatePills, gatePill{Label: "Rebase requested", Tone: "warn"})
		}
		if single == nil {
			nextWS := card.WorkspaceName
			if strings.EqualFold(filterWS, card.WorkspaceName) {
				nextWS = ""
			}
			card.RepoFilterURL = mergeFilterURL(basePath, show, nextWS, filterLabel)
		}
		if card.PriorityLabel != "" {
			nextLbl := card.PriorityLabel
			if strings.EqualFold(filterLabel, card.PriorityLabel) {
				nextLbl = ""
			}
			card.PriorityFilterURL = mergeFilterURL(basePath, show, filterWS, nextLbl)
		}
		for _, l := range card.Labels {
			active := strings.EqualFold(filterLabel, l)
			nextLbl := l
			if active {
				nextLbl = ""
			}
			card.LabelChips = append(card.LabelChips, labelChip{
				Name:   l,
				Tone:   labelTone(l),
				Active: active,
				URL:    mergeFilterURL(basePath, show, filterWS, nextLbl),
			})
		}
		cards = append(cards, card)
	}

	// Sort: Priority (P0->P3->none), then fresh before stale, then verdict, then newest updated.
	slices.SortStableFunc(cards, func(a, b mergeCard) int {
		if a.PriorityRank != b.PriorityRank {
			return a.PriorityRank - b.PriorityRank
		}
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

	// Build clickable repo filter chips (cross-repo view only, omitting scratch repos with 0 open reviewed PRs overall).
	var repoChips []filterChip
	if single == nil && len(allWSS) > 1 {
		for _, ws := range allWSS {
			active := strings.EqualFold(filterWS, ws.Name)
			if repoTotals[ws.Name] == 0 && !active {
				continue
			}
			cnt := repoCounts[ws.Name]
			nextWS := ws.Name
			if active {
				nextWS = ""
			}
			repoChips = append(repoChips, filterChip{
				Label:  discordRepoPrefix(ws.Name),
				Value:  ws.Name,
				Count:  cnt,
				Active: active,
				URL:    mergeFilterURL(basePath, show, nextWS, filterLabel),
			})
		}
	}

	// Build clickable tag/priority/type filter chips ordered by Priority -> Type -> Area/Other by frequency.
	var tagChips []filterChip
	for lbl, cnt := range labelCounts {
		if strings.HasPrefix(strings.ToLower(lbl), "triage:") {
			continue // keep toolbar focused on priority, type (bug/enhancement/performance), and area/model tags
		}
		active := strings.EqualFold(filterLabel, lbl)
		nextLbl := lbl
		if active {
			nextLbl = ""
		}
		tagChips = append(tagChips, filterChip{
			Label:  lbl,
			Value:  lbl,
			Count:  cnt,
			Tone:   labelTone(lbl),
			Active: active,
			URL:    mergeFilterURL(basePath, show, filterWS, nextLbl),
		})
	}
	slices.SortStableFunc(tagChips, func(a, b filterChip) int {
		group := func(t string) int {
			switch t {
			case "prio-p1", "prio-p2", "prio-p3":
				return 0
			case "bug", "feat", "perf", "docs", "exp":
				return 1
			case "area":
				return 2
			default:
				return 3
			}
		}
		if ga, gb := group(a.Tone), group(b.Tone); ga != gb {
			return ga - gb
		}
		// Keep priorities strictly ordered P0 -> P1 -> P2 -> P3 regardless of count.
		if group(a.Tone) == 0 {
			return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
		}
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
	})
	if len(tagChips) > 14 {
		// Always keep the currently active label chip visible even if outside top 14.
		kept := tagChips[:14]
		if filterLabel != "" {
			found := false
			for _, tc := range kept {
				if tc.Active {
					found = true
					break
				}
			}
			if !found {
				for _, tc := range tagChips[14:] {
					if tc.Active {
						kept = append(kept, tc)
						break
					}
				}
			}
		}
		tagChips = kept
	}

	data := map[string]any{
		"Title":           title,
		"WS":              single,
		"Workspaces":      allWSS,
		"FilterWS":        filterWS,
		"FilterLabel":     filterLabel,
		"BasePath":        basePath,
		"RefreshURL":      basePath + "/refresh",
		"CurrentURL":      r.URL.RequestURI(),
		"Show":            show,
		"Cards":           cards,
		"FreshReadyCount": freshReadyCount,
		"AwaitingCICount": awaitingCICount,
		"BlockedCount":    blockedCount,
		"StaleReadyCount": staleReadyCount,
		"ChangesCount":    changesCount,
		"AllCount":        allCount,
		"ReadyTabURL":     mergeFilterURL(basePath, "ready", filterWS, filterLabel),
		"AwaitingCITabURL": mergeFilterURL(basePath, "awaiting_ci", filterWS, filterLabel),
		"BlockedTabURL":   mergeFilterURL(basePath, "blocked", filterWS, filterLabel),
		"StaleTabURL":     mergeFilterURL(basePath, "stale", filterWS, filterLabel),
		"ChangesTabURL":   mergeFilterURL(basePath, "changes", filterWS, filterLabel),
		"AllTabURL":       mergeFilterURL(basePath, "all", filterWS, filterLabel),
		"AllReposURL":     mergeFilterURL(basePath, show, "", filterLabel),
		"ClearFiltersURL": mergeFilterURL(basePath, show, "", ""),
		"RepoChips":       repoChips,
		"TagChips":        tagChips,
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

// closePR closes a pull request on GitHub without merging, removes it from the local merge-ready
// queue immediately, and auto-archives any open Discord Merge Queue forum post.
func (s *Server) closePR(w http.ResponseWriter, r *http.Request) {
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
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.gh.ClosePullRequest(ctx, token, ws.Name, num); err != nil {
		redirectWith("error", fmt.Sprintf("Could not close #%d: %v", num, err))
		return
	}
	_ = s.st.MarkItemClosed(ws.ID, num)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("closed pull request #%d", num))
	go s.archiveMergeForumPostWithNote(context.Background(), ws, num, fmt.Sprintf("Closed by **%s** (Autobot)", me(r).Name()))
	redirectWith("notice", fmt.Sprintf("Closed %s #%d.", ws.Name, num))
}

var thinkTagRE = regexp.MustCompile(`(?is)<think>.*?</think>`)

// workspaceReworkModel picks the best available text model on ws for drafting a rework PR comment
// (workflow default agent -> workflow super agent -> first available workspace text model).
func (s *Server) workspaceReworkModel(ws *store.Workspace) (workflow.ModelRef, error) {
	if _, g, err := s.loadWorkflow(ws, workflow.PR); err == nil {
		if g.Defaults.Agent.Set() {
			return g.Defaults.Agent, nil
		}
		if g.Defaults.Super.Set() {
			return g.Defaults.Super, nil
		}
	}
	avail, err := s.st.AvailableModels(ws.ID)
	if err != nil {
		return workflow.ModelRef{}, err
	}
	for _, m := range avail {
		if m.Text && m.Model != "" {
			return workflow.ModelRef{Provider: m.ProviderID, Model: m.Model}, nil
		}
	}
	return workflow.ModelRef{}, errors.New("no text LLM model is configured on this workspace to draft the re-work comment")
}

// draftReworkComment asks Autobot's LLM to translate a maintainer's short instruction (e.g.
// "Fix the nits") together with the PR's review report into a clear, concrete, actionable GitHub
// PR comment written under Autobot's own name.
func (s *Server) draftReworkComment(ctx context.Context, ws *store.Workspace, it *store.MergeReadyItem, directive string) (string, string, error) {
	ref, err := s.workspaceReworkModel(ws)
	if err != nil {
		return "", "", err
	}
	var ctxBuf strings.Builder
	fmt.Fprintf(&ctxBuf, "Repository: %s\nPull Request: #%d — %s\nAuthor: %s\n", ws.Name, it.Number, it.Title, it.Author)
	if it.HeadSHA != "" {
		short := it.HeadSHA
		if len(short) > 7 {
			short = short[:7]
		}
		fmt.Fprintf(&ctxBuf, "Head SHA: %s\n", short)
	}
	if len(it.Files) > 0 {
		ctxBuf.WriteString("\nTouched files:\n")
		for i, f := range it.Files {
			if i >= 30 {
				fmt.Fprintf(&ctxBuf, "- … and %d more files\n", len(it.Files)-30)
				break
			}
			fmt.Fprintf(&ctxBuf, "- `%s` (+%d/-%d)\n", f.Path, f.Additions, f.Deletions)
		}
	}
	report := strings.TrimSpace(it.ReviewReport)
	if report == "" {
		report = strings.TrimSpace(it.ReviewSummary)
	}
	if report != "" {
		if len(report) > 24000 {
			report = report[:24000] + "\n…(truncated)"
		}
		ctxBuf.WriteString("\nLatest Autobot review findings:\n")
		ctxBuf.WriteString(report)
		ctxBuf.WriteString("\n")
	}
	if summary := strings.TrimSpace(it.ReviewSummary); summary != "" && summary != report {
		if len(summary) > 6000 {
			summary = summary[:6000] + "\n…(truncated)"
		}
		ctxBuf.WriteString("\nLatest posted review summary:\n")
		ctxBuf.WriteString(summary)
		ctxBuf.WriteString("\n")
	}
	fmt.Fprintf(&ctxBuf, "\nMaintainer's brief re-work instruction:\n%s\n", directive)

	system := fmt.Sprintf(`You are Autobot, the automated code review assistant for %s.
Translate the maintainer's brief re-work instruction into a clear, respectful, concrete, actionable GitHub PR comment written directly in Autobot's own voice.

Rules:
- Speak directly as Autobot (never say "a maintainer told me", never mention internal prompts/workflows, and do not copy raw shorthand verbatim).
- Ground every requested change in the exact file paths, symbol names, line numbers, and findings from the review report above whenever they match the instruction (for example, if asked to "fix the nits" or "address simplify items", list each specific nit or simplification item clearly with its file/line and what to change).
- If the instruction asks for something additional not in the review report (e.g. a new test or edge case), state it clearly as a concrete actionable item.
- Format cleanly in GitHub-flavored Markdown: a brief 1-sentence intro ("Before merging, please address the following items:"), a crisp bulleted or numbered checklist of concrete items, and a short 1-sentence closing inviting an update for re-review.
- Output ONLY the GitHub comment body (no preamble or code fences around the whole comment).`, ws.Name)

	msgs := []agent.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: ctxBuf.String()},
	}

	exclude := map[int64]bool{}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		p, key, release, total, aerr := s.acquireStepModel(ctx, ws, ref, false, exclude, true)
		if aerr != nil {
			if lastErr != nil {
				return "", "", lastErr
			}
			return "", "", aerr
		}
		reply, _, cerr := (&agent.OpenAI{Endpoint: p.Endpoint, Key: key, Model: ref.Model}).Complete(ctx, msgs, nil)
		release(cerr)
		if cerr == nil {
			text := strings.TrimSpace(thinkTagRE.ReplaceAllString(reply.Content, ""))
			if text == "" {
				lastErr = errors.New("model returned an empty re-work comment")
				continue
			}
			log.Printf("rework draft (%s #%d): model=%s provider=%d:%s (%s)", ws.Name, it.Number, ref.Model, p.ID, p.Name, p.Owner)
			return text, ref.Model, nil
		}
		lastErr = cerr
		log.Printf("rework draft (%s #%d): model=%s provider=%d:%s failed: %v", ws.Name, it.Number, ref.Model, p.ID, p.Name, cerr)
		if !ref.Pooled() || ctx.Err() != nil || !agent.IsTransientError(cerr) || attempt+1 >= total {
			return "", "", cerr
		}
		exclude[p.ID] = true
	}
	return "", "", fmt.Errorf("could not draft re-work comment: %w", lastErr)
}

// requestReworkPR translates a maintainer's brief re-work instruction via Autobot's LLM into a
// concrete, actionable GitHub PR comment grounded in the review findings and posts it as Autobot.
func (s *Server) requestReworkPR(w http.ResponseWriter, r *http.Request) {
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
	note := strings.TrimSpace(r.PostForm.Get("note"))
	if note == "" {
		redirectWith("error", "Enter a brief instruction telling Autobot what needs re-work (e.g. \"Fix the nits\").")
		return
	}
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil {
		redirectWith("error", fmt.Sprintf("Could not load PR #%d context: %v", num, err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
	defer cancel()
	body, modelUsed, err := s.draftReworkComment(ctx, ws, it, note)
	if err != nil {
		redirectWith("error", fmt.Sprintf("Autobot could not draft the re-work comment for #%d: %v", num, err))
		return
	}
	if _, _, err := s.gh.Comment(ctx, token, ws.Name, num, body); err != nil {
		redirectWith("error", fmt.Sprintf("Could not post rework request on #%d: %v", num, err))
		return
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "rework_request", body, "rework")
	if it.HeadSHA != "" {
		_ = s.st.SetCaseValue(it.CaseUUID, "rework_request_sha", it.HeadSHA, "rework")
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", it.HeadSHA, "merge_ready")
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("requested re-work on pull request #%d (Autobot drafted via %s)", num, modelUsed))
	go s.removeMergeForumPost(context.Background(), ws, num, "", fmt.Sprintf("Re-work requested by **%s** (Autobot)", me(r).Name()))
	redirectWith("notice", fmt.Sprintf("Autobot drafted and posted the re-work request on %s #%d.", ws.Name, num))
}

// askAuthorToRebase posts a crisp, 1-click Autobot comment asking the PR author to rebase onto the
// base branch to resolve merge conflicts, and records the head_sha so the dashboard reflects the
// "Rebase requested" status badge without duplicate pings.
func (s *Server) askAuthorToRebase(w http.ResponseWriter, r *http.Request) {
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
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil {
		redirectWith("error", fmt.Sprintf("Could not load PR #%d: %v", num, err))
		return
	}
	baseRef := strings.TrimSpace(it.BaseRef)
	if baseRef == "" {
		baseRef = "main"
	}
	body := rebaseRequestComment(it.Author, baseRef)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, _, err := s.gh.Comment(ctx, token, ws.Name, num, body); err != nil {
		redirectWith("error", fmt.Sprintf("Could not post rebase request on #%d: %v", num, err))
		return
	}
	shaMark := it.HeadSHA
	if shaMark == "" {
		shaMark = "requested"
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "rebase_requested_sha", shaMark, "rebase")
	_ = s.st.SetCaseValue(it.CaseUUID, "rebase_requested_at", s.clockNow().UTC().Format(time.RFC3339), "rebase")
	if it.HeadSHA != "" {
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", it.HeadSHA, "merge_ready")
	}
	go s.sendAuthorDiscordDM(context.Background(), ws, it.Author, it.AuthorDiscord, "", rebaseRequestDM(ws.Name, num, it.Title, baseRef))
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("asked @%s to rebase pull request #%d onto %s", it.Author, num, baseRef))
	go s.removeMergeForumPost(context.Background(), ws, num, "", fmt.Sprintf("Asked @%s to rebase (%s)", it.Author, me(r).Name()))
	redirectWith("notice", fmt.Sprintf("Asked @%s to rebase %s #%d onto %s.", it.Author, ws.Name, num, baseRef))
}

// sendPRToTesting kicks off the workspace's Test Engineer (or test) workflow step on a PR,
// preserving all completed upstream steps from its latest completed PR workflow run.
func (s *Server) sendPRToTesting(w http.ResponseWriter, r *http.Request) {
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
	// Prefer the dedicated Testing canvas (Test Requested event block) when live and linked;
	// fall back to legacy mid-graph PR Test Engineer cloning only for unmigrated workspaces.
	if evID, tg := s.findTestingEventNode(ws, workflow.TestRequested); evID != "" {
		online := s.workspaceTestingHardware(ws, tg)
		if len(online) == 0 {
			redirectErr("No suitable testing hardware is currently online for this workspace.")
			return
		}
		note := strings.TrimSpace(r.PostForm.Get("note"))
		id, terr := s.startTestingWorkflow(r.Context(), ws, evID, num, note, me(r).Username, me(r))
		if terr != nil {
			redirectErr(terr.Error())
			return
		}
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("sent pull request #%d to Testing workflow (run #%d)", num, id))
		http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), id), http.StatusSeeOther)
		return
	}
	testNodeID, curG, onlineMachines := s.workspaceTestNode(ws)
	if testNodeID == "" {
		redirectErr("No Testing workflow (Test Requested) or Test Engineer step is configured for this workspace.")
		return
	}
	if len(onlineMachines) == 0 {
		redirectErr("No suitable testing hardware is currently online for this workspace.")
		return
	}
	it, err := s.st.MergeReadyPR(ws.ID, num)
	if err != nil || it.LatestRunID == 0 {
		redirectErr(fmt.Sprintf("No completed review run found for PR #%d to send to testing.", num))
		return
	}
	src, err := s.st.WorkflowRun(it.LatestRunID)
	if err != nil {
		redirectErr(fmt.Sprintf("Could not load source run #%d: %v", it.LatestRunID, err))
		return
	}
	srcSteps, err := s.st.WorkflowSteps(src.ID)
	if err != nil {
		redirectErr(err.Error())
		return
	}
	rawGraph, err := json.Marshal(curG)
	if err != nil {
		redirectErr(err.Error())
		return
	}
	downstream := curG.ReachableFrom(testNodeID)
	steps := make(map[string]store.WorkflowStep, len(curG.Nodes))
	for _, n := range curG.Nodes {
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
		Kind:        workflow.PR,
		EventNode:   src.EventNode,
		Item:        num,
		HeadSHA:     it.HeadSHA,
		DryRun:      false,
		Graph:       string(rawGraph),
		Status:      status,
		Note:        fmt.Sprintf("Sent to testing by %s from Merge Ready dashboard", me(r).Name()),
	}
	id, err := s.st.StartClonedWorkflowRun(run, steps)
	if err != nil {
		k.mu.Unlock()
		redirectErr(err.Error())
		return
	}
	if free {
		k.take(id, p)
	}
	k.mu.Unlock()
	if free {
		go s.startQueued(id)
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("sent pull request #%d to testing (run #%d)", num, id))
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), id), http.StatusSeeOther)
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
	steering := strings.TrimSpace(r.PostForm.Get("steering"))
	newRunID, err := s.startSuperReviewForPR(r.Context(), ws, num, me(r).Username, steering)
	if err != nil {
		redirectErr(err.Error())
		return
	}
	if it, ierr := s.st.MergeReadyPR(ws.ID, num); ierr == nil && it != nil && it.HeadSHA != "" {
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "super:"+it.HeadSHA, "merge_ready")
	}
	go s.removeMergeForumPost(context.Background(), ws, num, "", fmt.Sprintf("Frontier Review started by **%s** — awaiting results", me(r).Name()))
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), newRunID), http.StatusSeeOther)
}

// triggerMergeReadyFollowUp handles POST /w/{owner}/{repo}/merge-ready/{number}/followup by
// launching the workspace's canvas-configured PR Follow-up workflow with {run:question} and
// {run:requested_by}, appending an additive drawer on the Merge Ready scorecard without overwriting
// the existing review or posting to GitHub.
func (s *Server) triggerMergeReadyFollowUp(w http.ResponseWriter, r *http.Request) {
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
	question := strings.TrimSpace(r.PostForm.Get("question"))
	if question == "" {
		redirectWith("error", "Enter a follow-up question to investigate.")
		return
	}
	if len(question) > 4000 {
		redirectWith("error", "Follow-up question is limited to 4000 characters.")
		return
	}
	eventNode := s.findFollowUpEventNode(ws)
	if eventNode == "" {
		redirectWith("error", "No linked PR Follow-up block is configured on this workspace's live Pull Request workflow canvas.")
		return
	}
	newRunID, err := s.startPRFollowUpWorkflow(r.Context(), ws, eventNode, num, question, me(r).Username, me(r))
	if err != nil {
		redirectWith("error", err.Error())
		return
	}
	if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
		superRef, _ := s.workspaceSuperModel(ws)
		_ = s.upsertFollowUp(c.UUID, eventNode, frontierFollowUp{
			RunID:     newRunID,
			Question:  question,
			AskedBy:   me(r).Username,
			Model:     superRef.Model,
			Status:    "running",
			CreatedAt: s.clockNow().UTC(),
		})
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("asked Frontier follow-up on pull request #%d (run #%d)", num, newRunID))
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), newRunID), http.StatusSeeOther)
}

// startSuperReviewForPR finds the latest completed PR review run on (ws, num) and triggers a fast
// Super Agent re-adjudication using the workflow's configured Super Agent model and optional steering.
func (s *Server) startSuperReviewForPR(ctx context.Context, ws *store.Workspace, num int, requestedBy, steering string) (int64, error) {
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
	// Prefer a completed non-NoTools review agent linked from PRSuperReview (in src's graph or current
	// graph), then named Final review / Re-review / Review summary, then the last completed review agent
	// feeding a Post step (handles older runs whose graph predated the PRSuperReview block).
	curEscID := ""
	for _, n := range curG.Nodes {
		if n.Type == workflow.PRSuperReview {
			curEscID = n.ID
			break
		}
	}
	var srcReach, curReach map[string]bool
	if escID != "" {
		srcReach = g.ReachableFrom(escID)
	}
	if curEscID != "" {
		curReach = curG.ReachableFrom(curEscID)
	}
	nodeByID := map[string]workflow.Node{}
	for _, n := range g.Nodes {
		nodeByID[n.ID] = n
	}
	feedsPost := map[string]bool{}
	for _, e := range g.Links {
		if dst, ok := nodeByID[e.To]; ok && dst.Type == workflow.Post {
			feedsPost[e.From] = true
		}
	}

	var bestNamed, bestPostFeed, bestAny string
	var bestAnyRun int64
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
		if srcReach[n.ID] || curReach[n.ID] {
			targetID = n.ID
			break
		}
		low := strings.ToLower(workflow.DisplayName(n))
		if strings.Contains(low, "re-review") || strings.Contains(low, "final review") || strings.Contains(low, "review summary") {
			bestNamed = n.ID
		}
		if feedsPost[n.ID] {
			bestPostFeed = n.ID
		}
		if st.AgentRun > bestAnyRun && !strings.Contains(low, "explore") && !strings.Contains(low, "malicious") && !strings.Contains(low, "value proposition") {
			bestAny = n.ID
			bestAnyRun = st.AgentRun
		}
	}
	if targetID == "" {
		switch {
		case bestNamed != "":
			targetID = bestNamed
		case bestPostFeed != "":
			targetID = bestPostFeed
		case bestAny != "":
			targetID = bestAny
		}
	}
	if targetID == "" {
		return 0, fmt.Errorf("could not locate the review step on run #%d to escalate", src.ID)
	}
	return s.launchSuperReviewSteered(ctx, ws, src, g, escID, targetID, superRef, requestedBy, steering)
}

// matchingMergeForumTags resolves optional forum tag IDs matching repo, status ("ready"/"merged"),
// risk ("low"/"medium-high"), priority (P0-P3), and PR type labels (bug/enhancement/performance/docs)
// on the Action-Only Merge Queue forum. Unmatched names are ignored, capped at Discord's 5-tag limit.
func matchingMergeForumTags(ctx context.Context, b *discord.Bot, forumID, wsName, statusTag string, card mergeCard) []string {
	avail, err := b.ForumTags(ctx, forumID)
	if err != nil || len(avail) == 0 {
		return nil
	}
	repo := discordRepoPrefix(wsName)
	want := []string{repo, wsName}
	switch statusTag {
	case "ready":
		switch {
		case card.HasConflicts:
			want = append(want, "needs-rebase", "rebase", "conflicts", "merge-conflict")
		case card.CIAwaitingApproval:
			want = append(want, "needs-ci", "pending-ci", "ci-approval", "awaiting-ci")
		default:
			want = append(want, "ready-to-merge", "ready", "merge-ready")
		}
	case "merged":
		want = append(want, "merged", "archived", "done")
	}
	switch strings.ToLower(strings.TrimSpace(card.MergeRisk)) {
	case "low":
		want = append(want, "low-risk", "low")
	case "medium":
		want = append(want, "medium-risk", "medium")
	case "medium_high", "high", "medium-high":
		want = append(want, "medium-high", "high-risk", "medium_high")
	}
	if card.Priority != "" {
		want = append(want, card.Priority, "priority:"+card.Priority)
	}
	for _, l := range card.Labels {
		low := strings.ToLower(strings.TrimSpace(l))
		switch low {
		case "bug", "enhancement", "feature", "performance", "perf", "documentation", "docs":
			want = append(want, l, low)
		}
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

// upsertMergeForumPost opens (or edits in place) a PR's Action-Only Merge Queue forum post on
// Discord iff the PR is fresh, Ready to Merge, and not blocked on GitHub (no conflicts, CI done).
// Returns status "created", "updated", "skipped", or "removed".
func (s *Server) upsertMergeForumPost(ctx context.Context, ws *store.Workspace, it store.MergeReadyItem, gate *github.PRGate, fromReviewRun bool) (string, error) {
	forumID, _, _, _ := s.mergeQueueConfig(ws.ID)
	if forumID == "" {
		return "skipped", nil
	}
	b, _ := s.bot(ws)
	if b == nil {
		return "skipped", nil
	}
	if s.facts(ctx, ws).private {
		return "skipped", nil
	}
	verdict, _ := effectiveMergeVerdict(it)
	stale := prIsStale(it.HeadSHA, it.ReviewedSHA)
	if verdict == "ready" && !stale && (gate == nil || gateMergeableUnknown(gate)) {
		// Never guess 🟢 Green / 🟡 Yellow when GitHub's live CI/conflict gate could not be resolved yet.
		return "skipped", nil
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, it.Number)
	ghBlocked, awaitingCI, ciFailed, hasConflict, ciURL, ghPills := evaluatePRGate(gate, prURL)

	vals, _ := s.st.CaseValues(it.CaseUUID)
	hasActivePost := vals["merge_ready:forum_post"] != "" && vals["merge_ready:archived"] != "1"
	dismissed := vals["merge_ready:dismissed_sha"]

	if fromReviewRun && it.HeadSHA != "" && dismissed == "super:"+it.HeadSHA {
		// Frontier Review just finished on this SHA — clear the temporary in-progress dismissal.
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "", "merge_ready")
		dismissed = ""
	}
	isDismissed := dismissed != "" && it.HeadSHA != "" && (dismissed == it.HeadSHA || dismissed == "super:"+it.HeadSHA)
	rebaseAlreadyRequested := hasConflict && vals["rebase_requested_sha"] != "" && (it.HeadSHA == "" || strings.EqualFold(vals["rebase_requested_sha"], it.HeadSHA))

	// Actionable on Discord right now:
	//   1) 🟢 Ready to merge (fresh, conflict-free, CI completed)
	//   2) 🟡 Pending CI approval (fresh, Autobot-approved, waiting for maintainer to approve Actions)
	//   3) 🔴 Needs rebase (fresh, Autobot-approved, has merge conflicts and author not yet asked to rebase)
	// Excluded while CI is running, already dismissed/rebase-requested for this SHA, or stale.
	actionable := verdict == "ready" && !stale && (!ghBlocked || awaitingCI || hasConflict) && !isDismissed && !rebaseAlreadyRequested
	if !actionable {
		if hasActivePost {
			reason := "No longer needs action"
			if stale {
				reason = "New commits pushed — waiting for re-review"
			} else if rebaseAlreadyRequested {
				reason = "Waiting for author to rebase"
			} else if ghBlocked {
				reason = "CI running on GitHub"
			}
			s.removeMergeForumPost(ctx, ws, it.Number, "", reason)
			return "removed", nil
		}
		return "skipped", nil
	}

	// Ensure full case enrichment (files, explore motivation, findings) before building the card.
	if it.CaseUUID != "" && (len(it.Files) == 0 || it.ExploreSummary == "" || it.ReviewReport == "") {
		_ = s.st.EnrichMergeReadyItem(&it)
	}
	superRef, _ := s.workspaceSuperModel(ws)
	card := s.buildMergeCard(ws, it, superRef, wsTestInfo{})
	card.GitHubBlocked = ghBlocked
	card.CIAwaitingApproval = awaitingCI
	card.CIFailed = ciFailed
	card.HasConflicts = hasConflict
	card.RebaseRequested = rebaseAlreadyRequested
	card.CIURL = ciURL
	card.GitHubGatePills = ghPills
	if card.AuthorDiscord != "" {
		card.AuthorDiscordID = s.resolveDiscordMemberID(ctx, b, forumID, card.AuthorDiscord)
	}

	// Deduplicate by (head_sha | final_model | mode) while an active post exists so state transitions
	// (e.g. Needs Rebase -> Needs CI -> Ready to Merge) update the card & thread title cleanly in place.
	modeTag, titlePrefix := discordMergeModeTag(hasConflict, awaitingCI, ciFailed, gate)
	dedupeKey := discordMergeDedupeKey(card, modeTag)
	isForum := s.isMergeChannelForum(ctx, b, forumID)
	savedCh, savedMsg, _ := strings.Cut(vals["merge_ready:forum_post"], ":")
	// If switching from an old forum channel to a regular #text channel, don't treat an old forum
	// thread ID as an active message in the new text channel.
	if hasActivePost && !isForum && savedCh != forumID {
		hasActivePost = false
	}
	if hasActivePost && vals["merge_ready:notified"] == dedupeKey {
		return "skipped", nil
	}

	msg := s.mergeReadyDiscordMessage(ws, card, "")

	if !isForum {
		// Regular #text channel: edit card in place or send directly to the channel.
		if hasActivePost && savedCh == forumID && savedMsg != "" {
			if err := b.Edit(ctx, forumID, savedMsg, msg); err == nil {
				_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
				return "updated", nil
			}
		}
		posted, err := b.Send(ctx, forumID, msg)
		if err != nil {
			return "", err
		}
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", forumID+":"+posted.ID, "merge_ready")
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "", "merge_ready")
		return "created", nil
	}

	// Forum channel path: apply tags, title, and thread creation/in-place updates.
	tags := matchingMergeForumTags(ctx, b, forumID, ws.Name, "ready", card)
	msg.Tags = tags
	authorPart := ""
	if card.Author != "" {
		authorPart = card.Author + " · "
	}
	title := fmt.Sprintf("%s[%s] %s#%d: %s", titlePrefix, card.RepoShort, authorPart, card.Number, strings.TrimSpace(card.Title))

	if hasActivePost && savedCh != "" && savedMsg != "" {
		if err := b.Edit(ctx, savedCh, savedMsg, msg); err == nil {
			_ = b.UpdateThreadMeta(ctx, savedCh, title, tags)
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
			return "updated", nil
		}
	}

	posted, err := b.CreatePost(ctx, forumID, title, msg)
	if err != nil {
		return "", err
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", posted.Channel+":"+posted.ID, "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", dedupeKey, "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "", "merge_ready")
	return "created", nil
}

func discordMergeModeTag(hasConflict, awaitingCI, ciFailed bool, gate *github.PRGate) (modeTag, titlePrefix string) {
	modeTag = "ready_ok_v16"
	titlePrefix = "🟢 [Merge] "
	switch {
	case hasConflict:
		modeTag = "needs_rebase_v16"
		titlePrefix = "🔴 [Rebase] "
	case awaitingCI:
		modeTag = "needs_ci_v16"
		titlePrefix = "🟡 [Approve CI] "
	case ciFailed:
		modeTag = "ready_ci_fail_v16"
	case gate == nil:
		modeTag = "ready_unknown_v16"
	}
	return modeTag, titlePrefix
}

func discordMergeDedupeKey(card mergeCard, modeTag string) string {
	dedupeKey := card.HeadSHA + "|" + card.FinalModel + "|" + modeTag
	if dedupeKey == "||"+modeTag {
		dedupeKey = strconv.FormatInt(card.LatestRunID, 10) + "|" + modeTag
	}
	return dedupeKey
}

// discordActionTier defines top-to-bottom priority order in Discord #text channels:
// 0 = Green (Ready to Merge, top), 1 = Yellow (Needs CI approval, middle), 2 = Red (Needs Rebase, bottom).
func discordActionTier(hasConflict, awaitingCI bool) int {
	switch {
	case hasConflict:
		return 2
	case awaitingCI:
		return 1
	default:
		return 0
	}
}

// compareDiscordMsgID orders Discord message IDs chronologically (oldest / top-most first).
func compareDiscordMsgID(a, b string) int {
	if ua, errA := strconv.ParseUint(a, 10, 64); errA == nil {
		if ub, errB := strconv.ParseUint(b, 10, 64); errB == nil {
			return cmp.Compare(ua, ub)
		}
	}
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return cmp.Compare(a, b)
}

// workspacesForDiscordMergeChannel returns every workspace configured to post to channelID.
func (s *Server) workspacesForDiscordMergeChannel(channelID string, fallback *store.Workspace) map[int64]*store.Workspace {
	out := map[int64]*store.Workspace{}
	if wss, err := s.st.AllWorkspaces(); err == nil {
		for i := range wss {
			if ch, _, _, _ := s.mergeQueueConfig(wss[i].ID); ch == channelID {
				ws := wss[i]
				out[ws.ID] = &ws
			}
		}
	}
	if len(out) == 0 && fallback != nil {
		out[fallback.ID] = fallback
	}
	return out
}

type orderedDiscordCard struct {
	ws            *store.Workspace
	it            store.MergeReadyItem
	card          mergeCard
	dedupeKey     string
	tier          int
	ciFailed      bool
	savedCh       string
	savedMsg      string
	hasActivePost bool
	prevNotified  string
}

// syncMergeTextChannelOrdered keeps a regular Discord #text channel strictly sorted top-to-bottom:
// Green (Ready to Merge) first, then Yellow (Needs CI approval), then Red (Needs Rebase).
// Existing message slots are edited in place so reordering produces zero deletes and zero unread spam.
func (s *Server) syncMergeTextChannelOrdered(ctx context.Context, channelID string, b *discord.Bot, wsByID map[int64]*store.Workspace, items []store.MergeReadyItem, gatesByKey map[string]*github.PRGate, fromReviewWS int64, fromReviewNum int) syncMergeQueueResult {
	s.mergeDiscordMu.Lock()
	defer s.mergeDiscordMu.Unlock()
	return s.syncMergeTextChannelOrderedLocked(ctx, channelID, b, wsByID, items, gatesByKey, fromReviewWS, fromReviewNum)
}

func (s *Server) botUserID(ctx context.Context, b *discord.Bot) string {
	if b == nil || b.Token == "" {
		return ""
	}
	s.botIDMu.Lock()
	if id := s.botIDByTok[b.Token]; id != "" {
		s.botIDMu.Unlock()
		return id
	}
	s.botIDMu.Unlock()
	mctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	me, err := b.Me(mctx)
	if err != nil || me == nil || me.ID == "" {
		return ""
	}
	s.botIDMu.Lock()
	if s.botIDByTok == nil {
		s.botIDByTok = map[string]string{}
	}
	s.botIDByTok[b.Token] = me.ID
	s.botIDMu.Unlock()
	return me.ID
}

func (s *Server) syncMergeTextChannelOrderedLocked(ctx context.Context, channelID string, b *discord.Bot, wsByID map[int64]*store.Workspace, items []store.MergeReadyItem, gatesByKey map[string]*github.PRGate, fromReviewWS int64, fromReviewNum int) syncMergeQueueResult {
	var res syncMergeQueueResult
	if channelID == "" || b == nil {
		return res
	}
	var desired []orderedDiscordCard
	reservedSlots := map[string]bool{}
	for _, it := range items {
		ws := wsByID[it.WorkspaceID]
		if ws == nil || s.facts(ctx, ws).private {
			continue
		}
		verdict, _ := effectiveMergeVerdict(it)
		stale := prIsStale(it.HeadSHA, it.ReviewedSHA)
		gate := gatesByKey[fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)]
		vals, _ := s.st.CaseValues(it.CaseUUID)
		if verdict == "ready" && !stale && (gate == nil || gateMergeableUnknown(gate)) {
			// Never guess Green/Yellow or evict/resurrect a card when GitHub's live mergeability could not be resolved yet.
			if ch, msgID, _ := strings.Cut(vals["merge_ready:forum_post"], ":"); ch == channelID && msgID != "" {
				reservedSlots[msgID] = true
			}
			continue
		}
		prURL := fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, it.Number)
		ghBlocked, awaitingCI, ciFailed, hasConflict, ciURL, ghPills := evaluatePRGate(gate, prURL)

		hasActivePost := vals["merge_ready:forum_post"] != "" && vals["merge_ready:archived"] != "1"
		dismissed := vals["merge_ready:dismissed_sha"]

		fromReviewRun := fromReviewWS != 0 && it.WorkspaceID == fromReviewWS && it.Number == fromReviewNum
		if fromReviewRun && it.HeadSHA != "" && dismissed == "super:"+it.HeadSHA {
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "", "merge_ready")
			dismissed = ""
		}
		isDismissed := dismissed != "" && it.HeadSHA != "" && (dismissed == it.HeadSHA || dismissed == "super:"+it.HeadSHA)
		rebaseAlreadyRequested := hasConflict && vals["rebase_requested_sha"] != "" && (it.HeadSHA == "" || strings.EqualFold(vals["rebase_requested_sha"], it.HeadSHA))

		actionable := verdict == "ready" && !stale && (!ghBlocked || awaitingCI || hasConflict) && !isDismissed && !rebaseAlreadyRequested
		if !actionable {
			if hasActivePost {
				reason := "No longer needs action"
				if stale {
					reason = "New commits pushed — waiting for re-review"
				} else if rebaseAlreadyRequested {
					reason = "Waiting for author to rebase"
				} else if ghBlocked {
					reason = "CI running on GitHub"
				}
				s.removeMergeForumPostLocked(ctx, ws, it.Number, "", reason)
				res.Removed++
			}
			continue
		}

		if it.CaseUUID != "" && (len(it.Files) == 0 || it.ExploreSummary == "" || it.ReviewReport == "") {
			_ = s.st.EnrichMergeReadyItem(&it)
		}
		superRef, _ := s.workspaceSuperModel(ws)
		card := s.buildMergeCard(ws, it, superRef, wsTestInfo{})
		card.GitHubBlocked = ghBlocked
		card.CIAwaitingApproval = awaitingCI
		card.CIFailed = ciFailed
		card.HasConflicts = hasConflict
		card.RebaseRequested = rebaseAlreadyRequested
		card.CIURL = ciURL
		card.GitHubGatePills = ghPills
		if card.AuthorDiscord != "" {
			card.AuthorDiscordID = s.resolveDiscordMemberID(ctx, b, channelID, card.AuthorDiscord)
		}

		modeTag, _ := discordMergeModeTag(hasConflict, awaitingCI, ciFailed, gate)
		dedupeKey := discordMergeDedupeKey(card, modeTag)
		savedCh, savedMsg, _ := strings.Cut(vals["merge_ready:forum_post"], ":")
		if hasActivePost && savedCh != channelID {
			hasActivePost = false
			savedCh, savedMsg = "", ""
		}
		desired = append(desired, orderedDiscordCard{
			ws:            ws,
			it:            it,
			card:          card,
			dedupeKey:     dedupeKey,
			tier:          discordActionTier(hasConflict, awaitingCI),
			ciFailed:      ciFailed,
			savedCh:       savedCh,
			savedMsg:      savedMsg,
			hasActivePost: hasActivePost,
			prevNotified:  vals["merge_ready:notified"],
		})
	}

	// Sort strictly: Green (0) -> Yellow (1) -> Red (2), then CI Passed before Failed, higher priority, wsID, PR number.
	slices.SortFunc(desired, func(a, b orderedDiscordCard) int {
		if c := cmp.Compare(a.tier, b.tier); c != 0 {
			return c
		}
		if a.ciFailed != b.ciFailed {
			if !a.ciFailed {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.card.PriorityRank, b.card.PriorityRank); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ws.ID, b.ws.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.it.Number, b.it.Number)
	})

	// Gather the actual live non-pinned bot messages currently in this #text channel (1 API call),
	// so any orphaned or duplicate bot cards (from externally merged PRs or transient edit errors)
	// are automatically reused in order or deleted — keeping the channel strictly 1:1 with desired.
	type slotInfo struct {
		id        string
		timestamp time.Time
	}
	seenSlot := map[string]bool{}
	var slots []slotInfo
	if liveMsgs, lerr := b.ListOwnBotMessages(ctx, channelID, s.botUserID(ctx, b)); lerr == nil && len(liveMsgs) > 0 {
		for _, m := range liveMsgs {
			if m.ID != "" && !reservedSlots[m.ID] && !seenSlot[m.ID] {
				seenSlot[m.ID] = true
				slots = append(slots, slotInfo{id: m.ID, timestamp: m.Timestamp})
			}
		}
	} else {
		// Fallback when the channel is empty (or in unit tests where GET /messages returns []).
		for _, d := range desired {
			if d.hasActivePost && d.savedCh == channelID && d.savedMsg != "" && !reservedSlots[d.savedMsg] && !seenSlot[d.savedMsg] {
				seenSlot[d.savedMsg] = true
				slots = append(slots, slotInfo{id: d.savedMsg})
			}
		}
	}
	slices.SortFunc(slots, func(a, b slotInfo) int { return compareDiscordMsgID(a.id, b.id) })

	now := s.clockNow()
	bulkCutoff := now.Add(-13 * 24 * time.Hour)
	deleteSlots := func(toDelete []slotInfo) (deleted int, allDeleted bool) {
		if len(toDelete) == 0 {
			return 0, true
		}
		var bulkIDs, singleIDs []string
		for _, sl := range toDelete {
			if !sl.timestamp.IsZero() && sl.timestamp.After(bulkCutoff) {
				bulkIDs = append(bulkIDs, sl.id)
			} else {
				singleIDs = append(singleIDs, sl.id)
			}
		}
		for len(bulkIDs) >= 2 {
			chunk := bulkIDs
			if len(chunk) > 100 {
				chunk = bulkIDs[:100]
			}
			bulkIDs = bulkIDs[len(chunk):]
			if err := b.BulkDelete(ctx, channelID, chunk); err == nil {
				deleted += len(chunk)
			} else {
				singleIDs = append(chunk, singleIDs...)
			}
		}
		if len(bulkIDs) == 1 {
			singleIDs = append(bulkIDs, singleIDs...)
		}
		for _, id := range singleIDs {
			err := b.Delete(ctx, channelID, id)
			if err == nil {
				deleted++
				continue
			}
			var de *discord.Error
			if errors.As(err, &de) && de.Status == http.StatusNotFound {
				deleted++
			}
		}
		return deleted, deleted == len(toDelete)
	}

	// Find the matching prefix that already sits in the exact desired slot & content so we leave
	// unchanged top cards completely untouched.
	prefixEnd := 0
	for prefixEnd < len(slots) && prefixEnd < len(desired) {
		d := desired[prefixEnd]
		if d.hasActivePost && d.savedCh == channelID && d.savedMsg == slots[prefixEnd].id && d.prevNotified == d.dedupeKey {
			prefixEnd++
			continue
		}
		break
	}

	// Discord strictly rate-limits PATCH edits on messages older than 1 hour (429 after ~3 edits).
	// When inserting/reordering cards shifts 3+ old (>55m) slots down, bulk-deleting the shifted
	// tail and reposting desired[prefixEnd:] in exact Green -> Yellow -> Red order completes in
	// ~1s with zero pings instead of stalling out-of-order across multiple 2-minute ticks.
	oldEditCutoff := now.Add(-55 * time.Minute)
	oldEditsNeeded := 0
	for i := prefixEnd; i < len(slots) && i < len(desired); i++ {
		d := desired[i]
		if d.hasActivePost && d.savedCh == channelID && d.savedMsg == slots[i].id && d.prevNotified == d.dedupeKey {
			continue
		}
		if !slots[i].timestamp.IsZero() && slots[i].timestamp.Before(oldEditCutoff) {
			oldEditsNeeded++
		}
	}
	if oldEditsNeeded >= 3 {
		if removed, ok := deleteSlots(slots[prefixEnd:]); ok {
			log.Printf("replaced %d shifted >1h-old card(s) in Discord merge channel %s to preserve Green->Yellow->Red order", removed, channelID)
			slots = slots[:prefixEnd]
		}
	}

	slotIdx := 0
	for _, d := range desired {
		placed := false
		editFailedTransient := false
		for slotIdx < len(slots) {
			targetIdx := slotIdx
			targetMsg := slots[targetIdx].id
			slotIdx++
			if d.hasActivePost && d.savedCh == channelID && d.savedMsg == targetMsg && d.prevNotified == d.dedupeKey {
				placed = true
				break
			}
			msg := s.mergeReadyDiscordMessage(d.ws, d.card, "")
			err := b.Edit(ctx, channelID, targetMsg, msg)
			if err == nil {
				_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:forum_post", channelID+":"+targetMsg, "merge_ready")
				_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:notified", d.dedupeKey, "merge_ready")
				_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:archived", "", "merge_ready")
				res.Updated++
				placed = true
				break
			}
			var de *discord.Error
			if errors.As(err, &de) && de.Status == http.StatusNotFound {
				// Message was deleted externally in Discord; skip this dead slot and try the next one.
				continue
			}
			if errors.As(err, &de) && de.IsOldEditRateLimit() {
				// Discord rejected editing this >1h-old slot: bulk-delete the remaining tail from
				// targetIdx onward so this card and everything after it repost in exact order.
				if removed, ok := deleteSlots(slots[targetIdx:]); ok {
					log.Printf("merge-ready discord >1h edit limit hit on %s #%d msg %s; replacing %d tail slot(s) cleanly", d.ws.Name, d.it.Number, targetMsg, removed)
					slots = slots[:targetIdx]
					slotIdx = targetIdx
					break
				}
			}
			// Transient error (e.g. 429/5xx): never abandon targetMsg to Send a duplicate; retry next tick.
			res.Errors++
			editFailedTransient = true
			log.Printf("merge-ready discord text edit (%s #%d msg %s): %v", d.ws.Name, d.it.Number, targetMsg, err)
			break
		}
		if !placed && !editFailedTransient {
			msg := s.mergeReadyDiscordMessage(d.ws, d.card, "")
			posted, err := b.Send(ctx, channelID, msg)
			if err != nil {
				res.Errors++
				log.Printf("merge-ready discord text sync (%s #%d): %v", d.ws.Name, d.it.Number, err)
				continue
			}
			_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:forum_post", channelID+":"+posted.ID, "merge_ready")
			_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:notified", d.dedupeKey, "merge_ready")
			_ = s.st.SetCaseValue(d.it.CaseUUID, "merge_ready:archived", "", "merge_ready")
			res.Created++
		}
	}

	// Delete any leftover extra/orphan bot messages beyond len(desired) so duplicates never linger.
	if slotIdx < len(slots) {
		removedOrphans, _ := deleteSlots(slots[slotIdx:])
		if removedOrphans > 0 {
			res.Removed += removedOrphans
			log.Printf("removed %d orphan/duplicate bot card(s) from Discord merge channel %s", removedOrphans, channelID)
		}
	}
	return res
}

// notifyMergeReady opens (or updates in place) one Executive Scorecard in the workspace's configured
// Action-Only Merge Queue channel whenever a live PR review completes as "Ready To Merge".
func (s *Server) notifyMergeReady(ctx context.Context, rs *runState) {
	if rs == nil || rs.run == nil || rs.run.DryRun || !workflow.IsPRKind(rs.run.Kind) || rs.run.Item <= 0 {
		return
	}
	forumID, _, _, _ := s.mergeQueueConfig(rs.ws.ID)
	if forumID == "" {
		return
	}
	it, err := s.st.MergeReadyPR(rs.ws.ID, rs.run.Item)
	if err != nil {
		return
	}
	verdict, _ := effectiveMergeVerdict(*it)
	var gate *github.PRGate
	if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
		gates := s.fetchPRGates(ctx, map[int64]*store.Workspace{rs.ws.ID: rs.ws}, []store.MergeReadyItem{*it}, 15*time.Second)
		gate = gates[fmt.Sprintf("%d:%d:%s", rs.ws.ID, it.Number, it.HeadSHA)]
	}
	if b, _ := s.bot(rs.ws); b != nil && !s.isMergeChannelForum(ctx, b, forumID) {
		// Regular #text channel: run ordered slot reconciliation so newly Ready (Green) PRs land at the top.
		groupWS := s.workspacesForDiscordMergeChannel(forumID, rs.ws)
		wsIDs := make([]int64, 0, len(groupWS))
		for id := range groupWS {
			wsIDs = append(wsIDs, id)
		}
		if rawItems, rerr := s.st.MergeReadyPRs(wsIDs); rerr == nil {
			var ready []store.MergeReadyItem
			for _, rit := range rawItems {
				rv, _ := effectiveMergeVerdict(rit)
				if rv == "ready" && !prIsStale(rit.HeadSHA, rit.ReviewedSHA) {
					ready = append(ready, rit)
				}
			}
			gatesByKey := s.fetchPRGates(ctx, groupWS, ready, 5*time.Second)
			if gate != nil {
				if gatesByKey == nil {
					gatesByKey = map[string]*github.PRGate{}
				}
				gatesByKey[fmt.Sprintf("%d:%d:%s", rs.ws.ID, it.Number, it.HeadSHA)] = gate
			}
			s.syncMergeTextChannelOrdered(ctx, forumID, b, groupWS, rawItems, gatesByKey, rs.ws.ID, rs.run.Item)
			return
		}
	}
	if _, err := s.upsertMergeForumPost(ctx, rs.ws, *it, gate, true); err != nil {
		log.Printf("workflow run %d: updating merge-ready forum post in %s: %v", rs.run.ID, forumID, err)
	}
}

// reconcileMergeQueueDiscord keeps each workspace's configured Action-Only Merge Queue channel in
// sync with the live CI/conflict gates: Green cards stay on top, then Yellow, then Red, and PRs
// that became stale, merged, or non-actionable are removed automatically.
func (s *Server) reconcileMergeQueueDiscord(ctx context.Context, wsByID map[int64]*store.Workspace, rawItems []store.MergeReadyItem, gatesByKey map[string]*github.PRGate) {
	chByWS := map[int64]string{}
	textGroups := map[string]map[int64]*store.Workspace{}
	textBot := map[string]*discord.Bot{}
	textPurgeHours := map[string]int{}
	forumWS := map[int64]bool{}
	for id, ws := range wsByID {
		forumID, _, purgeHrs, _ := s.mergeQueueConfig(id)
		if forumID == "" {
			continue
		}
		b, _ := s.bot(ws)
		if b == nil {
			continue
		}
		chByWS[id] = forumID
		if s.isMergeChannelForum(ctx, b, forumID) {
			forumWS[id] = true
		} else {
			if textGroups[forumID] == nil {
				textGroups[forumID] = map[int64]*store.Workspace{}
			}
			textGroups[forumID][id] = ws
			textBot[forumID] = b
			if purgeHrs > 0 && (textPurgeHours[forumID] == 0 || purgeHrs < textPurgeHours[forumID]) {
				textPurgeHours[forumID] = purgeHrs
			}
		}
	}
	if len(chByWS) == 0 {
		return
	}

	// Regular #text channels: ordered top-to-bottom Green -> Yellow -> Red slot reconciliation,
	// plus periodic 24-hour sweep of non-bot, non-pinned human chat messages.
	for channelID, groupWS := range textGroups {
		var groupItems []store.MergeReadyItem
		for _, it := range rawItems {
			if groupWS[it.WorkspaceID] != nil {
				groupItems = append(groupItems, it)
			}
		}
		s.syncMergeTextChannelOrdered(ctx, channelID, textBot[channelID], groupWS, groupItems, gatesByKey, 0, 0)
		s.maybePurgeMergeChannelChatWithHours(ctx, channelID, textBot[channelID], textPurgeHours[channelID])
	}

	// Forum channels: post Red -> Yellow -> Green so newest threads (Green) sit at the top.
	if len(forumWS) > 0 {
		var forumItems []store.MergeReadyItem
		for _, it := range rawItems {
			if forumWS[it.WorkspaceID] {
				forumItems = append(forumItems, it)
			}
		}
		slices.SortFunc(forumItems, func(a, b store.MergeReadyItem) int {
			tierOf := func(it store.MergeReadyItem) int {
				ws := wsByID[it.WorkspaceID]
				gate := gatesByKey[fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)]
				_, awaitingCI, _, hasConflict, _, _ := evaluatePRGate(gate, fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, it.Number))
				return discordActionTier(hasConflict, awaitingCI)
			}
			if c := cmp.Compare(tierOf(b), tierOf(a)); c != 0 { // Red (2) first, Green (0) last = top of forum
				return c
			}
			return cmp.Compare(a.Number, b.Number)
		})
		for _, it := range forumItems {
			ws := wsByID[it.WorkspaceID]
			gate := gatesByKey[fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)]
			if _, err := s.upsertMergeForumPost(ctx, ws, it, gate, false); err != nil {
				log.Printf("merge-ready discord sync (%s #%d): %v", ws.Name, it.Number, err)
			}
		}
	}
}

// syncMergeQueueResult summarizes a manual sync (and optional empty-first) of a workspace's Discord
// Action-Only Merge Queue forum.
type syncMergeQueueResult struct {
	Emptied int
	Created int
	Updated int
	Removed int
	Errors  int
}

// syncMergeQueueForWorkspace optionally empties the configured Action-Only Merge Queue channel first,
// then posts every currently actionable PR sorted Green -> Yellow -> Red and removes stale/blocked posts.
func (s *Server) syncMergeQueueForWorkspace(ctx context.Context, ws *store.Workspace, emptyFirst bool) (syncMergeQueueResult, error) {
	var res syncMergeQueueResult
	forumID, _, _, _ := s.mergeQueueConfig(ws.ID)
	if forumID == "" {
		return res, errors.New("no Action-Only Merge Queue forum is configured on this workspace")
	}
	b, _ := s.bot(ws)
	if b == nil {
		return res, errors.New("no Discord bot is configured on this workspace")
	}
	if s.facts(ctx, ws).private {
		return res, errors.New("merge-ready Discord alerts are disabled for private repositories")
	}

	isForum := s.isMergeChannelForum(ctx, b, forumID)
	wsByID := map[int64]*store.Workspace{ws.ID: ws}
	if !isForum {
		wsByID = s.workspacesForDiscordMergeChannel(forumID, ws)
	}
	wsIDs := make([]int64, 0, len(wsByID))
	for id := range wsByID {
		wsIDs = append(wsIDs, id)
	}
	rawItems, err := s.st.MergeReadyPRs(wsIDs)
	if err != nil {
		return res, err
	}

	if emptyFirst {
		var deleted, failed int
		var eerr error
		if isForum {
			deleted, failed, eerr = b.EmptyForum(ctx, forumID)
		} else {
			deleted, failed, eerr = b.EmptyTextChannel(ctx, forumID)
		}
		if eerr != nil {
			return res, fmt.Errorf("could not empty Discord channel: %w", eerr)
		}
		res.Emptied = deleted
		res.Errors += failed
		// Clear saved post pointers on all open PRs sharing this channel so cards get freshly posted in order.
		for _, it := range rawItems {
			if it.CaseUUID == "" {
				continue
			}
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "", "merge_ready")
		}
	}

	var readyCandidates []store.MergeReadyItem
	for _, it := range rawItems {
		verdict, _ := effectiveMergeVerdict(it)
		if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
			readyCandidates = append(readyCandidates, it)
		}
	}
	gatesByKey := s.fetchPRGates(ctx, wsByID, readyCandidates, 25*time.Second)

	if !isForum {
		orderedRes := s.syncMergeTextChannelOrdered(ctx, forumID, b, wsByID, rawItems, gatesByKey, 0, 0)
		res.Created += orderedRes.Created
		res.Updated += orderedRes.Updated
		res.Removed += orderedRes.Removed
		res.Errors += orderedRes.Errors
		return res, nil
	}

	// Forum channel: post Red -> Yellow -> Green so newest threads (Green) sit at the top.
	slices.SortFunc(rawItems, func(a, b store.MergeReadyItem) int {
		tierOf := func(it store.MergeReadyItem) int {
			gate := gatesByKey[fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)]
			_, awaitingCI, _, hasConflict, _, _ := evaluatePRGate(gate, fmt.Sprintf("https://github.com/%s/pull/%d", ws.Name, it.Number))
			return discordActionTier(hasConflict, awaitingCI)
		}
		if c := cmp.Compare(tierOf(b), tierOf(a)); c != 0 {
			return c
		}
		return cmp.Compare(a.Number, b.Number)
	})
	for _, it := range rawItems {
		gate := gatesByKey[fmt.Sprintf("%d:%d:%s", it.WorkspaceID, it.Number, it.HeadSHA)]
		status, uerr := s.upsertMergeForumPost(ctx, ws, it, gate, false)
		if uerr != nil {
			res.Errors++
			log.Printf("manual discord merge sync (%s #%d): %v", ws.Name, it.Number, uerr)
			continue
		}
		switch status {
		case "created":
			res.Created++
		case "updated":
			res.Updated++
		case "removed":
			res.Removed++
		}
	}
	return res, nil
}

// syncMergeChannelDiscord handles POST /w/{owner}/{repo}/settings/discord/merge-sync from Settings.
func (s *Server) syncMergeChannelDiscord(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	if r.PostForm.Get("purge_chat") == "1" {
		forumID, _, _, _ := s.mergeQueueConfig(ws.ID)
		b, _ := s.bot(ws)
		if forumID == "" || b == nil {
			http.Redirect(w, r, ws.Path()+"/settings?discord_error="+url.QueryEscape("No Discord bot or merge channel is configured.")+"#discord", http.StatusSeeOther)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 24*time.Second)
		defer cancel()
		deleted, err := b.PurgeHumanMessagesOlderThan(ctx, forumID, 0, s.clockNow())
		if err != nil {
			http.Redirect(w, r, ws.Path()+"/settings?discord_error="+url.QueryEscape("Could not purge chat: "+err.Error())+"#discord", http.StatusSeeOther)
			return
		}
		msg := fmt.Sprintf("Purged %d non-bot message(s) (bot cards and pinned notes preserved).", deleted)
		_ = s.st.AddEvent(ws.ID, me(r), strings.ToLower(msg))
		http.Redirect(w, r, ws.Path()+"/settings?discord_notice="+url.QueryEscape(msg)+"#discord", http.StatusSeeOther)
		return
	}
	emptyFirst := r.PostForm.Get("empty") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 24*time.Second)
	defer cancel()
	res, err := s.syncMergeQueueForWorkspace(ctx, ws, emptyFirst)
	if err != nil {
		http.Redirect(w, r, ws.Path()+"/settings?discord_error="+url.QueryEscape(err.Error())+"#discord", http.StatusSeeOther)
		return
	}
	var parts []string
	if emptyFirst {
		parts = append(parts, fmt.Sprintf("cleared %d old posts", res.Emptied))
	}
	parts = append(parts, fmt.Sprintf("posted %d actionable PRs", res.Created))
	if res.Updated > 0 {
		parts = append(parts, fmt.Sprintf("updated %d", res.Updated))
	}
	if res.Removed > 0 {
		parts = append(parts, fmt.Sprintf("removed %d stale/blocked", res.Removed))
	}
	if res.Errors > 0 {
		parts = append(parts, fmt.Sprintf("%d errors (check logs)", res.Errors))
	}
	msg := "Synced Discord merge queue: " + strings.Join(parts, ", ") + "."
	_ = s.st.AddEvent(ws.ID, me(r), strings.ToLower(msg))
	http.Redirect(w, r, ws.Path()+"/settings?discord_notice="+url.QueryEscape(msg)+"#discord", http.StatusSeeOther)
}

// archiveMergeForumPost removes a PR's Action-Only Merge Queue forum post after merge so the
// Discord channel only shows PRs waiting for a decision right now.
func (s *Server) archiveMergeForumPost(ctx context.Context, ws *store.Workspace, num int, who, method, mergedSHA string) {
	short := mergedSHA
	if len(short) > 7 {
		short = short[:7]
	}
	note := fmt.Sprintf("Merged (%s) by **%s**", method, who)
	if short != "" {
		note += " (`" + short + "`)"
	}
	s.removeMergeForumPost(ctx, ws, num, "", note)
}

// archiveMergeForumPostWithNote removes a PR's Action-Only Merge Queue forum post idempotently.
func (s *Server) archiveMergeForumPostWithNote(ctx context.Context, ws *store.Workspace, num int, note string) {
	s.removeMergeForumPost(ctx, ws, num, "", note)
}

// removeMergeForumPost removes the PR's Discord card completely so addressed items leave zero
// clutter in the channel until another decision is needed:
//   - In a regular #text channel: deletes the message (falling back to Slate edit on 403).
//   - In a Forum channel: deletes the thread (falling back to Slate edit + locked archive on 403).
func (s *Server) removeMergeForumPost(ctx context.Context, ws *store.Workspace, num int, fallbackThreadID, note string) {
	s.mergeDiscordMu.Lock()
	defer s.mergeDiscordMu.Unlock()
	s.removeMergeForumPostLocked(ctx, ws, num, fallbackThreadID, note)
}

func (s *Server) removeMergeForumPostLocked(ctx context.Context, ws *store.Workspace, num int, fallbackThreadID, note string) {
	channelID, _, _, _ := s.mergeQueueConfig(ws.ID)
	if channelID == "" {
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
	if err != nil {
		return
	}
	savedCh, msgID, _ := strings.Cut(vals["merge_ready:forum_post"], ":")
	if vals["merge_ready:archived"] == "1" && savedCh == "" && fallbackThreadID == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Text channel path: NEVER delete the channel itself — delete only the PR's card message!
	if !s.isMergeChannelForum(cctx, b, channelID) || savedCh == channelID {
		targetCh := savedCh
		if targetCh == "" {
			targetCh = channelID
		}
		if msgID == "" {
			return
		}
		if err := b.Delete(cctx, targetCh, msgID); err == nil {
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
			return
		} else {
			log.Printf("deleting merge-ready message %s/%s for %s #%d failed (%v); falling back to edit", targetCh, msgID, ws.Name, num, err)
			superRef, _ := s.workspaceSuperModel(ws)
			card := s.buildMergeCard(ws, *it, superRef, wsTestInfo{})
			_ = b.Edit(cctx, targetCh, msgID, s.mergeReadyDiscordMessage(ws, card, note))
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", "", "merge_ready")
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
			return
		}
	}

	// Forum channel path: delete the forum thread (or edit + lock & archive on 403).
	threadID := savedCh
	if threadID == "" {
		threadID = fallbackThreadID
	}
	if threadID == "" || threadID == channelID {
		return
	}
	if err := b.DeleteThread(cctx, threadID); err == nil {
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", "", "merge_ready")
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", "", "merge_ready")
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
		return
	} else {
		log.Printf("deleting merge-ready forum thread %s for %s #%d failed (%v); falling back to archive", threadID, ws.Name, num, err)
	}

	superRef, _ := s.workspaceSuperModel(ws)
	card := s.buildMergeCard(ws, *it, superRef, wsTestInfo{})
	if msgID != "" {
		_ = b.Edit(cctx, threadID, msgID, s.mergeReadyDiscordMessage(ws, card, note))
	}
	mergedTags := matchingMergeForumTags(cctx, b, channelID, ws.Name, "merged", card)
	if err := b.ArchiveThread(cctx, threadID, mergedTags, true); err != nil {
		log.Printf("archiving merge-ready forum thread %s for %s #%d: %v", threadID, ws.Name, num, err)
		return
	}
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:forum_post", "", "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:notified", "", "merge_ready")
	_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:archived", "1", "merge_ready")
}

// conciseAuthorHistory distills explore.summary's author blurb into a single short, clean clause
// for Discord cards (stripping redundant standing prefixes like "CONTRIBUTOR · " and verbose notes).
func conciseAuthorHistory(raw, standing string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip leading GitHub association prefixes already shown in AuthorStanding.
	for _, pfx := range []string{
		"FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "CONTRIBUTOR", "COLLABORATOR", "MEMBER", "OWNER", "NONE",
		standing,
	} {
		if pfx == "" {
			continue
		}
		if len(s) >= len(pfx) && strings.EqualFold(s[:len(pfx)], pfx) {
			rest := strings.TrimSpace(s[len(pfx):])
			rest = strings.TrimLeft(rest, "·,;:-–— ")
			s = strings.TrimSpace(rest)
		}
	}
	if s == "" {
		return ""
	}
	// Keep the first high-signal segment (before " · " or verbose ", mostly ..." / "commit authored").
	if i := strings.Index(s, " · "); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.Index(strings.ToLower(s), ", mostly "); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.Index(strings.ToLower(s), ", only "); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	if r := []rune(s); len(r) > 72 {
		cut := string(r[:69])
		if sp := strings.LastIndex(cut, " "); sp > 40 {
			cut = cut[:sp]
		}
		s = strings.TrimRight(cut, ",;: ") + "…"
	}
	return s
}

// discordLabelANSIColor maps a GitHub label name to the closest Discord ANSI SGR color matching
// its GitHub label color (red=bug/P0/P1, green=performance, yellow=P2/exp, blue=docs/area,
// magenta=model/community, cyan=enhancement, white=neutral/touched areas).
func discordLabelANSIColor(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	switch labelTone(low) {
	case "prio-p1", "bug":
		return "\x1b[1;31m" // red
	case "perf":
		return "\x1b[1;32m" // green (#0E8A16 on GitHub)
	case "prio-p2", "exp":
		return "\x1b[1;33m" // yellow
	case "docs", "area":
		return "\x1b[1;34m" // blue
	case "model":
		return "\x1b[1;35m" // magenta/purple
	case "feat":
		return "\x1b[1;36m" // cyan (#a2eeef on GitHub)
	}
	switch low {
	case "help wanted":
		return "\x1b[1;32m" // teal/green
	case "invalid":
		return "\x1b[1;33m" // yellow
	case "good first issue", "question", "community":
		return "\x1b[1;35m" // purple/pink
	default:
		return "\x1b[0;37m" // crisp white
	}
}

// formatDiscordANSITags renders a single-line Discord ```ansi block combining GitHub labels
// (colored to match GitHub) and touched subsystems (deduplicated, max 8, excluding triage:*).
// On Discord Mobile ANSI escapes are stripped automatically, leaving clean monospace text.
func formatDiscordANSITags(touches, labels []string) string {
	const (
		ansiReset = "\x1b[0m"
		ansiSep   = " \x1b[0;30m·\x1b[0m "
	)
	clean := strings.NewReplacer("`", "'", "\n", " ", "\r", " ", "\x1b", "")
	var colored []string
	seen := map[string]bool{}
	add := func(raw, color string) {
		v := strings.TrimSpace(clean.Replace(raw))
		low := strings.ToLower(v)
		if v == "" || seen[low] || len(colored) >= 8 {
			return
		}
		seen[low] = true
		colored = append(colored, color+v+ansiReset)
	}
	for _, l := range labels {
		low := strings.ToLower(strings.TrimSpace(l))
		if low == "" || strings.HasPrefix(low, "triage:") {
			continue
		}
		add(l, discordLabelANSIColor(l))
	}
	for _, t := range touches {
		add(t, "\x1b[0;37m")
	}
	if len(colored) == 0 {
		return ""
	}
	return "```ansi\n" + strings.Join(colored, ansiSep) + "\n```"
}

// mergeReadyDiscordMessage builds a clean, low-clutter Discord Components V2 card (Container +
// full-width Header + ANSI tags + Status/Author/Risk + Purpose + ActionRow) tailored for rapid scanning.
func (s *Server) mergeReadyDiscordMessage(ws *store.Workspace, card mergeCard, addressedNote string) discord.Message {
	const (
		accentGreen = 0x22c55e // 🟢 Ready to Merge
		accentAmber = 0xf59e0b // 🟡 Pending CI approval (or CI failed)
		accentRed   = 0xef4444 // 🔴 Needs Rebase (merge conflicts)
		accentSlate = 0x64748b // Addressed / archived fallback
	)
	accent := accentGreen
	if addressedNote != "" {
		accent = accentSlate
	} else if card.HasConflicts {
		accent = accentRed
	} else if card.CIAwaitingApproval || card.CIFailed {
		accent = accentAmber
	}

	// Block 1:
	//   1) Full-width clickable PR title (with ":" instead of em-dash)
	//   2) Colored ```ansi tags strip (GitHub labels + touched areas, right below the title link)
	//   3) Action needed (Needs Rebase / Needs CI approval / Ready to Merge) + Diff
	//   4) Author: 👤 **gh_name** · <@discord_id> · standing · concise history
	//   5) Merge Risk on its own line with colored dot in front
	safeTitle := strings.NewReplacer("[", "(", "]", ")").Replace(strings.TrimSpace(card.Title))
	headerLines := []string{
		fmt.Sprintf("### [%s #%d: %s](%s)", card.RepoShort, card.Number, safeTitle, card.PRURL),
	}

	if addressedNote != "" {
		headerLines = append(headerLines, "✅ "+addressedNote)
	} else {
		if tagBlock := formatDiscordANSITags(card.Touches, card.Labels); tagBlock != "" {
			headerLines = append(headerLines, tagBlock)
		}

		var sigParts []string
		switch {
		case card.HasConflicts:
			sigParts = append(sigParts, "**Needs Rebase**")
		case card.CIAwaitingApproval:
			sigParts = append(sigParts, "**Needs CI approval**")
		default:
			sigParts = append(sigParts, "**Ready to Merge**")
		}
		if !card.CIAwaitingApproval && !card.HasConflicts {
			if card.CIFailed {
				sigParts = append(sigParts, "✗ **CI Failed**")
			} else {
				for _, gp := range card.GitHubGatePills {
					if strings.Contains(gp.Label, "CI") {
						sigParts = append(sigParts, gp.Label)
						break
					}
				}
			}
		}
		sigParts = append(sigParts, fmt.Sprintf("`+%d / -%d`", card.Additions, card.Deletions))
		headerLines = append(headerLines, strings.Join(sigParts, " · "))

		if card.Author != "" {
			var authorParts []string
			authorParts = append(authorParts, fmt.Sprintf("👤 **%s**", card.Author))
			if card.AuthorDiscordID != "" {
				// Native clickable Discord mention pill right after the GitHub handle (opens profile + DM box
				// on click, zero ping because allowed_mentions.parse is always empty).
				authorParts = append(authorParts, fmt.Sprintf("<@%s>", card.AuthorDiscordID))
			} else if card.AuthorDiscord != "" {
				authorParts = append(authorParts, "@"+card.AuthorDiscord)
			}
			if card.AuthorStanding != "" {
				authorParts = append(authorParts, card.AuthorStanding)
			}
			if hist := conciseAuthorHistory(card.AuthorHistory, card.AuthorStanding); hist != "" {
				authorParts = append(authorParts, hist)
			}
			headerLines = append(headerLines, strings.Join(authorParts, " · "))
		}
		if card.MergeRiskLabel != "" {
			riskDot := "🟢"
			switch card.MergeRiskTone {
			case "risk-med":
				riskDot = "🟡"
			case "risk-high":
				riskDot = "🔴"
			}
			headerLines = append(headerLines, fmt.Sprintf("%s **Merge Risk:** `%s`", riskDot, card.MergeRiskLabel))
		}
	}

	// Block 2: Description (plain-English Purpose), followed by reviewer model and open findings.
	var bodyLines []string
	if addressedNote == "" {
		if card.PurposePlain != "" {
			bodyLines = append(bodyLines, card.PurposePlain)
		} else if len(card.Bullets) > 0 {
			bodyLines = append(bodyLines, card.Bullets[0])
		}

		var subParts []string
		if card.FinalModel != "" {
			subParts = append(subParts, "Reviewed by "+card.FinalModel)
		} else if card.ModelsSummary != "" {
			subParts = append(subParts, "Reviewed by "+card.ModelsSummary)
		}
		if len(card.Findings) > 0 {
			var openParts []string
			for _, f := range card.Findings {
				if f.Count > 0 {
					lbl := strings.ToLower(f.Label)
					if f.Count == 1 {
						lbl = strings.TrimSuffix(lbl, "s")
					}
					openParts = append(openParts, fmt.Sprintf("%d %s", f.Count, lbl))
				}
			}
			if len(openParts) > 0 {
				subParts = append(subParts, strings.Join(openParts, " · "))
			} else {
				subParts = append(subParts, "0 open items")
			}
		}
		if card.ShortSHA != "" {
			subParts = append(subParts, card.ShortSHA)
		}
		if len(subParts) > 0 {
			if len(bodyLines) > 0 {
				bodyLines = append(bodyLines, "")
			}
			bodyLines = append(bodyLines, "-# "+strings.Join(subParts, " · "))
		}
	}

	// Block 3: Clean single bottom ActionRow (all actions together, no cramped header button).
	shaPrefix := card.HeadSHA
	if len(shaPrefix) > 12 {
		shaPrefix = shaPrefix[:12]
	}
	var actionButtons []map[string]any
	if addressedNote != "" {
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 2, "label": "Addressed", "custom_id": "mr:done", "disabled": true,
		})
	} else {
		switch {
		case card.HasConflicts:
			if !card.RebaseRequested {
				actionButtons = append(actionButtons, map[string]any{
					"type": 2, "style": 1, "label": "Ask Author to Rebase", "custom_id": fmt.Sprintf("rb:%d:%d:%s", ws.ID, card.Number, shaPrefix),
				})
			}
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 5, "label": "View on GitHub", "url": card.PRURL + "#partial-pull-merging",
			})
		case card.CIAwaitingApproval:
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 5, "label": "Approve CI on GitHub", "url": card.PRURL + "#partial-pull-merging",
			})
		default:
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 5, "label": "Merge on GitHub", "url": card.PRURL + "#partial-pull-merging",
			})
		}

		rwStyle := 1
		if card.HasConflicts && !card.RebaseRequested {
			rwStyle = 2
		}
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": rwStyle, "label": "Request Re-Work", "custom_id": fmt.Sprintf("rw:%d:%d:%s", ws.ID, card.Number, shaPrefix),
		})
		if card.CanSuperReview && !card.AlreadySuper {
			lbl := "Frontier Review"
			if card.SuperModelLabel != "" {
				cand := "Frontier Review (" + card.SuperModelLabel + ")"
				if len(cand) <= 75 {
					lbl = cand
				}
			}
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 2, "label": lbl, "custom_id": fmt.Sprintf("fr:%d:%d:%s", ws.ID, card.Number, shaPrefix),
			})
		}
	}
	if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
		showParam := ""
		switch {
		case card.HasConflicts:
			showParam = "?show=blocked"
		case card.CIAwaitingApproval:
			showParam = "?show=awaiting_ci"
		}
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 5, "label": "Scorecard", "url": fmt.Sprintf("%s%s/merge-ready%s#pr-%d", base, ws.Path(), showParam, card.Number),
		})
	}
	if addressedNote == "" && card.CIFailed && !card.CIAwaitingApproval && !card.HasConflicts && card.CIURL != "" && len(actionButtons) < 5 {
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 5, "label": "CI Logs", "url": card.CIURL,
		})
	}

	inner := []any{
		map[string]any{"type": 10, "content": strings.Join(headerLines, "\n")},
	}
	if len(bodyLines) > 0 {
		inner = append(inner,
			map[string]any{"type": 14, "divider": true, "spacing": 1},
			map[string]any{"type": 10, "content": strings.Join(bodyLines, "\n")},
		)
	}
	if len(actionButtons) > 0 {
		inner = append(inner, map[string]any{"type": 14, "divider": true, "spacing": 1})
		if addressedNote == "" {
			inner = append(inner, map[string]any{"type": 10, "content": "-# Maintainer actions"})
		}
		inner = append(inner, map[string]any{"type": 1, "components": actionButtons})
	}

	container := map[string]any{
		"type":         17, // Container
		"accent_color": accent,
		"components":   inner,
	}
	return discord.Message{Components: []any{container}}
}

// discordMemberCanAct reports whether a Discord interaction caller is authorized to trigger
// privileged PR actions (Request Re-Work / Frontier Review / Merge): server admin
// (ADMINISTRATOR=0x8 or MANAGE_GUILD=0x20) OR holder of the workspace's configured DiscordMergeRole.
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

type discordMergeAction struct {
	action    string
	targetWS  *store.Workspace
	num       int
	btnSHA    string
	who       string
	channelID string
}

type discordMemberPayload struct {
	User        discordUser `json:"user"`
	Permissions string      `json:"permissions"`
	Roles       []string    `json:"roles"`
}

func (s *Server) resolveDiscordMergeAction(w http.ResponseWriter, ws *store.Workspace, channelID, customID string, member *discordMemberPayload, user *discordUser) (*discordMergeAction, bool) {
	var u discordUser
	var perms string
	var roles []string
	if member != nil {
		u, perms, roles = member.User, member.Permissions, member.Roles
	} else if user != nil {
		u = *user
	}
	if u.ID == "" || u.Bot {
		w.Write(discord.Private("Only a human maintainer can use this action."))
		return nil, false
	}
	parts := strings.Split(customID, ":")
	if len(parts) < 4 {
		w.Write(discord.Private("This button is no longer valid."))
		return nil, false
	}
	action := parts[0]
	targetWSID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || targetWSID <= 0 {
		w.Write(discord.Private("Invalid workspace on action."))
		return nil, false
	}
	// Resolve target workspace; when multiple repos share one Discord bot application (same public
	// key), Discord sends clicks to that app's single Interactions Endpoint URL, so allow cross-repo
	// dispatch strictly when both workspaces share the exact verified public key.
	targetWS := ws
	if targetWSID != ws.ID {
		other, oerr := s.st.WorkspaceByID(targetWSID)
		if oerr != nil {
			w.Write(discord.Private("That workspace no longer exists."))
			return nil, false
		}
		_, sigKey, _ := s.st.DiscordBot(ws.ID)
		_, otherKey, _ := s.st.DiscordBot(other.ID)
		if sigKey == "" || otherKey != sigKey {
			w.Write(discord.Private("This action does not belong to this Discord application."))
			return nil, false
		}
		targetWS = other
	}
	_, reqRole, _, _ := s.mergeQueueConfig(targetWS.ID)
	if !discordMemberCanAct(perms, roles, reqRole) {
		w.Write(discord.Private("Only Discord server admins or the configured maintainer role can run this action from Discord. Use the Autobot Merge Dashboard instead."))
		return nil, false
	}
	num, err := strconv.Atoi(parts[2])
	if err != nil || num <= 0 {
		w.Write(discord.Private("Invalid pull request number."))
		return nil, false
	}
	who := u.GlobalName
	if who == "" {
		who = u.Username
	}
	return &discordMergeAction{
		action:    action,
		targetWS:  targetWS,
		num:       num,
		btnSHA:    parts[3],
		who:       who,
		channelID: channelID,
	}, true
}

// mergeReadyClick handles interactive Discord button clicks:
//   - "rw:<wsID>:<num>:<sha>" → opens native Discord Modal for Request Re-Work
//   - "fr:<wsID>:<num>:<sha>" → opens native Discord Modal for steered Frontier Review
//   - legacy "mr:..." / "sr:..." kept for backward compatibility with existing posts
func (s *Server) mergeReadyClick(w http.ResponseWriter, ws *store.Workspace, body []byte) {
	var in struct {
		ChannelID string `json:"channel_id"`
		Data      struct {
			CustomID string `json:"custom_id"`
		} `json:"data"`
		Member *discordMemberPayload `json:"member"`
		User   *discordUser          `json:"user"`
	}
	_ = json.Unmarshal(body, &in)
	act, ok := s.resolveDiscordMergeAction(w, ws, in.ChannelID, in.Data.CustomID, in.Member, in.User)
	if !ok {
		return
	}

	switch act.action {
	case "rw":
		w.Write(discord.Modal(
			fmt.Sprintf("rwm:%d:%d:%s", act.targetWS.ID, act.num, act.btnSHA),
			fmt.Sprintf("Request Re-Work — #%d", act.num),
			"note",
			"What should Autobot ask to rework?",
			"e.g. Fix the nits, address simplify items, add a regression test...",
			true,
		))
		return

	case "fr":
		w.Write(discord.Modal(
			fmt.Sprintf("frm:%d:%d:%s", act.targetWS.ID, act.num, act.btnSHA),
			fmt.Sprintf("Frontier Review — #%d", act.num),
			"steering",
			"Optional steering for Frontier Review",
			"Leave blank for a standard deep review, or focus on specific files/risks...",
			false,
		))
		return

	case "rb":
		token, err := s.token(act.targetWS)
		if err != nil || token == "" {
			w.Write(discord.Private("This workspace has no GitHub token configured."))
			return
		}
		it, err := s.st.MergeReadyPR(act.targetWS.ID, act.num)
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Pull request #%d could not be loaded (it may already be closed).", act.num)))
			return
		}
		baseRef := strings.TrimSpace(it.BaseRef)
		if baseRef == "" {
			baseRef = "main"
		}
		commentBody := rebaseRequestComment(it.Author, baseRef)
		w.Write(discord.Private(fmt.Sprintf("Asking @%s to rebase PR #%d onto `%s` (GitHub + Discord DM, 7-day auto-close notice) and removing this card until they push.", it.Author, act.num, baseRef)))
		go func(wsCopy *store.Workspace, itemCopy store.MergeReadyItem, tok, msgBody, base, who, threadID string) {
			defer survive("discord rebase click", nil)
			bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, _, cerr := s.gh.Comment(bgCtx, tok, wsCopy.Name, itemCopy.Number, msgBody); cerr != nil {
				log.Printf("discord rebase comment (%s #%d): %v", wsCopy.Name, itemCopy.Number, cerr)
				if b, _ := s.bot(wsCopy); b != nil && threadID != "" {
					_, _ = b.Send(bgCtx, threadID, discord.Message{Text: fmt.Sprintf("⚠️ Could not post rebase request on PR #%d: %v", itemCopy.Number, cerr)})
				}
				return
			}
			shaMark := itemCopy.HeadSHA
			if shaMark == "" {
				shaMark = "requested"
			}
			_ = s.st.SetCaseValue(itemCopy.CaseUUID, "rebase_requested_sha", shaMark, "rebase")
			_ = s.st.SetCaseValue(itemCopy.CaseUUID, "rebase_requested_at", s.clockNow().UTC().Format(time.RFC3339), "rebase")
			if itemCopy.HeadSHA != "" {
				_ = s.st.SetCaseValue(itemCopy.CaseUUID, "merge_ready:dismissed_sha", itemCopy.HeadSHA, "merge_ready")
			}
			s.sendAuthorDiscordDM(bgCtx, wsCopy, itemCopy.Author, itemCopy.AuthorDiscord, "", rebaseRequestDM(wsCopy.Name, itemCopy.Number, itemCopy.Title, base))
			_ = s.st.AddEvent(wsCopy.ID, nil, fmt.Sprintf("asked @%s to rebase pull request #%d onto %s via Discord by %s", itemCopy.Author, itemCopy.Number, base, who))
			s.removeMergeForumPost(bgCtx, wsCopy, itemCopy.Number, threadID, fmt.Sprintf("Asked @%s to rebase (%s)", itemCopy.Author, who))
		}(act.targetWS, *it, token, commentBody, baseRef, act.who, act.channelID)
		return

	case "mr":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		token, err := s.token(act.targetWS)
		if err != nil || token == "" {
			w.Write(discord.Private("This workspace has no GitHub token configured."))
			return
		}
		it, err := s.st.MergeReadyPR(act.targetWS.ID, act.num)
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Pull request #%d could not be loaded (it may already be closed).", act.num)))
			return
		}
		if act.btnSHA != "" && it.HeadSHA != "" && !strings.HasPrefix(it.HeadSHA, act.btnSHA) {
			w.Write(discord.Private(fmt.Sprintf("New commits were pushed to PR #%d since this alert (expected `%s`, now `%s`). Review the latest run in Autobot before merging.", act.num, act.btnSHA, it.HeadSHA[:min(7, len(it.HeadSHA))])))
			return
		}
		mergedSHA, err := s.gh.MergePullRequest(ctx, token, act.targetWS.Name, act.num, it.HeadSHA, "squash")
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Could not merge PR #%d: %v", act.num, err)))
			return
		}
		_ = s.st.MarkItemMerged(act.targetWS.ID, act.num)
		_ = s.st.AddEvent(act.targetWS.ID, nil, fmt.Sprintf("merged pull request #%d (squash) via Discord by %s", act.num, act.who))
		superRef, _ := s.workspaceSuperModel(act.targetWS)
		card := s.buildMergeCard(act.targetWS, *it, superRef, wsTestInfo{})
		short := mergedSHA
		if len(short) > 7 {
			short = short[:7]
		}
		note := fmt.Sprintf("Merged (squash) by **%s** on Discord", act.who)
		if short != "" {
			note += " (`" + short + "`)"
		}
		w.Write(discord.Update(s.mergeReadyDiscordMessage(act.targetWS, card, note)))
		go func(fallbackThread string) {
			if strings.HasPrefix(discord.API, "https://discord.com") {
				time.Sleep(1500 * time.Millisecond)
			}
			s.removeMergeForumPost(context.Background(), act.targetWS, act.num, fallbackThread, note)
		}(act.channelID)

	case "sr":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		newRunID, err := s.startSuperReviewForPR(ctx, act.targetWS, act.num, act.who+" (Discord)", "")
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Could not start Frontier Review for PR #%d: %v", act.num, err)))
			return
		}
		if it, ierr := s.st.MergeReadyPR(act.targetWS.ID, act.num); ierr == nil && it != nil && it.HeadSHA != "" {
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "super:"+it.HeadSHA, "merge_ready")
		}
		runLink := fmt.Sprintf("run #%d", newRunID)
		if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
			runLink = fmt.Sprintf("[run #%d](%s%s/workflow-runs/%d)", newRunID, base, act.targetWS.Path(), newRunID)
		}
		w.Write(discord.Private(fmt.Sprintf("Started Frontier Review for PR #%d (%s). Removing this post until the new review finishes.", act.num, runLink)))
		go func(fallbackThread string) {
			if strings.HasPrefix(discord.API, "https://discord.com") {
				time.Sleep(1500 * time.Millisecond)
			}
			s.removeMergeForumPost(context.Background(), act.targetWS, act.num, fallbackThread, fmt.Sprintf("Frontier Review started by **%s** — awaiting results", act.who))
		}(act.channelID)

	default:
		w.Write(discord.Private("Unknown action."))
	}
}

// mergeReadyModalSubmit handles Discord MODAL_SUBMIT (type 5) payloads for:
//   - "rwm:<wsID>:<num>:<sha>" → Autobot drafts & posts the re-work comment and removes the post
//   - "frm:<wsID>:<num>:<sha>" → launches steered Frontier Review and removes the post until done
func (s *Server) mergeReadyModalSubmit(w http.ResponseWriter, ws *store.Workspace, body []byte) {
	var in struct {
		ChannelID string `json:"channel_id"`
		Data      struct {
			CustomID   string `json:"custom_id"`
			Components []struct {
				Components []struct {
					CustomID string `json:"custom_id"`
					Value    string `json:"value"`
				} `json:"components"`
			} `json:"components"`
		} `json:"data"`
		Member *discordMemberPayload `json:"member"`
		User   *discordUser          `json:"user"`
	}
	_ = json.Unmarshal(body, &in)
	act, ok := s.resolveDiscordMergeAction(w, ws, in.ChannelID, in.Data.CustomID, in.Member, in.User)
	if !ok {
		return
	}
	fieldVal := func(id string) string {
		for _, row := range in.Data.Components {
			for _, comp := range row.Components {
				if comp.CustomID == id {
					return strings.TrimSpace(comp.Value)
				}
			}
		}
		return ""
	}

	switch act.action {
	case "rwm":
		note := fieldVal("note")
		if note == "" {
			w.Write(discord.Private("Enter a brief instruction telling Autobot what needs re-work (e.g. \"Fix the nits\")."))
			return
		}
		token, err := s.token(act.targetWS)
		if err != nil || token == "" {
			w.Write(discord.Private("This workspace has no GitHub token configured."))
			return
		}
		it, err := s.st.MergeReadyPR(act.targetWS.ID, act.num)
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Pull request #%d could not be loaded (it may already be closed).", act.num)))
			return
		}
		if act.btnSHA != "" && it.HeadSHA != "" && !strings.HasPrefix(it.HeadSHA, act.btnSHA) {
			w.Write(discord.Private(fmt.Sprintf("New commits were pushed to PR #%d since this card (expected `%s`, now `%s`).", act.num, act.btnSHA, it.HeadSHA[:min(7, len(it.HeadSHA))])))
			return
		}
		// Reply immediately within Discord's 3-second interaction window, then draft via LLM,
		// post to GitHub as Autobot, and remove the Discord post asynchronously.
		w.Write(discord.Private(fmt.Sprintf("Got it — Autobot is drafting and posting the re-work comment on PR #%d and removing this post.", act.num)))
		go func(wsCopy *store.Workspace, itemCopy store.MergeReadyItem, tok, directive, who, threadID string) {
			defer survive("discord rework modal", nil)
			bgCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			commentBody, modelUsed, derr := s.draftReworkComment(bgCtx, wsCopy, &itemCopy, directive)
			if derr != nil {
				log.Printf("discord rework draft (%s #%d): %v", wsCopy.Name, itemCopy.Number, derr)
				if b, _ := s.bot(wsCopy); b != nil && threadID != "" {
					_, _ = b.Send(bgCtx, threadID, discord.Message{Text: fmt.Sprintf("⚠️ Could not draft re-work comment for PR #%d: %v", itemCopy.Number, derr)})
				}
				return
			}
			if _, _, cerr := s.gh.Comment(bgCtx, tok, wsCopy.Name, itemCopy.Number, commentBody); cerr != nil {
				log.Printf("discord rework post (%s #%d): %v", wsCopy.Name, itemCopy.Number, cerr)
				if b, _ := s.bot(wsCopy); b != nil && threadID != "" {
					_, _ = b.Send(bgCtx, threadID, discord.Message{Text: fmt.Sprintf("⚠️ Could not post re-work comment on PR #%d: %v", itemCopy.Number, cerr)})
				}
				return
			}
			_ = s.st.SetCaseValue(itemCopy.CaseUUID, "rework_request", commentBody, "rework")
			if itemCopy.HeadSHA != "" {
				_ = s.st.SetCaseValue(itemCopy.CaseUUID, "rework_request_sha", itemCopy.HeadSHA, "rework")
				_ = s.st.SetCaseValue(itemCopy.CaseUUID, "merge_ready:dismissed_sha", itemCopy.HeadSHA, "merge_ready")
			}
			_ = s.st.AddEvent(wsCopy.ID, nil, fmt.Sprintf("requested re-work on pull request #%d via Discord by %s (Autobot drafted via %s)", itemCopy.Number, who, modelUsed))
			s.removeMergeForumPost(bgCtx, wsCopy, itemCopy.Number, threadID, fmt.Sprintf("Re-work requested by **%s** on Discord", who))
		}(act.targetWS, *it, token, note, act.who, act.channelID)

	case "frm":
		steering := fieldVal("steering")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		newRunID, err := s.startSuperReviewForPR(ctx, act.targetWS, act.num, act.who+" (Discord)", steering)
		if err != nil {
			w.Write(discord.Private(fmt.Sprintf("Could not start Frontier Review for PR #%d: %v", act.num, err)))
			return
		}
		if it, ierr := s.st.MergeReadyPR(act.targetWS.ID, act.num); ierr == nil && it != nil && it.HeadSHA != "" {
			_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "super:"+it.HeadSHA, "merge_ready")
		}
		runLink := fmt.Sprintf("run #%d", newRunID)
		if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
			runLink = fmt.Sprintf("[run #%d](%s%s/workflow-runs/%d)", newRunID, base, act.targetWS.Path(), newRunID)
		}
		w.Write(discord.Private(fmt.Sprintf("Started Frontier Review for PR #%d (%s). Removing this post until the new review finishes.", act.num, runLink)))
		go func(fallbackThread string) {
			if strings.HasPrefix(discord.API, "https://discord.com") {
				time.Sleep(1500 * time.Millisecond)
			}
			s.removeMergeForumPost(context.Background(), act.targetWS, act.num, fallbackThread, fmt.Sprintf("Frontier Review started by **%s** — awaiting results", act.who))
		}(act.channelID)

	default:
		w.Write(discord.Private("Unknown modal action."))
	}
}

const (
	conflictNudgeDelay  = 48 * time.Hour     // wait 2 days of merge conflicts before nudging author
	conflictCloseDelay  = 7 * 24 * time.Hour // wait 7 days after rebase nudge before auto-closing
	conflictHerdEvery   = 10 * time.Minute   // GraphQL conflict scan cadence per workspace
	chatPurgeMaxAge     = 24 * time.Hour     // delete non-bot, non-pinned messages in #autobot after 24h
	chatPurgeEvery      = 10 * time.Minute   // non-bot chat sweep cadence per #text merge channel
	maxHerdActionsSweep = 5                  // burst cap on nudges/closes per workspace per sweep
)

func (s *Server) clockNow() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func rebaseRequestComment(author, baseRef string) string {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "main"
	}
	mention := ""
	if strings.TrimSpace(author) != "" {
		mention = "@" + strings.TrimSpace(author) + " "
	}
	return fmt.Sprintf(
		"Hi %s— this PR currently has merge conflicts with `%s`.\n\n"+
			"Could you please rebase onto `%s` (or merge `%s` into your branch) and push an update so review, CI, and merge can proceed?\n\n"+
			"*Note: If this PR isn't rebased within **7 days**, Autobot will automatically close it to keep the review queue clean. You're always welcome to rebase and reopen it anytime!*",
		mention, baseRef, baseRef, baseRef,
	)
}

func rebaseRequestDM(wsName string, number int, title, baseRef string) string {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "main"
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", wsName, number)
	label := fmt.Sprintf("**%s #%d**", wsName, number)
	if t := strings.TrimSpace(title); t != "" {
		label += fmt.Sprintf(" (%s)", t)
	}
	return fmt.Sprintf(
		"Hi! Your PR %s currently has merge conflicts with `%s`:\n%s\n\n"+
			"Could you please rebase onto `%s` and push an update when you get a chance? "+
			"If it isn't rebased within **7 days**, Autobot will automatically close it (you can always rebase and reopen it anytime).",
		label, baseRef, prURL, baseRef,
	)
}

func autoCloseConflictComment(author, baseRef string) string {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "main"
	}
	mention := ""
	if strings.TrimSpace(author) != "" {
		mention = "@" + strings.TrimSpace(author) + " "
	}
	return fmt.Sprintf(
		"Hi %s— closing this PR automatically because it has remained un-rebased with merge conflicts against `%s` for 7 days since the rebase reminder.\n\n"+
			"Whenever you're ready, feel free to rebase onto `%s` and reopen it — Autobot will automatically pick it back up!",
		mention, baseRef, baseRef,
	)
}

func autoCloseConflictDM(wsName string, number int, title, baseRef string) string {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "main"
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", wsName, number)
	label := fmt.Sprintf("**%s #%d**", wsName, number)
	if t := strings.TrimSpace(title); t != "" {
		label += fmt.Sprintf(" (%s)", t)
	}
	return fmt.Sprintf(
		"Heads up: Autobot just closed %s after 7 days with unresolved merge conflicts against `%s`:\n%s\n\n"+
			"Feel free to rebase onto `%s` and reopen it anytime!",
		label, baseRef, prURL, baseRef,
	)
}

// sendAuthorDiscordDM resolves an author's Discord handle (from explicitHandle, PR body, or their
// previous PRs) to a guild member ID and sends a direct message via the workspace's Discord bot.
// Missing handles or closed DMs are logged quietly without failing the calling GitHub action.
func (s *Server) sendAuthorDiscordDM(ctx context.Context, ws *store.Workspace, author, explicitHandle, prBody, text string) bool {
	if ws == nil || strings.TrimSpace(text) == "" {
		return false
	}
	forumID, _, _, _ := s.mergeQueueConfig(ws.ID)
	b, _ := s.bot(ws)
	if b == nil {
		return false
	}
	if forumID == "" {
		forumID, _ = s.st.DiscordForum(ws.ID)
	}
	if forumID == "" {
		if chs := s.discordChannelsForWorkspace(ctx, ws); len(chs) > 0 {
			forumID = chs[0].ID
		}
	}
	if forumID == "" {
		return false
	}
	handle := strings.TrimSpace(explicitHandle)
	if handle == "" && prBody != "" {
		handle = store.ParseDiscordHandle(prBody)
	}
	if handle == "" && author != "" {
		handle = s.st.AuthorDiscordHandle(author)
	}
	if handle == "" {
		return false
	}
	userID := s.resolveDiscordMemberID(ctx, b, forumID, handle)
	if userID == "" {
		return false
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := b.SendDM(dctx, userID, discord.Message{Text: text}); err != nil {
		log.Printf("discord DM to @%s (%s) for %s: %v", handle, userID, ws.Name, err)
		return false
	}
	return true
}

// maybePurgeMergeChannelChat periodically deletes non-bot, non-pinned human chat messages older
// than the workspace's configured ChatPurgeHours (from its Merge Queue canvas block; 0 = disabled)
// from a regular #text merge queue channel so the dashboard stays clean over time.
func (s *Server) maybePurgeMergeChannelChat(ctx context.Context, channelID string, b *discord.Bot) {
	if channelID == "" || b == nil {
		return
	}
	now := s.clockNow()
	s.herdMu.Lock()
	if s.lastPurgeAt != nil {
		if last := s.lastPurgeAt[channelID]; !last.IsZero() && now.Sub(last) < chatPurgeEvery {
			s.herdMu.Unlock()
			return
		}
	}
	s.herdMu.Unlock()
	// Resolve the active chat purge window from workspaces targeting channelID (smallest positive hours wins; 0 = off).
	purgeHours := 0
	if wss, err := s.st.AllWorkspaces(); err == nil {
		for i := range wss {
			ch, _, hrs, _ := s.mergeQueueConfig(wss[i].ID)
			if ch == channelID && hrs > 0 && (purgeHours == 0 || hrs < purgeHours) {
				purgeHours = hrs
			}
		}
	}
	s.maybePurgeMergeChannelChatWithHours(ctx, channelID, b, purgeHours)
}

func (s *Server) maybePurgeMergeChannelChatWithHours(ctx context.Context, channelID string, b *discord.Bot, purgeHours int) {
	if channelID == "" || b == nil || purgeHours <= 0 {
		return
	}
	maxAge := time.Duration(purgeHours) * time.Hour
	now := s.clockNow()
	s.herdMu.Lock()
	if s.lastPurgeAt == nil {
		s.lastPurgeAt = map[string]time.Time{}
	}
	if last := s.lastPurgeAt[channelID]; !last.IsZero() && now.Sub(last) < chatPurgeEvery {
		s.herdMu.Unlock()
		return
	}
	s.lastPurgeAt[channelID] = now
	s.herdMu.Unlock()

	deleted, err := b.PurgeHumanMessagesOlderThan(ctx, channelID, maxAge, now)
	if err != nil {
		log.Printf("purging old human messages in Discord merge channel %s: %v", channelID, err)
		return
	}
	if deleted > 0 {
		log.Printf("purged %d non-bot message(s) older than %dh from Discord merge channel %s", deleted, purgeHours, channelID)
	}
}

// herdConflictedPRs scans open PRs every 10 minutes for workspaces whose live PR canvas has at
// least one linked PR Conflict event block. All conflict nudges, DMs, delays, copy, and auto-close
// rules live on the visual PR canvas — never hardcoded in Go.
func (s *Server) herdConflictedPRs(ctx context.Context, wsByID map[int64]*store.Workspace) {
	now := s.clockNow()
	for id, ws := range wsByID {
		if ctx.Err() != nil {
			return
		}
		s.herdMu.Lock()
		if s.lastHerdAt == nil {
			s.lastHerdAt = map[int64]time.Time{}
		}
		if last := s.lastHerdAt[id]; !last.IsZero() && now.Sub(last) < conflictHerdEvery {
			s.herdMu.Unlock()
			continue
		}
		s.lastHerdAt[id] = now
		s.herdMu.Unlock()

		s.scanCanvasPRConflicts(ctx, ws)
	}
}

func (s *Server) herdWorkspaceConflictedPRs(ctx context.Context, ws *store.Workspace) {
	if ws == nil || s.facts(ctx, ws).private {
		return
	}
	token, err := s.token(ws)
	if err != nil || token == "" {
		return
	}
	prs, err := s.gh.OpenPRConflicts(ctx, token, ws.Name)
	if err != nil {
		log.Printf("conflict herder (%s): %v", ws.Name, err)
		return
	}
	now := s.clockNow()
	actions := 0
	for _, pr := range prs {
		if ctx.Err() != nil {
			return
		}
		if pr.Number <= 0 || pr.Draft || pr.HeadSHA == "" {
			continue
		}
		switch pr.Mergeable {
		case "MERGEABLE":
			// Conflict resolved: reset any active conflict/rebase timers cleanly.
			c, cerr := s.st.CaseByNumber(ws.ID, pr.Number)
			if cerr != nil || c == nil {
				continue
			}
			vals, _ := s.st.CaseValues(c.UUID)
			for _, k := range []string{"conflict_first_seen_sha", "conflict_first_seen_at", "rebase_requested_sha", "rebase_requested_at", "auto_close_failed_sha"} {
				if vals[k] != "" {
					_ = s.st.SetCaseValue(c.UUID, k, "", "rebase")
				}
			}
		case "CONFLICTING":
			c, cerr := s.st.CaseByNumber(ws.ID, pr.Number)
			if cerr != nil || c == nil {
				c, _, cerr = s.st.OpenCase(ws, pr.Number, "pr", pr.Title, "")
				if cerr != nil || c == nil {
					continue
				}
			}
			vals, _ := s.st.CaseValues(c.UUID)
			if !strings.EqualFold(vals["conflict_first_seen_sha"], pr.HeadSHA) {
				nowStr := now.UTC().Format(time.RFC3339)
				_ = s.st.SetCaseValue(c.UUID, "conflict_first_seen_sha", pr.HeadSHA, "rebase")
				_ = s.st.SetCaseValue(c.UUID, "conflict_first_seen_at", nowStr, "rebase")
				// Only clear an earlier rebase request if the author pushed a new commit (SHA changed).
				if vals["rebase_requested_sha"] != "" && !strings.EqualFold(vals["rebase_requested_sha"], pr.HeadSHA) {
					_ = s.st.SetCaseValue(c.UUID, "rebase_requested_sha", "", "rebase")
					_ = s.st.SetCaseValue(c.UUID, "rebase_requested_at", "", "rebase")
					_ = s.st.SetCaseValue(c.UUID, "auto_close_failed_sha", "", "rebase")
					vals["rebase_requested_sha"] = ""
					vals["rebase_requested_at"] = ""
					vals["auto_close_failed_sha"] = ""
				}
				vals["conflict_first_seen_sha"] = pr.HeadSHA
				vals["conflict_first_seen_at"] = nowStr
			}

			if actions >= maxHerdActionsSweep {
				continue
			}
			baseRef := strings.TrimSpace(pr.BaseRef)
			if baseRef == "" {
				baseRef = "main"
			}

			// Step 1: Not yet nudged for this SHA -> wait 2 full days, then ping on GitHub + Discord DM.
			if !strings.EqualFold(vals["rebase_requested_sha"], pr.HeadSHA) {
				firstSeen, perr := time.Parse(time.RFC3339, vals["conflict_first_seen_at"])
				if perr != nil || now.Sub(firstSeen) < conflictNudgeDelay {
					continue
				}
				if _, _, cerr := s.gh.Comment(ctx, token, ws.Name, pr.Number, rebaseRequestComment(pr.Author, baseRef)); cerr != nil {
					log.Printf("conflict herder nudge comment (%s #%d): %v", ws.Name, pr.Number, cerr)
					continue
				}
				nowStr := now.UTC().Format(time.RFC3339)
				_ = s.st.SetCaseValue(c.UUID, "rebase_requested_sha", pr.HeadSHA, "rebase")
				_ = s.st.SetCaseValue(c.UUID, "rebase_requested_at", nowStr, "rebase")
				_ = s.st.SetCaseValue(c.UUID, "merge_ready:dismissed_sha", pr.HeadSHA, "merge_ready")
				dmSent := s.sendAuthorDiscordDM(ctx, ws, pr.Author, "", pr.Body, rebaseRequestDM(ws.Name, pr.Number, pr.Title, baseRef))
				_ = s.st.AddEvent(ws.ID, nil, fmt.Sprintf("auto-nudged @%s to rebase pull request #%d onto %s (discord_dm=%v, 7-day auto-close timer started)", pr.Author, pr.Number, baseRef, dmSent))
				s.removeMergeForumPost(ctx, ws, pr.Number, "", fmt.Sprintf("Auto-nudged @%s to rebase (7-day timer started)", pr.Author))
				actions++
				continue
			}

			// Step 2: Already nudged for this SHA -> wait 7 full days, then auto-close cleanly.
			if strings.EqualFold(vals["auto_close_failed_sha"], pr.HeadSHA) {
				continue
			}
			requestedAt, perr := time.Parse(time.RFC3339, vals["rebase_requested_at"])
			if perr != nil {
				// Backfill timestamp for legacy manual rebase requests so every PR gets a full 7-day grace window.
				_ = s.st.SetCaseValue(c.UUID, "rebase_requested_at", now.UTC().Format(time.RFC3339), "rebase")
				continue
			}
			if now.Sub(requestedAt) < conflictCloseDelay {
				continue
			}
			if cerr := s.gh.ClosePullRequest(ctx, token, ws.Name, pr.Number); cerr != nil {
				log.Printf("conflict herder auto-close (%s #%d): %v", ws.Name, pr.Number, cerr)
				if !github.IsTransient(cerr) {
					_ = s.st.SetCaseValue(c.UUID, "auto_close_failed_sha", pr.HeadSHA, "rebase")
				}
				continue
			}
			if _, _, cerr := s.gh.Comment(ctx, token, ws.Name, pr.Number, autoCloseConflictComment(pr.Author, baseRef)); cerr != nil {
				log.Printf("conflict herder closing comment (%s #%d): %v", ws.Name, pr.Number, cerr)
			}
			s.sendAuthorDiscordDM(ctx, ws, pr.Author, "", pr.Body, autoCloseConflictDM(ws.Name, pr.Number, pr.Title, baseRef))
			_ = s.st.MarkItemClosed(ws.ID, pr.Number)
			_ = s.st.AddEvent(ws.ID, nil, fmt.Sprintf("auto-closed pull request #%d after 7 days with unresolved merge conflicts", pr.Number))
			s.removeMergeForumPost(ctx, ws, pr.Number, "", "Auto-closed after 7 days with unresolved merge conflicts")
			actions++
		}
	}
}
