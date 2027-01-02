package web

import (
	"bytes"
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
	mu        sync.Mutex
	entries   map[string]prGateEntry
	inFlight  map[string]bool
	botGuild  map[string]string           // cached Discord bot token hash/prefix -> primary guildID
	memberIDs map[string]memberCacheEntry // cached "guildID:lower(handle)" -> userID
}

// formatAuthorDiscordMention resolves a PR author's linked Discord handle (from the current PR
// body, any prior PR's Discord line, or the GitHub username itself) into a clickable Discord
// <@userID> mention via the workspace's attached Discord bot so herding pings in channels like
// #autobot notify the author directly. Falls back to @<github_author>.
func (s *Server) formatAuthorDiscordMention(ctx context.Context, ws *store.Workspace, author, prBody string) string {
	cleanAuthor := strings.TrimPrefix(strings.TrimSpace(author), "@")
	fallback := "@" + cleanAuthor
	if ws == nil || cleanAuthor == "" {
		return fallback
	}
	b, _ := s.bot(ws)
	if b == nil {
		return fallback
	}
	var candidates []string
	seen := map[string]bool{}
	addCand := func(h string) {
		h = strings.TrimSpace(strings.TrimPrefix(h, "@"))
		if h == "" {
			return
		}
		key := strings.ToLower(h)
		if !seen[key] {
			seen[key] = true
			candidates = append(candidates, h)
		}
	}
	addCand(store.ParseDiscordHandle(prBody))
	for _, h := range s.st.AuthorDiscordHandles(cleanAuthor) {
		addCand(h)
	}
	addCand(cleanAuthor)

	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, h := range candidates {
		if uid := s.resolveDiscordMemberID(rctx, b, h); uid != "" {
			return "<@" + uid + ">"
		}
	}
	return fallback
}

// resolveDiscordMemberID resolves a contributor's Discord handle to a Discord user snowflake in
// the bot's guild so channel herding pings can use real <@userID> mentions. Cached in RAM.
func (s *Server) resolveDiscordMemberID(ctx context.Context, b *discord.Bot, handle string) string {
	handle = strings.TrimSpace(strings.TrimPrefix(handle, "@"))
	if b == nil || handle == "" {
		return ""
	}
	botKey := b.Token
	if len(botKey) > 16 {
		botKey = botKey[:16]
	}
	s.mergeGates.mu.Lock()
	guildID := s.mergeGates.botGuild[botKey]
	s.mergeGates.mu.Unlock()
	if guildID == "" {
		texts, forums, err := b.Channels(ctx)
		if err != nil {
			return ""
		}
		for _, ch := range append(texts, forums...) {
			if ch.GuildID != "" {
				guildID = ch.GuildID
				break
			}
		}
		if guildID == "" {
			return ""
		}
		s.mergeGates.mu.Lock()
		if s.mergeGates.botGuild == nil {
			s.mergeGates.botGuild = map[string]string{}
		}
		s.mergeGates.botGuild[botKey] = guildID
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
		if g.Merged {
			_ = s.st.MarkItemMerged(ws.ID, num)
		} else {
			_ = s.st.MarkItemClosed(ws.ID, num)
		}
		return
	}
	if g.HeadSHA != "" && prevSHA != "" && g.HeadSHA != prevSHA {
		_ = s.st.UpdateItemHeadSHA(ws.ID, num, g.HeadSHA)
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
					if l.Merged {
						_ = s.st.MarkItemMerged(ws.ID, l.Number)
					} else {
						_ = s.st.MarkItemClosed(ws.ID, l.Number)
					}
					s.mergeGates.clearPrefix(fmt.Sprintf("%d:%d:", ws.ID, l.Number))
					mu.Lock()
					closedCount++
					mu.Unlock()
					continue
				}
				if l.HeadSHA != "" && it.HeadSHA != "" && l.HeadSHA != it.HeadSHA {
					_ = s.st.UpdateItemHeadSHA(ws.ID, l.Number, l.HeadSHA)
					s.mergeGates.clearPrefix(fmt.Sprintf("%d:%d:", ws.ID, l.Number))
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
		if err == nil && len(rawItems) > 0 {
			var ready []store.MergeReadyItem
			for _, it := range rawItems {
				verdict, _ := effectiveMergeVerdict(it)
				if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
					ready = append(ready, it)
				}
			}
			if len(ready) > 0 {
				_ = s.fetchPRGates(wctx, wsByID, ready, 35*time.Second)
			}
		}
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
	TentativeReady      bool   // true when review verdict is "Tentative Merge Ready" (code clean, other-hardware tests unrun)
	TestGapIdeal        string // ideal verification condition from ## Hardware Verification Gap
	TestGapDeviation    string // current coverage / deviation from ideal
	TestGapRisk         string // merge risk assessment based on testing done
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
	MergeApproved       bool   // true when a maintainer checked "Merge Approved" on HeadSHA
	MergeApprovedBy     string // actor who marked Merge Approved on HeadSHA
	MergeApprovedURL    string // POST endpoint to toggle Merge Approved
	CloseQueued         bool   // true when a maintainer checked "Close" on HeadSHA
	CloseQueuedBy       string // actor who marked Close on HeadSHA
	CloseQueuedURL      string // POST endpoint to toggle Close
	TestingRequired     bool   // true when PR is in "Testing Required" status (active test run or explicit maintainer hold)
	TestingRequiredBy   string // actor who requested testing on HeadSHA
	TestingRequiredNote string // maintainer's requested testing purpose/instructions
	TestingClearURL     string // POST endpoint to clear Testing Required hold
	CIURL               string
	GitHubGatePills     []gatePill
	PurposePlain        string // 2-line plain-English purpose of the PR
	AssessmentLine      string // e.g. "gemini-4-neon reviewed, ready to merge"
	HasTests                   bool
	ShowExperimentalTesting    bool
	TestRecommended            bool
	TestRecommendationSummary  string
	TestRecommendationEstTime  string
	TestRecommendationHardware string
	TestRecommendationHTML     template.HTML
	TestOutcome             string // "passed", "failed", "inconclusive", "running", "recommended", ""
	TestAlreadyPassed       bool
	TestFailed              bool
	HasPostTestRisk         bool
	PostTestRiskLabel       string
	PostTestRiskTone        string // "risk-low", "risk-med", "risk-high"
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
	OverviewHTML        template.HTML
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

var mergeRiskLevelRE = regexp.MustCompile(`(?i)^(?:[-*+]\s+)?(?:level\s*:\s*)?(Low|Medium[- ]High|Medium|High)\b`)

// parsePostReviewRisk extracts an explicit post-review "Merge Risk: Low|Medium|High" heading or
// a "## Merge Risk" section's "**Level:** Low|Medium|High" line across summary/report texts.
func parsePostReviewRisk(texts ...string) string {
	for _, raw := range texts {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean := strings.ReplaceAll(htmlTagRE.ReplaceAllString(raw, ""), "**", "")
		if m := postRiskRE.FindStringSubmatch(clean); len(m) >= 2 {
			return strings.TrimSpace(m[1])
		}
		if sec := extractSectionMD(raw, "Merge Risk"); sec != "" {
			secClean := strings.ReplaceAll(htmlTagRE.ReplaceAllString(sec, ""), "**", "")
			for _, line := range strings.Split(secClean, "\n") {
				l := strings.TrimSpace(line)
				if l == "" {
					continue
				}
				if m := mergeRiskLevelRE.FindStringSubmatch(l); len(m) >= 2 {
					return strings.TrimSpace(m[1])
				}
				break
			}
		}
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

var (
	topOrderedItemRE = regexp.MustCompile(`^\d+[.)]\s+\S`)
	topBulletItemRE  = regexp.MustCompile(`^[-*+]\s+\S`)
	noneSectionRE    = regexp.MustCompile(`(?i)^(?:none|n/a|no\s+(?:blockers?|issues?|findings?|should[- ]fix(?:es)?|nits?|simplifications?|remaining\s+\w+)(?:\s+found|\s+identified|\s+remaining)?)\.?\s*$`)
)

// countSectionItems counts top-level findings in a Markdown review section (numbered items,
// top-level bullets, or H3 subheadings), returning 0 for empty or "None." sections.
func countSectionItems(md string) int {
	md = strings.TrimSpace(md)
	if md == "" || noneSectionRE.MatchString(md) {
		return 0
	}
	inFence := false
	listCount := 0
	headingCount := 0
	nonEmpty := 0
	for _, raw := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" {
			continue
		}
		nonEmpty++
		// Only count unindented (0-1 leading spaces) top-level list items so nested sub-bullets
		// inside a finding do not inflate the count.
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		if indent <= 1 {
			if topOrderedItemRE.MatchString(trimmed) || topBulletItemRE.MatchString(trimmed) {
				listCount++
				continue
			}
			if strings.HasPrefix(trimmed, "### ") || strings.HasPrefix(trimmed, "#### ") {
				headingCount++
			}
		}
	}
	if listCount > 0 {
		return listCount
	}
	if headingCount > 0 {
		return headingCount
	}
	if nonEmpty > 0 {
		return 1
	}
	return 0
}

func syncFindingStats(existing []findingStat, blockers, shouldFix, simplify, nits int) []findingStat {
	bTone := "ok"
	if blockers > 0 {
		bTone = "bad"
	}
	sTone := "ok"
	if shouldFix > 0 {
		sTone = "warn"
	}
	if len(existing) == 0 && blockers == 0 && shouldFix == 0 && simplify == 0 && nits == 0 {
		return nil
	}
	out := []findingStat{
		{Label: "Blockers", Count: blockers, Tone: bTone},
		{Label: "Should fix", Count: shouldFix, Tone: sTone},
	}
	if simplify > 0 {
		out = append(out, findingStat{Label: "Simplify", Count: simplify, Tone: "muted"})
	}
	out = append(out, findingStat{Label: "Nits", Count: nits, Tone: "muted"})
	return out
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

var overviewDetailsRE = regexp.MustCompile(`(?is)<details>\s*<summary>\s*(?:<strong>)?\s*Overview\s*(?:</strong>)?\s*</summary>\s*(.*?)\s*</details>`)

// extractOverviewMD returns the plain-English Overview of what the latest version of the patch
// does overall, checking `## Overview` in the full review report first and falling back to a
// collapsed `<details><summary><strong>Overview</strong></summary>` block in the compact summary.
func extractOverviewMD(summary, report string) string {
	if md := strings.TrimSpace(extractSectionMD(report, "Overview", "Patch Overview", "Plain-English Overview")); md != "" {
		return md
	}
	if m := overviewDetailsRE.FindStringSubmatch(summary); len(m) == 2 {
		if md := strings.TrimSpace(m[1]); md != "" {
			return md
		}
	}
	if md := strings.TrimSpace(extractSectionMD(summary, "Overview", "Patch Overview", "Plain-English Overview")); md != "" {
		return md
	}
	return ""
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

// workspaceTestingHardware resolves enabled & online test hardware reachable from startNodeID on a
// workspace's dedicated Testing canvas (ignoring disconnected nodes; if no reachable Agent/TestRun
// filters specific machines, all enabled & online workspace machines qualify).
func (s *Server) workspaceTestingHardware(ws *store.Workspace, g workflow.Graph, startNodeID string) []string {
	views, err := s.machineViews(ws)
	if err != nil || len(views) == 0 {
		return nil
	}
	reach := map[string]bool{}
	if startNodeID != "" {
		reach = g.ReachableFrom(startNodeID)
	}
	allowedSet := map[int64]bool{}
	hasFilter := false
	allowsAny := false
	for _, n := range g.Nodes {
		if len(reach) > 0 && !reach[n.ID] {
			continue
		}
		switch n.Type {
		case workflow.Agent:
			if a, err := s.agentSettings(n, workflow.Testing); err == nil {
				if a.AnyMachine {
					allowsAny = true
				} else if len(a.Machines) > 0 {
					hasFilter = true
					for _, id := range a.Machines {
						allowedSet[id] = true
					}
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
		if hasFilter && !allowsAny && !allowedSet[mv.ID] {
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
		return evID, tg, s.workspaceTestingHardware(ws, tg, evID)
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
			case strings.Contains(low, "do not merge") || strings.Contains(low, "not worth") || strings.Contains(low, "superseded") || strings.Contains(low, "obsolete"):
				return "do_not_merge", "Do not merge"
			case strings.Contains(low, "changes requested") || strings.Contains(low, "request changes") || strings.Contains(low, "not ready to merge"):
				return "changes_requested", "Changes requested"
			case strings.Contains(low, "tentative merge ready") || strings.Contains(low, "tentatively ready to merge"):
				return "ready", "Tentative merge ready"
			case strings.Contains(low, "ready to merge") || strings.Contains(low, "recommendation: approve") || strings.Contains(low, "verdict: approve"):
				return "ready", "Ready to merge"
			}
			if checked >= 5 {
				break
			}
		}
	}
	return "other", "Reviewed"
}

var (
	gapPerCitationRE = regexp.MustCompile(`(?i)\s*\bper\s+` + "`?" + `[a-z0-9_./:-]+(?:\.[a-z]+(?::[0-9,\s–-]+)?)` + "`?" + `(?:\s+and\s+` + "`?" + `[a-z0-9_./:-]+(?::[0-9,\s–-]+)?` + "`?" + `)*`)
	gapParenFileRE   = regexp.MustCompile(`\([^)]*(?:\.py|\.rs|\.cu|\.md|\.txt|docs/|tests/|FLARE_RUN_)[^)]*\)`)
	gapAtSHARE       = regexp.MustCompile(`(?i)\s*\bat\s+[0-9a-f]{7,40}\b`)
	gapSpaceRE       = regexp.MustCompile(`\s+`)
)

// compactGapLine turns a verbose model-written Hardware Verification Gap line into a crisp,
// 2-second scannable plain-English bullet (no raw backticks, no doc line citations, no long
// parenthetical filename dumps, hard-capped to ~120 chars).
func compactGapLine(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	s = gapPerCitationRE.ReplaceAllString(s, "")
	s = gapParenFileRE.ReplaceAllString(s, "")
	s = gapAtSHARE.ReplaceAllString(s, "")
	s = gapSpaceRE.ReplaceAllString(strings.TrimSpace(s), " ")
	s = strings.TrimRight(s, " ;,.")
	const maxLen = 120
	if len(s) <= maxLen {
		return s
	}
	// Prefer breaking at a clean clause boundary (semicolon, em-dash, or comma) before maxLen.
	cut := s[:maxLen]
	for _, sep := range []string{"; ", " — ", ", "} {
		if idx := strings.LastIndex(cut, sep); idx >= 45 {
			return strings.TrimRight(cut[:idx], " ;,.") + "…"
		}
	}
	if idx := strings.LastIndex(cut, " "); idx >= 45 {
		return strings.TrimRight(cut[:idx], " ;,.") + "…"
	}
	return cut + "…"
}

// parseHardwareVerificationGap extracts the concise 3-part hardware verification gap summary
// (Ideal, Gap/Deviation, Risk) emitted with Tentative Merge Ready, compacted for 2-second scanning.
func parseHardwareVerificationGap(texts ...string) (ideal, deviation, risk string) {
	extract := func(block string) {
		for _, raw := range strings.Split(block, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			clean := strings.TrimLeft(line, "-*•> ")
			key, val, ok := strings.Cut(clean, ":")
			if !ok {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(strings.Trim(key, "*_` ")))
			v := strings.TrimSpace(strings.TrimLeft(val, "*_` "))
			v = strings.TrimSuffix(v, "**")
			v = compactGapLine(v)
			if v == "" {
				continue
			}
			switch {
			case ideal == "" && (strings.HasPrefix(k, "ideal condition") || k == "ideal" || strings.HasPrefix(k, "ideal verification")):
				ideal = v
			case deviation == "" && (strings.HasPrefix(k, "current deviation") || strings.HasPrefix(k, "current coverage") || k == "deviation" || k == "gap" || strings.HasPrefix(k, "tested / gap") || strings.HasPrefix(k, "deviation to current")):
				deviation = v
			case risk == "" && (strings.HasPrefix(k, "merge risk assessment") || strings.HasPrefix(k, "risk assessment") || k == "merge risk" || k == "risk"):
				risk = v
			}
		}
	}
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			continue
		}
		if sec := extractSectionMD(t, "Hardware Verification Gap", "Verification Gap", "Tests Requested / Not Done"); sec != "" {
			extract(sec)
		}
		if ideal == "" || deviation == "" || risk == "" {
			extract(t)
		}
		if ideal != "" && deviation != "" && risk != "" {
			break
		}
	}
	return ideal, deviation, risk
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
			IsSuper: m.Frontier || (superModel != "" && strings.EqualFold(m.Model, superModel)),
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

func mergeFilterURL(basePath, show, ws, label, searchQ string) string {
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
	if strings.TrimSpace(searchQ) != "" {
		v.Set("q", strings.TrimSpace(searchQ))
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
// matching for legacy pre-SHA-stamped records). When both are full SHAs (len >= 12), requires
// exact case-insensitive equality rather than only a 7-char prefix.
func shaMatches(headSHA, artifactSHA string) bool {
	headSHA = strings.TrimSpace(headSHA)
	artifactSHA = strings.TrimSpace(artifactSHA)
	if headSHA == "" || artifactSHA == "" {
		return true
	}
	if len(headSHA) >= 12 && len(artifactSHA) >= 12 {
		return strings.EqualFold(headSHA, artifactSHA)
	}
	return !prIsStale(headSHA, artifactSHA)
}

// testOutcomeForItem computes the atomic testing state for it's current commit:
//   - "failed": completed hardware test_runs failed/errored OR Test Engineer report explicitly reported FAIL on current SHA
//   - "running": Testing canvas workflow run is currently queued/running for current SHA
//   - "passed": completed hardware test passed OR Test Engineer report explicitly reported PASS on current SHA
//   - "inconclusive": Test Engineer report exists for current SHA without an explicit PASS/FAIL verdict (never treated as Passed)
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
	if it.ActiveTestRunID > 0 || runState == "running" || runState == "queued" || (it.TestOutcome == "queued" && shaMatches(it.HeadSHA, it.TestReportSHA)) {
		return "running"
	}
	if runState == "passed" || reportOutcome == "passed" {
		return "passed"
	}
	if it.TestOutcome == "declined" && shaMatches(it.HeadSHA, it.TestReportSHA) {
		return "declined"
	}
	if reportApplies {
		return "inconclusive"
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
	if postRisk := parsePostReviewRisk(it.ReviewSummary, it.ReviewReport); postRisk != "" {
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
	blockersMD := extractSectionMD(it.ReviewReport, "Blockers", "Blocking", "Must Fix", "Must-Fix")
	shouldFixMD := extractSectionMD(it.ReviewReport, "Should Fix", "Should-Fix")
	simplifyMD := extractSectionMD(it.ReviewReport, "Subtract / Simplify", "Subtract/Simplify", "Simplification")
	nitsMD := extractSectionMD(it.ReviewReport, "Nits", "Minor / Nits")
	overviewMD := ""
	if verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA) {
		if co, ok := parseCachedPatchOverview(it.PatchOverviewRaw, it.HeadSHA); ok {
			overviewMD = co.Markdown
		} else if existing := extractOverviewMD(it.ReviewSummary, it.ReviewReport); existing != "" {
			overviewMD = existing
		} else if strings.TrimSpace(it.ReviewReport) != "" {
			s.distillPatchOverviewAsync(ws, it)
		}
	}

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
	// External Frontier Reviews store a prose executive summary rather than a formatted
	// "Blockers: N · Should fix: M · Subtract/Simplify: K · Nits: J" line. Fall back to counting
	// top-level items directly from the extracted report sections so counts never show 0 when
	// real findings are present.
	if blockersCnt == 0 {
		if n := countSectionItems(blockersMD); n > 0 {
			blockersCnt = n
		}
	}
	if shouldFixCnt == 0 {
		if n := countSectionItems(shouldFixMD); n > 0 {
			shouldFixCnt = n
		}
	}
	if simplifyCnt == 0 {
		if n := countSectionItems(simplifyMD); n > 0 {
			simplifyCnt = n
		}
	}
	if nitsCnt == 0 {
		if n := countSectionItems(nitsMD); n > 0 {
			nitsCnt = n
		}
	}
	findings = syncFindingStats(findings, blockersCnt, shouldFixCnt, simplifyCnt, nitsCnt)

	leadModel := it.FinalModel
	if leadModel == "" && len(modelChips) > 0 {
		leadModel = modelChips[0].Model
	}
	testReqRec, testingRequired := isTestingRequired(it, testOutcome)
	testingReqBy, testingReqNote := "", ""
	if testingRequired && testReqRec != nil {
		testingReqBy = testReqRec.By
		testingReqNote = testReqRec.Note
	}
	tentativeReady := verdict == "ready" && strings.EqualFold(vlabel, "Tentative merge ready")
	var testGapIdeal, testGapDeviation, testGapRisk string
	if tentativeReady {
		testGapIdeal, testGapDeviation, testGapRisk = parseHardwareVerificationGap(it.ReviewSummary, it.ReviewReport)
	}
	verdictPhrase := strings.ToLower(vlabel)
	if stale {
		verdictPhrase = "stale — new commits pushed since review"
	} else if testOutcome == "failed" {
		verdictPhrase = "rework required — hardware test failed on this commit"
	} else if testingRequired {
		verdictPhrase = "testing required"
	} else if verdict == "ready" && testOutcome == "passed" {
		verdictPhrase = "ready to merge (tests passed)"
	} else if tentativeReady {
		verdictPhrase = "tentative merge ready — tests requested / not done"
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
	parsedRec := parseTestRecSummary(testRecMD)
	testRecSummary := strings.TrimSpace(parsedRec.WhatNeeded)
	if testRecSummary == "" && testRecMD != "" {
		testRecSummary = firstSummaryParagraph(testRecMD)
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
		testState, testTone = "Testing Required · Running", "warn"
	case "passed":
		testState, testTone = "Passed", "ok"
	case "inconclusive":
		if testingRequired {
			testState, testTone = "Testing Required · Inconclusive", "warn"
		} else {
			testState, testTone = "Inconclusive · check report", "warn"
		}
	case "recommended":
		testState, testTone = "Testing recommended (optional)", "warn"
	default:
		if testingRequired {
			testState, testTone = "Testing Required", "warn"
		}
	}
	postTestRiskRaw := ""
	if reportApplies {
		postTestRiskRaw = strings.TrimSpace(it.PostTestRisk)
		if postTestRiskRaw == "" {
			postTestRiskRaw = store.ParsePostTestRisk(it.TestEngineerReport)
		}
	}
	if testOutcome == "failed" {
		postTestRiskRaw = "do_not_merge"
	}
	postTestRiskLabel, postTestRiskTone := "", ""
	switch postTestRiskRaw {
	case "do_not_merge":
		postTestRiskLabel, postTestRiskTone = "Failed — Do Not Merge", "risk-high"
	case "low", "medium", "medium_high", "high":
		postTestRiskLabel, postTestRiskTone = formatMergeRisk(postTestRiskRaw)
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
	mergeAppRec, mergeApproved := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA)
	mergeApprovedBy := ""
	if mergeApproved && mergeAppRec != nil {
		mergeApprovedBy = mergeAppRec.By
	}
	closeQRec, closeQueued := parseMergeApproval(it.CloseQueuedRaw, it.HeadSHA)
	closeQueuedBy := ""
	if closeQueued && closeQRec != nil {
		closeQueuedBy = closeQRec.By
	}
	if mergeApproved {
		closeQueued = false
		closeQueuedBy = ""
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
		MergeApproved:       mergeApproved && !testingRequired,
		MergeApprovedBy:     mergeApprovedBy,
		MergeApprovedURL:    fmt.Sprintf("%s/merge-ready/%d/merge-approve", ws.Path(), it.Number),
		CloseQueued:         closeQueued && !testingRequired,
		CloseQueuedBy:       closeQueuedBy,
		CloseQueuedURL:      fmt.Sprintf("%s/merge-ready/%d/close-queue", ws.Path(), it.Number),
		TestingRequired:     testingRequired,
		TestingRequiredBy:   testingReqBy,
		TestingRequiredNote: testingReqNote,
		TestingClearURL:     fmt.Sprintf("%s/merge-ready/%d/test-clear", ws.Path(), it.Number),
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
		TentativeReady:      tentativeReady,
		TestGapIdeal:        testGapIdeal,
		TestGapDeviation:    testGapDeviation,
		TestGapRisk:         testGapRisk,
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
		ShowExperimentalTesting:    hasTests || testRecMD != "" || it.ActiveTestRunID > 0 || testingRequired,
		TestRecommended:            testRecMD != "",
		TestRecommendationSummary:  testRecSummary,
		TestRecommendationEstTime:  parsedRec.EstTime,
		TestRecommendationHardware: parsedRec.Hardware,
		TestRecommendationHTML:     s.renderMarkdownSafe(testRecMD),
		TestOutcome:             testOutcome,
		TestAlreadyPassed:       testOutcome == "passed",
		TestFailed:              testOutcome == "failed",
		HasPostTestRisk:         postTestRiskLabel != "",
		PostTestRiskLabel:       postTestRiskLabel,
		PostTestRiskTone:        postTestRiskTone,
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
		OverviewHTML:        s.renderMarkdownSafe(overviewMD),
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

type frontierModelOpt struct {
	Model  string
	Online int
	Total  int
	Status string
}

// frontierModelOptions returns the distinct frontier reviewer models configured for workspaces
// allIDs, annotated with how many reviewers are currently online/accepting jobs vs configured.
func (s *Server) frontierModelOptions(allIDs []int64) []frontierModelOpt {
	toks, err := s.st.ActiveReviewerTokens(allIDs)
	if err != nil || len(toks) == 0 {
		return nil
	}
	nowT := s.clockNow()
	byModel := map[string]*frontierModelOpt{}
	for _, tok := range toks {
		m := strings.TrimSpace(tok.ReviewerModel)
		if m == "" {
			continue
		}
		opt := byModel[m]
		if opt == nil {
			opt = &frontierModelOpt{Model: m}
			byModel[m] = opt
		}
		opt.Total++
		st := formatReviewerStatus(tok, 0, nowT)
		if st.Online {
			opt.Online++
		}
	}
	out := make([]frontierModelOpt, 0, len(byModel))
	for _, opt := range byModel {
		if opt.Online > 0 {
			opt.Status = fmt.Sprintf("%d online", opt.Online)
		} else {
			opt.Status = fmt.Sprintf("%d configured, offline", opt.Total)
		}
		out = append(out, *opt)
	}
	slices.SortFunc(out, func(a, b frontierModelOpt) int {
		if a.Online != b.Online {
			return b.Online - a.Online
		}
		return strings.Compare(strings.ToLower(a.Model), strings.ToLower(b.Model))
	})
	return out
}

func (s *Server) renderMergeReady(w http.ResponseWriter, r *http.Request, single *store.Workspace, allWSS []store.Workspace) {
	q := r.URL.Query()
	filterWS := strings.TrimSpace(q.Get("ws"))
	filterLabel := strings.TrimSpace(q.Get("label"))
	searchQ := strings.TrimSpace(q.Get("q"))
	decisionType := strings.TrimSpace(q.Get("dtype"))
	if decisionType != "approvals" && decisionType != "owner" && decisionType != "testing" {
		decisionType = ""
	}
	show := strings.TrimSpace(q.Get("show"))
	if show != "all" && show != "changes" && show != "stale" && show != "blocked" && show != "awaiting_ci" && show != "decisions" && show != "approved" && show != "close" && show != "testing" && show != "tentative" {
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
	rawApprovals, _ := s.st.PendingApprovalsForWorkspaces(allIDs)
	approvalStates, _ := s.st.PRApprovalGateStates(allIDs)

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

	matchesStatus := func(verdict string, tentative, stale, ghBlocked, awaitingCI, hasConflict, mergeApproved, closeQueued, testingReq, approvalHeld bool, mode string) bool {
		switch mode {
		case "ready":
			return verdict == "ready" && !stale && !ghBlocked && !testingReq && !approvalHeld
		case "tentative":
			return verdict == "ready" && tentative && !stale && !testingReq && !approvalHeld
		case "approved":
			return mergeApproved && !testingReq && !approvalHeld
		case "close":
			return closeQueued && !testingReq
		case "testing":
			return testingReq
		case "awaiting_ci":
			return verdict == "ready" && !stale && awaitingCI && !hasConflict && !testingReq && !approvalHeld
		case "blocked":
			return verdict == "ready" && !stale && ghBlocked && (hasConflict || !awaitingCI) && !testingReq && !approvalHeld
		case "stale":
			return verdict == "ready" && stale
		case "changes":
			return verdict == "changes_requested"
		case "decisions":
			return false // rendered via dedicated decision sections unless cross-tab search is active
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

	// Count & filter live workflow approvals matching workspace/search filters.
	var filteredApprovals []store.PendingApprovalItem
	for _, ap := range rawApprovals {
		if wsByID[ap.WorkspaceID] == nil {
			continue
		}
		if filterWS != "" && !strings.EqualFold(ap.WorkspaceName, filterWS) {
			continue
		}
		if searchQ != "" && !matchesPRSearch(ap.WorkspaceName, ap.ItemNumber, ap.ItemTitle+" "+ap.NodeName, "", "", searchQ) {
			continue
		}
		filteredApprovals = append(filteredApprovals, ap)
	}

	// Phase 1: compute tab counts, repo counts, and tag facets from the lightweight batch rows
	// (zero scratchpad reads, zero Goldmark rendering on filtered-out PRs).
	var freshReadyCount, tentativeReadyCount, mergeApprovedCount, closeQueuedCount, testingRequiredCount, awaitingCICount, blockedCount, staleReadyCount, changesCount, allCount int
	var pendingTestItems []store.MergeReadyItem
	var ownerDecisionItems []store.MergeReadyItem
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
		verdict, vlabel := effectiveMergeVerdict(it)
		tentative := verdict == "ready" && strings.EqualFold(vlabel, "Tentative merge ready")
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
		matchesSearch := matchesPRSearch(it.WorkspaceName, it.Number, it.Title, it.Author, it.AuthorDiscord, searchQ)
		tOut := testOutcomeForItem(it)
		needsTestDecision := tOut == "recommended" || (strings.TrimSpace(it.TestRecommendation) != "" && tOut == "")
		needsOwner := it.NeedsOwnerDecision && !(it.OwnerDecisionSHA != "" && shaMatches(it.HeadSHA, it.OwnerDecisionSHA))
		if needsOwner {
			if cb, ok := parseCachedOwnerBrief(it.OwnerBriefRaw, it.HeadSHA); ok && !cb.Needed {
				needsOwner = false
			}
		}
		_, mergeApproved := parseMergeApproval(it.MergeApprovedRaw, it.HeadSHA)
		_, closeQueued := parseMergeApproval(it.CloseQueuedRaw, it.HeadSHA)
		if mergeApproved {
			closeQueued = false
		}
		_, testingReq := isTestingRequired(it, tOut)
		apState := approvalStates[store.PRRef{WorkspaceID: it.WorkspaceID, Number: it.Number}]
		approvalHeld := apState.Pending || apState.DeniedOnHead
		inDecisions := needsTestDecision || needsOwner

		if ((searchQ != "" && matchesSearch) || (searchQ == "" && ((show == "decisions" && inDecisions) || matchesStatus(verdict, tentative, stale, ghBlocked, awaitingCI, hasConflict, mergeApproved, closeQueued, testingReq, approvalHeld, show)))) && hasLabel(it.Labels, filterLabel) {
			repoCounts[it.WorkspaceName]++
		}
		if filterWS != "" && !strings.EqualFold(it.WorkspaceName, filterWS) {
			continue
		}
		if hasLabel(it.Labels, filterLabel) && matchesSearch {
			allCount++
			if testingReq {
				testingRequiredCount++
			}
			if verdict == "ready" && tentative && !stale && !testingReq && !approvalHeld {
				tentativeReadyCount++
			}
			if mergeApproved && !testingReq && !approvalHeld {
				mergeApprovedCount++
			}
			if closeQueued && !testingReq {
				closeQueuedCount++
			}
			if verdict == "ready" && !stale && !ghBlocked && !testingReq && !approvalHeld {
				freshReadyCount++
			} else if verdict == "ready" && !stale && awaitingCI && !hasConflict && !testingReq && !approvalHeld {
				awaitingCICount++
			} else if verdict == "ready" && !stale && ghBlocked && !testingReq && !approvalHeld {
				blockedCount++
			} else if verdict == "ready" && stale {
				staleReadyCount++
			} else if verdict == "changes_requested" {
				changesCount++
			}
			if needsTestDecision {
				pendingTestItems = append(pendingTestItems, it)
			}
			if needsOwner {
				ownerDecisionItems = append(ownerDecisionItems, it)
			}
		}
		if searchQ != "" {
			if !matchesSearch {
				continue
			}
		} else if !matchesStatus(verdict, tentative, stale, ghBlocked, awaitingCI, hasConflict, mergeApproved, closeQueued, testingReq, approvalHeld, show) {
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
	if show == "decisions" && searchQ == "" {
		for _, ap := range rawApprovals {
			if wsByID[ap.WorkspaceID] != nil {
				repoCounts[ap.WorkspaceName]++
				repoTotals[ap.WorkspaceName]++
			}
		}
	}
	decisionsCount := len(filteredApprovals) + len(ownerDecisionItems) + len(pendingTestItems)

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
			card.RepoFilterURL = mergeFilterURL(basePath, show, nextWS, filterLabel, searchQ)
		}
		if card.PriorityLabel != "" {
			nextLbl := card.PriorityLabel
			if strings.EqualFold(filterLabel, card.PriorityLabel) {
				nextLbl = ""
			}
			card.PriorityFilterURL = mergeFilterURL(basePath, show, filterWS, nextLbl, searchQ)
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
				URL:    mergeFilterURL(basePath, show, filterWS, nextLbl, searchQ),
			})
		}
		cards = append(cards, card)
	}

	// Build Pending Decisions cards only when viewing the Pending Decisions tab (and not cross-tab search).
	var pendingApprovalCards []pendingApprovalCard
	var ownerDecisionCards []ownerDecisionCard
	var pendingTestCards []pendingTestCard
	pendingBriefCount := 0
	if show == "decisions" && searchQ == "" {
		nowT := s.clockNow()
		for _, ap := range filteredApprovals {
			ws := wsByID[ap.WorkspaceID]
			if ws == nil {
				continue
			}
			prURL := fmt.Sprintf("https://github.com/%s/pull/%d", ap.WorkspaceName, ap.ItemNumber)
			if ap.ItemKind == "issue" {
				prURL = fmt.Sprintf("https://github.com/%s/issues/%d", ap.WorkspaceName, ap.ItemNumber)
			}
			reqSummary, reqDetails := splitApprovalRequest(ap.Request)
			detailsLabel := "View details"
			if strings.Contains(reqDetails, "```diff") || strings.Contains(reqDetails, "diff --git") {
				detailsLabel = "View .github/* diff & details"
			}
			pendingApprovalCards = append(pendingApprovalCards, pendingApprovalCard{
				ApprovalID:    ap.ApprovalID,
				RunID:         ap.RunID,
				WorkspaceID:   ap.WorkspaceID,
				WorkspaceName: ap.WorkspaceName,
				WorkspacePath: ws.Path(),
				RepoShort:     discordRepoPrefix(ap.WorkspaceName),
				ItemNumber:    ap.ItemNumber,
				ItemKind:      ap.ItemKind,
				ItemTitle:     ap.ItemTitle,
				Author:        ap.ItemAuthor,
				NodeName:      ap.NodeName,
				RequestHTML:   s.renderMarkdownSafe(reqSummary),
				DetailsHTML:   s.renderMarkdownSafe(reqDetails),
				DetailsLabel:  detailsLabel,
				Question:      ap.Question,
				PRURL:         prURL,
				CaseURL:       fmt.Sprintf("%s/cases/%d", ws.Path(), ap.ItemNumber),
				RunURL:        fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), ap.RunID),
				DecideURL:     fmt.Sprintf("%s/workflow-runs/%d/approvals/%d", ws.Path(), ap.RunID, ap.ApprovalID),
				ExpiresIn:     formatExpiresIn(ap.ExpiresAt, nowT),
			})
		}
		for _, it := range ownerDecisionItems {
			ws := wsByID[it.WorkspaceID]
			if ws == nil {
				continue
			}
			_ = s.st.EnrichMergeReadyItem(&it)
			// Only render an owner decision card once its plain-English Point of Contention / Essence
			// executive brief is ready. If distillation has not finished yet, kick it off in the
			// background and report it quietly via pendingBriefCount instead of showing raw review text.
			rawBrief := extractOwnerDecisionBrief(it.ReviewReport, it.WorkspaceName, it.HeadSHA, it.Number)
			cb, ok := parseCachedOwnerBrief(it.OwnerBriefRaw, it.HeadSHA)
			if !ok {
				if rawBrief.BodyMD != "" {
					pendingBriefCount++
					s.distillOwnerBriefAsync(ws, it)
				}
				continue
			}
			if !cb.Needed || !cb.hasStructured() {
				continue
			}
			contentionHTML := s.renderInlineBriefHTML(cb.Contention, it.WorkspaceName, it.Number)
			essenceHTML := s.renderEssenceBriefHTML(cb.Essence, it.WorkspaceName, it.Number)
			var pathViews []ownerDecisionPathView
			for i, p := range cb.Paths {
				pv := ownerDecisionPathView{Index: i + 1, Label: p.Label}
				for _, pro := range p.Pros {
					pv.Pros = append(pv.Pros, s.renderInlineBriefHTML(pro, it.WorkspaceName, it.Number))
				}
				for _, con := range p.Cons {
					pv.Cons = append(pv.Cons, s.renderInlineBriefHTML(con, it.WorkspaceName, it.Number))
				}
				pathViews = append(pathViews, pv)
			}
			// Combine refs from both the executive brief (#N mentions) and the underlying
			// review finding (file:line citations) so Review Nuance stays complete & deduplicated.
			refSource := cb.allText() + "\n" + rawBrief.BodyMD
			if rawBrief.BodyMD == "" {
				refSource = cb.allText() + "\n" + it.ReviewReport
			}
			refLinks := extractDecisionRefLinks(refSource, it.WorkspaceName, it.HeadSHA, it.Number)
			decisionTitle := rawBrief.Title
			decisionMD := cb.Contention
			_, vlabel := effectiveMergeVerdict(it)
			rLabel, rTone := formatMergeRisk(it.MergeRisk)
			if pr := parsePostReviewRisk(it.ReviewSummary, it.ReviewReport); pr != "" {
				rLabel, rTone = formatMergeRisk(pr)
			}
			shortSHA := it.HeadSHA
			if len(shortSHA) > 7 {
				shortSHA = shortSHA[:7]
			}
			runURL := ""
			if it.LatestRunID > 0 {
				runURL = fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), it.LatestRunID)
			}
			vpURL := ""
			if strings.TrimSpace(it.ValueProp) != "" {
				vpURL = fmt.Sprintf("%s/cases/%d/value-proposition", ws.Path(), it.Number)
			}
			summaryMD := strings.TrimSpace(it.ReviewSummary)
			if summaryMD == "" {
				summaryMD = it.ReviewReport
			}
			ownerDecisionCards = append(ownerDecisionCards, ownerDecisionCard{
				WorkspaceID:    it.WorkspaceID,
				WorkspaceName:  it.WorkspaceName,
				WorkspacePath:  ws.Path(),
				RepoShort:      discordRepoPrefix(it.WorkspaceName),
				Number:         it.Number,
				Title:          it.Title,
				Author:         it.Author,
				AuthorDiscord:  it.AuthorDiscord,
				AuthorStanding: formatAuthorStanding(it.Association),
				ShortSHA:       shortSHA,
				HeadSHA:        it.HeadSHA,
				VerdictLabel:   vlabel,
				MergeRisk:      rLabel,
				MergeRiskTone:  rTone,
				DecisionTitle:  decisionTitle,
				ContentionHTML: contentionHTML,
				EssenceHTML:    essenceHTML,
				Paths:          pathViews,
				DecisionHTML:   s.renderMarkdownSafe(decisionMD),
				Excerpt:        decisionMD,
				RefLinks:       refLinks,
				SummaryHTML:    s.renderMarkdownSafe(summaryMD),
				PRURL:          fmt.Sprintf("https://github.com/%s/pull/%d", it.WorkspaceName, it.Number),
				ValuePropURL:   vpURL,
				CaseURL:        fmt.Sprintf("%s/cases/%d", ws.Path(), it.Number),
				RunURL:         runURL,
				DecisionURL:    fmt.Sprintf("%s/merge-ready/%d/decision", ws.Path(), it.Number),
			})
		}
		for _, it := range pendingTestItems {
			ws := wsByID[it.WorkspaceID]
			if ws == nil {
				continue
			}
			_ = s.st.EnrichMergeReadyItem(&it)
			tOut := testOutcomeForItem(it)
			if tOut != "recommended" && !(strings.TrimSpace(it.TestRecommendation) != "" && tOut == "") {
				continue
			}
			verdict, vlabel := effectiveMergeVerdict(it)
			rLabel, rTone := formatMergeRisk(it.MergeRisk)
			if pr := parsePostReviewRisk(it.ReviewSummary, it.ReviewReport); pr != "" {
				rLabel, rTone = formatMergeRisk(pr)
			}
			shortSHA := it.HeadSHA
			if len(shortSHA) > 7 {
				shortSHA = shortSHA[:7]
			}
			vpURL := ""
			if strings.TrimSpace(it.ValueProp) != "" {
				vpURL = fmt.Sprintf("%s/cases/%d/value-proposition", ws.Path(), it.Number)
			}
			parsed := parseTestRecSummary(it.TestRecommendation)
			ti := testByWS[ws.ID]
			pendingTestCards = append(pendingTestCards, pendingTestCard{
				WorkspaceID:    it.WorkspaceID,
				WorkspaceName:  it.WorkspaceName,
				WorkspacePath:  ws.Path(),
				RepoShort:      discordRepoPrefix(it.WorkspaceName),
				Number:         it.Number,
				Title:          it.Title,
				Author:         it.Author,
				AuthorDiscord:  it.AuthorDiscord,
				AuthorStanding: formatAuthorStanding(it.Association),
				ShortSHA:       shortSHA,
				HeadSHA:        it.HeadSHA,
				Stale:          prIsStale(it.HeadSHA, it.TestRecommendationSHA),
				Verdict:        verdict,
				IsReady:        verdict == "ready" && !prIsStale(it.HeadSHA, it.ReviewedSHA),
				VerdictLabel:   vlabel,
				MergeRisk:      rLabel,
				MergeRiskTone:  rTone,
				WhatNeeded:     parsed.WhatNeeded,
				EstTime:        parsed.EstTime,
				Hardware:       parsed.Hardware,
				OnlineHW:       ti.hardwareHint,
				CanSendToTest:  ti.canTest && it.LatestRunID > 0,
				FullHTML:       s.renderMarkdownSafe(it.TestRecommendation),
				PRURL:          fmt.Sprintf("https://github.com/%s/pull/%d", it.WorkspaceName, it.Number),
				ValuePropURL:   vpURL,
				CaseURL:        fmt.Sprintf("%s/cases/%d", ws.Path(), it.Number),
				TestURL:        fmt.Sprintf("%s/merge-ready/%d/test", ws.Path(), it.Number),
				DeclineURL:     fmt.Sprintf("%s/merge-ready/%d/test-decline", ws.Path(), it.Number),
			})
		}
		// Put code-review Ready-to-merge PRs first in Recommended Hardware Tests so maintainers
		// prioritize testing PRs without outstanding code changes needed.
		slices.SortStableFunc(pendingTestCards, func(a, b pendingTestCard) int {
			if a.IsReady != b.IsReady {
				if a.IsReady {
					return -1
				}
				return 1
			}
			if a.Stale != b.Stale {
				if !a.Stale {
					return -1
				}
				return 1
			}
			return b.Number - a.Number
		})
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
				URL:    mergeFilterURL(basePath, show, nextWS, filterLabel, searchQ),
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
			URL:    mergeFilterURL(basePath, show, filterWS, nextLbl, searchQ),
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

	decApprovalCount := len(filteredApprovals)
	decOwnerCount := len(ownerDecisionItems)
	decTestCount := len(pendingTestItems)
	if show == "decisions" && searchQ == "" {
		decOwnerCount = len(ownerDecisionCards)
		decTestCount = len(pendingTestCards)
		decisionsCount = decApprovalCount + decOwnerCount + decTestCount
	}
	decisionTypeURL := func(dt string) string {
		u := mergeFilterURL(basePath, "decisions", filterWS, filterLabel, "")
		if dt != "" {
			u = appendQueryParam(u, "dtype", dt)
		}
		return u
	}

	data := map[string]any{
		"Title":                  title,
		"WS":                     single,
		"Workspaces":             allWSS,
		"FilterWS":               filterWS,
		"FilterLabel":            filterLabel,
		"FilterQuery":            searchQ,
		"DecisionType":           decisionType,
		"DecisionAllURL":         decisionTypeURL(""),
		"DecisionApprovalsURL":   decisionTypeURL("approvals"),
		"DecisionOwnerURL":       decisionTypeURL("owner"),
		"DecisionTestingURL":     decisionTypeURL("testing"),
		"DecisionApprovalCount":  decApprovalCount,
		"DecisionOwnerCount":     decOwnerCount,
		"DecisionTestCount":      decTestCount,
		"BasePath":               basePath,
		"RefreshURL":             basePath + "/refresh",
		"ApprovedPromptURL": func() string {
			u := basePath + "/approved-prompt"
			if single == nil && filterWS != "" {
				u = appendQueryParam(u, "ws", filterWS)
			}
			return u
		}(),
		"ApproveCIPromptURL": func() string {
			u := basePath + "/approve-ci-prompt"
			if single == nil && filterWS != "" {
				u = appendQueryParam(u, "ws", filterWS)
			}
			if filterLabel != "" {
				u = appendQueryParam(u, "label", filterLabel)
			}
			if searchQ != "" {
				u = appendQueryParam(u, "q", searchQ)
			}
			return u
		}(),
		"ApprovedClearURL":       basePath + "/approved-clear",
		"CurrentURL":             r.URL.RequestURI(),
		"Show":                   show,
		"Cards":                  cards,
		"PendingApprovals":       pendingApprovalCards,
		"OwnerDecisions":         ownerDecisionCards,
		"PendingBriefCount":      pendingBriefCount,
		"PendingTests":           pendingTestCards,
		"FreshReadyCount":        freshReadyCount,
		"TentativeReadyCount":    tentativeReadyCount,
		"MergeApprovedCount":     mergeApprovedCount,
		"CloseQueuedCount":       closeQueuedCount,
		"BatchActionCount":       mergeApprovedCount + closeQueuedCount,
		"TestingRequiredCount":   testingRequiredCount,
		"DecisionsCount":         decisionsCount,
		"AwaitingCICount":        awaitingCICount,
		"BlockedCount":           blockedCount,
		"StaleReadyCount":        staleReadyCount,
		"ChangesCount":           changesCount,
		"AllCount":               allCount,
		"ReadyTabURL":            mergeFilterURL(basePath, "ready", filterWS, filterLabel, ""),
		"TentativeTabURL":        mergeFilterURL(basePath, "tentative", filterWS, filterLabel, ""),
		"ApprovedTabURL":         mergeFilterURL(basePath, "approved", filterWS, filterLabel, ""),
		"CloseTabURL":            mergeFilterURL(basePath, "close", filterWS, filterLabel, ""),
		"TestingTabURL":          mergeFilterURL(basePath, "testing", filterWS, filterLabel, ""),
		"DecisionsTabURL":        mergeFilterURL(basePath, "decisions", filterWS, filterLabel, ""),
		"AwaitingCITabURL":     mergeFilterURL(basePath, "awaiting_ci", filterWS, filterLabel, ""),
		"BlockedTabURL":        mergeFilterURL(basePath, "blocked", filterWS, filterLabel, ""),
		"StaleTabURL":          mergeFilterURL(basePath, "stale", filterWS, filterLabel, ""),
		"ChangesTabURL":        mergeFilterURL(basePath, "changes", filterWS, filterLabel, ""),
		"AllTabURL":            mergeFilterURL(basePath, "all", filterWS, filterLabel, ""),
		"AllReposURL":          mergeFilterURL(basePath, show, "", filterLabel, searchQ),
		"ClearSearchURL":       mergeFilterURL(basePath, show, filterWS, filterLabel, ""),
		"ClearFiltersURL":      mergeFilterURL(basePath, show, "", "", ""),
		"RepoChips":            repoChips,
		"TagChips":             tagChips,
		"FrontierModelOptions": s.frontierModelOptions(allIDs),
		"Notice":               q.Get("notice"),
		"Error":                q.Get("error"),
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

	// Re-verify atomic merge eligibility on the current commit so a stale Merge button can never
	// merge a PR after a same-commit test failure or new commits.
	if it, ierr := s.st.MergeReadyPR(ws.ID, num); ierr == nil && it != nil {
		if effVerdict, effLabel := effectiveMergeVerdict(*it); effVerdict != "ready" {
			redirectWith("error", fmt.Sprintf("Cannot merge #%d: current state is %s.", num, effLabel))
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	mergedSHA, err := s.gh.MergePullRequest(ctx, token, ws.Name, num, sha, method)
	if err != nil {
		redirectWith("error", fmt.Sprintf("Could not merge #%d: %v", num, err))
		return
	}
	_ = s.st.MarkItemMerged(ws.ID, num)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("merged pull request #%d (%s)", num, method))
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
		wireModel, recordedModel := s.resolveProviderModel(p.ID, ref.Model)
		reply, _, cerr := (&agent.OpenAI{Endpoint: p.Endpoint, Key: key, Model: wireModel}).Complete(ctx, msgs, nil)
		release(cerr)
		if cerr == nil {
			text := strings.TrimSpace(thinkTagRE.ReplaceAllString(reply.Content, ""))
			if text == "" {
				lastErr = errors.New("model returned an empty re-work comment")
				continue
			}
			log.Printf("rework draft (%s #%d): model=%s provider=%d:%s (%s)", ws.Name, it.Number, formatModelLog(recordedModel, wireModel), p.ID, p.Name, p.Owner)
			return text, recordedModel, nil
		}
		lastErr = cerr
		log.Printf("rework draft (%s #%d): model=%s provider=%d:%s failed: %v", ws.Name, it.Number, formatModelLog(recordedModel, wireModel), p.ID, p.Name, cerr)
		if !ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(cerr) || attempt+1 >= total {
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
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("asked @%s to rebase pull request #%d onto %s", it.Author, num, baseRef))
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
	stay := r.PostForm.Get("stay") == "1"
	postGHStr := strings.ToLower(strings.TrimSpace(r.PostForm.Get("post_gh")))
	postGH := postGHStr == "1" || postGHStr == "true" || postGHStr == "on"
	note := strings.TrimSpace(r.PostForm.Get("note"))
	wantJSON := wantsJSON(r)
	redirectErr := func(msg string) {
		if wantJSON {
			writeDecisionJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
			return
		}
		sep := "?"
		if strings.Contains(back, "?") {
			sep = "&"
		}
		http.Redirect(w, r, back+sep+"error="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	markTestAccepted := func(sha, caseUUID string, runID int64) string {
		if sha == "" {
			if meta, merr := s.st.ItemMeta(ws.ID, num); merr == nil && meta != nil {
				sha = strings.TrimSpace(meta.HeadSHA)
			}
		}
		if caseUUID == "" {
			if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
				caseUUID = c.UUID
			}
		}
		_ = s.st.AcceptPRQueueTest(ws.ID, num, caseUUID, sha)
		actor := formatDecisionActor(me(r))
		if caseUUID != "" {
			rec := testingRequiredRecord{
				SHA:   sha,
				By:    actor,
				At:    s.clockNow().UTC().Unix(),
				RunID: runID,
				Note:  note,
			}
			if b, merr := json.Marshal(rec); merr == nil {
				_ = s.st.SetCaseValue(caseUUID, "merge_ready:testing_required", string(b), "testing_required")
			}
			// Clear any prior Merge Approved / Close checkmark when sending a PR back to testing so
			// it cannot remain in a batch merge/close prompt before verification finishes.
			_ = s.st.SetCaseValue(caseUUID, "merge_ready:merge_approved", "", "merge_approved")
			_ = s.st.SetCaseValue(caseUUID, "merge_ready:close_queued", "", "close_queued")
		}
		if stay || wantJSON || note != "" {
			shortSHA := sha
			if len(shortSHA) > 7 {
				shortSHA = shortSHA[:7]
			}
			caseNote := fmt.Sprintf("Testing required — queued by %s on %s (run #%d", actor, s.clockNow().UTC().Format("2006-01-02 15:04 UTC"), runID)
			if shortSHA != "" {
				caseNote += fmt.Sprintf(", commit `%s`", shortSHA)
			}
			caseNote += ")."
			if note != "" {
				caseNote += "\n\nRequested testing purpose: " + note
			}
			_, _ = s.appendCaseNote(ws, num, "pr", fmt.Sprintf("PR #%d", num), "Testing Requested", caseNote)
		}
		if postGH {
			tok, terr := s.token(ws)
			if terr != nil || tok == "" {
				return " (GitHub comment skipped: no workspace GitHub token configured)"
			}
			ghBody := "Maintainer has requested testing."
			if note != "" {
				ghBody = "Maintainer has requested testing: " + note
			}
			cctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			if _, _, cerr := s.gh.Comment(cctx, tok, ws.Name, num, ghBody); cerr != nil {
				return fmt.Sprintf(" (warning: GitHub comment failed: %v)", cerr)
			}
		}
		return ""
	}
	// Prefer the dedicated Testing canvas (Test Requested event block) when live and linked;
	// fall back to legacy mid-graph PR Test Engineer cloning only for unmigrated workspaces.
	if evID, tg := s.findTestingEventNode(ws, workflow.TestRequested); evID != "" {
		online := s.workspaceTestingHardware(ws, tg, evID)
		if len(online) == 0 {
			redirectErr("No suitable testing hardware is currently online for this workspace.")
			return
		}
		id, terr := s.startTestingWorkflow(r.Context(), ws, evID, num, note, me(r).Username, me(r))
		if terr != nil {
			redirectErr(terr.Error())
			return
		}
		ghWarn := markTestAccepted("", "", id)
		_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("sent pull request #%d to Testing workflow (run #%d)", num, id))
		msg := fmt.Sprintf("Marked %s #%d as Testing Required and started Testing run #%d.%s", discordRepoPrefix(ws.Name), num, id, ghWarn)
		if wantJSON {
			writeDecisionJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "run_id": id})
			return
		}
		if stay {
			http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
			return
		}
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
	ghWarn := markTestAccepted(it.HeadSHA, it.CaseUUID, id)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("sent pull request #%d to testing (run #%d)", num, id))
	msg := fmt.Sprintf("Marked %s #%d as Testing Required and started Testing run #%d.%s", discordRepoPrefix(ws.Name), num, id, ghWarn)
	if wantJSON {
		writeDecisionJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "run_id": id})
		return
	}
	if stay {
		http.Redirect(w, r, appendQueryParam(back, "notice", msg), http.StatusSeeOther)
		return
	}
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
	reqModel := strings.TrimSpace(r.PostForm.Get("model"))
	newRunID, err := s.startSuperReviewForPR(r.Context(), ws, num, me(r).Username, steering, reqModel)
	if err != nil {
		redirectErr(err.Error())
		return
	}
	if it, ierr := s.st.MergeReadyPR(ws.ID, num); ierr == nil && it != nil && it.HeadSHA != "" {
		_ = s.st.SetCaseValue(it.CaseUUID, "merge_ready:dismissed_sha", "super:"+it.HeadSHA, "merge_ready")
	}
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
	reqModel := strings.TrimSpace(r.PostForm.Get("model"))
	newRunID, err := s.startPRFollowUpWorkflow(r.Context(), ws, eventNode, num, question, me(r).Username, reqModel, me(r))
	if err != nil {
		redirectWith("error", err.Error())
		return
	}
	if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
		superRef, _ := s.workspaceSuperModel(ws)
		displayModel := reqModel
		if displayModel == "" {
			displayModel = superRef.Model
		}
		_ = s.upsertFollowUp(c.UUID, eventNode, frontierFollowUp{
			RunID:     newRunID,
			Question:  question,
			AskedBy:   me(r).Username,
			Model:     displayModel,
			Status:    "running",
			CreatedAt: s.clockNow().UTC(),
		})
	}
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("asked Frontier follow-up on pull request #%d (run #%d)", num, newRunID))
	http.Redirect(w, r, fmt.Sprintf("%s/workflow-runs/%d", ws.Path(), newRunID), http.StatusSeeOther)
}

// startSuperReviewForPR finds the latest completed PR review run on (ws, num) and triggers a fast
// Super Agent re-adjudication using the workflow's configured Super Agent model (or requested
// external frontier reviewer model when PRSuperReview routes into ExternalReview) and optional steering.
func (s *Server) startSuperReviewForPR(ctx context.Context, ws *store.Workspace, num int, requestedBy, steering, requestedModel string) (int64, error) {
	// If the workspace's live PR canvas routes PRSuperReview into an ExternalReview block (community
	// frontier reviewers), launch it directly on the live canvas with optional steering & model pin.
	if wf, curG, lerr := s.loadWorkflow(ws, workflow.PR); lerr == nil && wf != nil && wf.Live {
		escID := ""
		for _, n := range curG.Nodes {
			if n.Type == workflow.PRSuperReview {
				escID = n.ID
				break
			}
		}
		if escID != "" {
			hasExt := false
			for rid := range curG.ReachableFrom(escID) {
				for _, n := range curG.Nodes {
					if n.ID == rid && n.Type == workflow.ExternalReview {
						hasExt = true
						break
					}
				}
			}
			if hasExt {
				return s.startExternalSuperReview(ctx, ws, curG, escID, num, requestedBy, steering, requestedModel)
			}
		}
	}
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

func (s *Server) startExternalSuperReview(ctx context.Context, ws *store.Workspace, g workflow.Graph, escID string, number int, requestedBy, steering, requestedModel string) (int64, error) {
	it, err := s.loadItem(ctx, ws, workflow.PR, number)
	if err != nil {
		return 0, err
	}
	s.refreshIndexedItem(ctx, ws, it)
	rs := &runState{ws: ws, g: g, it: it, builtIn: it.values(ws), tags: map[string]string{}}
	rs.builtIn["repo:opt_out"] = s.optOut(ws)
	if steering != "" {
		rs.builtIn["run:question"] = steering
	}
	rs.builtIn["run:requested_by"] = requestedBy
	if requestedModel != "" {
		rs.builtIn["run:requested_model"] = requestedModel
	}
	if c, cerr := s.st.CaseByNumber(ws.ID, number); cerr == nil {
		if rs.tags, err = s.st.CaseValues(c.UUID); err != nil {
			return 0, err
		}
		restoreRunPatch(rs)
	}
	if c, cerr := s.st.Charter(ws.ID, 0); cerr == nil {
		rs.builtIn["charter"] = c.Body
	}
	rs.builtIn["machines"] = s.machinesSummary(ws)
	graphBytes, _ := json.Marshal(g)
	ids := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		ids = append(ids, n.ID)
	}
	trigBytes, _ := json.Marshal(followUpTrigger{Question: steering, RequestedBy: requestedBy, RequestedModel: requestedModel})
	headSHA := ""
	if it.pr != nil {
		headSHA = it.pr.HeadSHA
	}
	note := fmt.Sprintf("Frontier review requested by %s", requestedBy)
	if requestedModel != "" {
		note += fmt.Sprintf(" (model: %s)", requestedModel)
	}
	r := store.WorkflowRun{
		WorkspaceID: ws.ID,
		Kind:        workflow.PR,
		EventNode:   escID,
		Item:        number,
		HeadSHA:     headSHA,
		TriggerData: string(trigBytes),
		Graph:       string(graphBytes),
		Note:        note,
	}
	id, queued, err := s.admit(r, ids, nil)
	if err != nil {
		return 0, err
	}
	if queued {
		return id, nil
	}
	run, err := s.st.WorkflowRun(id)
	if err != nil {
		s.st.FinishWorkflowRun(id, "failed")
		s.releaseSlot(id)
		return 0, err
	}
	rs.run = run
	s.launch(rs)
	return id, nil
}

const (
	conflictHerdEvery   = 2 * time.Minute // GraphQL conflict scan cadence per workspace
	maxHerdActionsSweep = 5               // default burst cap on conflict triggers per workspace per sweep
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

// herdConflictedPRs scans open PRs every 10 minutes for workspaces whose live PR canvas has at
// least one linked PR Conflict event block. All conflict nudges, channel pings, delays, copy, and
// auto-close rules live on the visual PR canvas — never hardcoded in Go.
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
