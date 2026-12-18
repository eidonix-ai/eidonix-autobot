package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/decisions"
	"github.com/eidonix-ai/autobot/internal/netguard"
	"github.com/eidonix-ai/autobot/internal/providers"
	"github.com/eidonix-ai/autobot/internal/search"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// hostRE is a host a provider may be trusted at on the local network: a name or an address, with
// perhaps a port, and nothing else.
var hostRE = regexp.MustCompile(`^(?:[a-z0-9]([a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[0-9a-f:.]+\])(?::[0-9]{1,5})?$`)

// saveTrusted sets the hosts providers may use on Autobot's own network. Only an admin may: any
// other address a provider is given must be public, so no one can point Autobot at the LAN.
func (s *Server) saveTrusted(w http.ResponseWriter, r *http.Request) {
	var hosts []string
	for _, line := range strings.Split(r.PostForm.Get("hosts"), "\n") {
		h := strings.ToLower(strings.TrimSpace(line))
		if h == "" {
			continue
		}
		if !hostRE.MatchString(h) {
			s.providersPage(w, r, http.StatusBadRequest, map[string]any{"Trusted": r.PostForm.Get("hosts"),
				"Error": fmt.Sprintf("%q is not a host: give a name or an address, with a port if you like, such as llm.lan:8000.", h)})
			return
		}
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	if err := s.st.SetSetting(store.TrustedEndpoints, strings.Join(hosts, "\n")); err != nil {
		s.fail(w, err)
		return
	}
	netguard.SetTrusted(hosts)
	http.Redirect(w, r, "/providers?trusted=1", http.StatusSeeOther)
}

// preset is a well-known provider the Add form can fill in. "custom" takes the endpoint typed in.
type preset struct {
	Key, Label, Kind, Endpoint string
}

var presets = []preset{
	{"openai", "OpenAI", store.KindOpenAI, "https://api.openai.com/v1"},
	{"anthropic", "Anthropic", store.KindAnthropic, "https://api.anthropic.com"},
	{"openrouter", "OpenRouter", store.KindOpenAI, "https://openrouter.ai/api/v1"},
	{"together", "Together AI", store.KindOpenAI, "https://api.together.xyz/v1"},
	{"groq", "Groq", store.KindOpenAI, "https://api.groq.com/openai/v1"},
	{"fireworks", "Fireworks", store.KindOpenAI, "https://api.fireworks.ai/inference/v1"},
	{"deepinfra", "DeepInfra", store.KindOpenAI, "https://api.deepinfra.com/v1/openai"},
	{"mistral", "Mistral", store.KindOpenAI, "https://api.mistral.ai/v1"},
	{"xai", "xAI", store.KindOpenAI, "https://api.x.ai/v1"},
	{"gemini", "Google Gemini", store.KindOpenAI, "https://generativelanguage.googleapis.com/v1beta/openai"},
	{"deepseek", "DeepSeek", store.KindOpenAI, "https://api.deepseek.com"},
	{"systemone", "System One (decisions)", store.KindSystemOne, "https://system-one.dev/v1"},
	{"tavily", "Tavily (web search)", store.KindTavily, "https://api.tavily.com"},
	{"brave", "Brave Search (web search)", store.KindBrave, "https://api.search.brave.com/res/v1"},
	{"custom", "Custom OpenAI-compatible (vLLM, llama.cpp, LiteLLM, any proxy)", store.KindOpenAI, ""},
	{"custom-decisions", "Custom /v1/decisions server", store.KindDecisions, ""},
}

func findPreset(key string) (preset, bool) {
	for _, p := range presets {
		if p.Key == key {
			return p, true
		}
	}
	return preset{}, false
}

func (s *Server) providerList(w http.ResponseWriter, r *http.Request) {
	s.providersPage(w, r, http.StatusOK, nil)
}

func (s *Server) revokeReviewerToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	err = s.st.RevokeReviewerToken(me(r), id)
	if msg, ok := inputError(err); ok {
		s.providersPage(w, r, http.StatusForbidden, map[string]any{"Error": msg})
		return
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/providers?revoked_reviewer=1#reviewers", http.StatusSeeOther)
}

func (s *Server) toggleReviewerUnranked(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	unranked := r.PostForm.Get("unranked") == "1"
	err = s.st.SetReviewerLeaderboardUnranked(me(r), id, unranked)
	if msg, ok := inputError(err); ok {
		s.providersPage(w, r, http.StatusForbidden, map[string]any{"Error": msg})
		return
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/providers?updated_reviewer=1#reviewers", http.StatusSeeOther)
}

type providerRowView struct {
	*store.Provider
	Models        []string
	Workspaces    []store.Workspace
	InFlight      int
	CoolingDown   bool
	CoolUntil     string
	LastErr       string
	TunnelWorkers int
	StatusLabel   string
	StatusTone    string // ok, busy, warn, err, muted
	KindLabel     string
	HealthText    string
}

type modelPoolGroup struct {
	Model     string
	Backends  []modelBackendView
	TotalCap  int // 0 if any backend is unlimited
	Unlimited bool
	InFlight  int
}

type modelBackendView struct {
	ProviderID    int64
	ProviderName  string
	CanView       bool
	IsTunnel      bool
	TunnelOnline  bool
	TunnelWorkers int
	ModelInFlight int // active calls specifically for THIS model on this provider
	ProvInFlight  int // total active calls across all models on this provider
	MaxConcurrent int
	CoolingDown   bool
	HealthText    string
	StatusTone    string
}

type wsCanvasSlotView struct {
	Kind       string // PR, Issue, Testing, Discord
	Role       string // Agent, Super, Decision, External Review
	Target     string // e.g. "Eidonix · deepseek-4.1-flash-1017" or "3 External Review blocks (MCP)"
	Tone       string // ok, info, warn
}

type wsMachinePill struct {
	Name  string
	State string // Ready, Busy, Offline
	Tone  string // ok, busy, muted
}

type workspaceRoutingView struct {
	WS             store.Workspace
	ModelGroups    []modelPoolGroup
	CanvasSlots    []wsCanvasSlotView
	Reviewers      []ReviewerStatusView
	SearchNames    []string
	Machines       []wsMachinePill
	ExternalBlocks int
}

type reviewerTokenAdminView struct {
	TokenID         int64
	Discord         string // real contributor handle (admins always see who owns the token)
	CreditPublic    bool
	Model           string
	Prefix          string
	Client          string
	Scope           string
	State           string
	Tone            string
	QuotaText       string
	ResetText       string
	LastSeen        string
	ActiveClaims    int
	ReviewsTotal    int
	Reviews7d       int
	Reviews24h      int
	LastCompletedAt time.Time
	CreatedAt           time.Time
	ExpiresAt           time.Time
	LeaderboardUnranked bool
	CanRevoke           bool
}

type contributorSummaryView struct {
	Discord         string
	CreditPublic    bool
	Models          []string
	TokenCount      int
	ActiveClaims    int
	Online          bool
	StatusLabel     string
	StatusTone      string
	StatusTitle     string
	ReviewsTotal    int
	Reviews7d       int
	LastCompletedAt time.Time
}

func providerKindLabel(kind string) string {
	switch kind {
	case store.KindAnthropic:
		return "Anthropic"
	case store.KindDecisions:
		return "Decisions"
	case store.KindSystemOne:
		return "System One"
	case store.KindTavily:
		return "Tavily Search"
	case store.KindBrave:
		return "Brave Search"
	default:
		return "OpenAI-compatible"
	}
}

func formatHealthText(score int, tps float64) string {
	if tps >= 1 {
		return fmt.Sprintf("Health %d%% · %.0f tok/s", score, tps)
	}
	if tps > 0 {
		return fmt.Sprintf("Health %d%% · %.1f tok/s", score, tps)
	}
	return fmt.Sprintf("Health %d%%", score)
}

func (s *Server) buildProviderRowView(p *store.Provider, modelsByProv map[int64][]string, loansByProv map[int64][]store.Workspace) providerRowView {
	snap := s.pool.snapshot(p.ID)
	tw := 0
	if p.IsTunnel {
		tw = s.infTunnel.OnlineWorkers(p.ID)
	}
	probe, hasProbe := s.getLiveModels(p.ID)
	probeUnhealthy := hasProbe && probe.Err != ""
	v := providerRowView{
		Provider:      p,
		Models:        modelsByProv[p.ID],
		Workspaces:    loansByProv[p.ID],
		InFlight:      snap.InFlight,
		CoolingDown:   !snap.CoolUntil.IsZero(),
		LastErr:       snap.LastErr,
		TunnelWorkers: tw,
		KindLabel:     providerKindLabel(p.Kind),
	}
	if snap.HasMetrics {
		v.HealthText = formatHealthText(snap.HealthScore, snap.TokPerSec)
	}
	if v.LastErr == "" && probeUnhealthy {
		v.LastErr = probe.Err
	}
	switch {
	case p.IsTunnel && tw == 0:
		v.StatusLabel, v.StatusTone = "Tunnel offline", "warn"
	case p.IsTunnel && probeUnhealthy:
		v.StatusLabel, v.StatusTone = "Backend unreachable", "err"
	case v.CoolingDown:
		v.StatusLabel, v.StatusTone = "Cooling down", "err"
	case snap.Degraded:
		v.StatusLabel, v.StatusTone = fmt.Sprintf("Degraded (%d%%)", snap.HealthScore), "warn"
	case !store.SearchKind(p.Kind) && len(v.Models) == 0:
		v.StatusLabel, v.StatusTone = "No models enabled", "muted"
	case len(v.Workspaces) == 0:
		v.StatusLabel, v.StatusTone = "Not lent", "muted"
	case p.IsTunnel && v.InFlight > 0:
		v.StatusLabel = fmt.Sprintf("Tunnel (%d) · %d active", tw, v.InFlight)
		v.StatusTone = "busy"
	case p.IsTunnel:
		v.StatusLabel = fmt.Sprintf("Tunnel online (%d)", tw)
		v.StatusTone = "ok"
	case v.InFlight > 0 && p.MaxConcurrent > 0:
		v.StatusLabel = fmt.Sprintf("Active %d/%d", v.InFlight, p.MaxConcurrent)
		v.StatusTone = "busy"
	case v.InFlight > 0:
		v.StatusLabel = fmt.Sprintf("Active (%d)", v.InFlight)
		v.StatusTone = "busy"
	default:
		v.StatusLabel, v.StatusTone = "Ready", "ok"
	}
	return v
}

func (s *Server) buildWorkspaceRouting(u *store.User, allProvs map[int64]*store.Provider) ([]workspaceRoutingView, int) {
	wss, err := s.st.Workspaces(u)
	if err != nil {
		return nil, 0
	}
	wsIDs := make([]int64, 0, len(wss))
	for _, w := range wss {
		wsIDs = append(wsIDs, w.ID)
	}
	revTokens, _ := s.st.ActiveReviewerTokens(wsIDs)
	claimCounts, _ := s.st.ActiveClaimCountsByToken()
	nowT := s.clockNow()

	out := make([]workspaceRoutingView, 0, len(wss))
	for _, ws := range wss {
		rv := workspaceRoutingView{WS: ws}

		// 1. Model pool (grouped by model ID so pool redundancy & load are crystal clear).
		avail, _ := s.st.AvailableModels(ws.ID)
		byModel := map[string]*modelPoolGroup{}
		var modelOrder []string
		for _, m := range avail {
			grp := byModel[m.Model]
			if grp == nil {
				grp = &modelPoolGroup{Model: m.Model}
				byModel[m.Model] = grp
				modelOrder = append(modelOrder, m.Model)
			}
			snap := s.pool.snapshot(m.ProviderID)
			p := allProvs[m.ProviderID]
			isTun := p != nil && p.IsTunnel
			tw := 0
			if isTun {
				tw = s.infTunnel.OnlineWorkers(m.ProviderID)
			}
			modelInFlight := snap.ByModel[m.Model]
			modelCooling := !snap.ModelCoolUntil[m.Model].IsZero()
			mh, hasMH := snap.ModelHealth[m.Model]
			modelDegraded := hasMH && mh.Degraded
			healthText := ""
			if hasMH {
				healthText = formatHealthText(mh.Score, mh.TokPerSec)
			}
			probe, hasProbe := s.getLiveModels(m.ProviderID)
			probeUnhealthy := hasProbe && probe.Err != ""
			tone := "ok"
			switch {
			case isTun && tw == 0:
				tone = "warn"
			case modelCooling || probeUnhealthy:
				tone = "err"
			case modelDegraded:
				tone = "warn"
			case modelInFlight > 0:
				tone = "busy"
			}
			grp.Backends = append(grp.Backends, modelBackendView{
				ProviderID:    m.ProviderID,
				ProviderName:  m.ProviderName,
				CanView:       u.IsAdmin || m.OwnerID == u.ID,
				IsTunnel:      isTun,
				TunnelOnline:  tw > 0,
				TunnelWorkers: tw,
				ModelInFlight: modelInFlight,
				ProvInFlight:  snap.InFlight,
				MaxConcurrent: m.MaxConcurrent,
				CoolingDown:   modelCooling || probeUnhealthy,
				HealthText:    healthText,
				StatusTone:    tone,
			})
			grp.InFlight += modelInFlight
			if m.MaxConcurrent <= 0 {
				grp.Unlimited = true
			} else {
				grp.TotalCap += m.MaxConcurrent
			}
		}
		sort.Strings(modelOrder)
		for _, m := range modelOrder {
			rv.ModelGroups = append(rv.ModelGroups, *byModel[m])
		}

		// 2. Live canvas wiring summary (shows where defaults/external reviews actually point!).
		refLabel := func(ref workflow.ModelRef) string {
			if !ref.Set() {
				return ""
			}
			if ref.Provider == 0 {
				return "Pool · " + ref.Model
			}
			if p := allProvs[ref.Provider]; p != nil {
				return p.Name + " · " + ref.Model
			}
			return ref.Model
		}
		for _, k := range []struct{ key, label string }{
			{workflow.PR, "PR"},
			{workflow.Issue, "Issue"},
			{workflow.Testing, "Testing"},
			{workflow.Discord, "Discord"},
		} {
			wf, g, err := s.loadWorkflow(&ws, k.key)
			if err != nil || wf == nil || !wf.Live {
				continue
			}
			extCount := 0
			for _, n := range g.Nodes {
				if n.Type == workflow.ExternalReview {
					extCount++
				}
			}
			rv.ExternalBlocks += extCount
			if extCount > 0 {
				rv.CanvasSlots = append(rv.CanvasSlots, wsCanvasSlotView{
					Kind: k.label, Role: "Frontier", Target: fmt.Sprintf("%d External Review block(s) (MCP)", extCount), Tone: "ok",
				})
			}
			if lbl := refLabel(g.Defaults.Agent); lbl != "" {
				rv.CanvasSlots = append(rv.CanvasSlots, wsCanvasSlotView{
					Kind: k.label, Role: "Default Agent", Target: lbl, Tone: "info",
				})
			}
			if lbl := refLabel(g.Defaults.Super); lbl != "" {
				tone := "info"
				if p := allProvs[g.Defaults.Super.Provider]; p != nil && p.HasKey && !p.IsTunnel && strings.Contains(strings.ToLower(p.Endpoint), "googleapis.com") {
					tone = "warn" // highlight direct API key fallback clearly!
				}
				rv.CanvasSlots = append(rv.CanvasSlots, wsCanvasSlotView{
					Kind: k.label, Role: "Super / Fallback", Target: lbl, Tone: tone,
				})
			}
		}

		// 3. Frontier MCP reviewers serving this workspace.
		for _, t := range revTokens {
			if t.AllowsWorkspace(ws.ID) {
				rv.Reviewers = append(rv.Reviewers, formatReviewerStatus(t, claimCounts[t.ID], nowT))
			}
		}

		// 4. Web search providers.
		if sp, serr := s.st.SearchProviders(ws.ID); serr == nil {
			for _, p := range sp {
				rv.SearchNames = append(rv.SearchNames, p.ProviderName)
			}
		}

		// 5. Donated test hardware machines.
		if machs, merr := s.st.Machines(ws.ID); merr == nil {
			for _, m := range machs {
				mv, verr := s.machineView(&ws, m)
				if verr != nil {
					continue
				}
				state, tone := "Offline", "muted"
				switch {
				case mv.Ready():
					state, tone = "Ready", "ok"
				case mv.Run != nil:
					state, tone = "Busy", "busy"
				case !m.Enabled:
					state, tone = "Paused", "warn"
				}
				rv.Machines = append(rv.Machines, wsMachinePill{Name: m.Name, State: state, Tone: tone})
			}
		}

		out = append(out, rv)
	}
	return out, len(revTokens)
}

func (s *Server) providersPage(w http.ResponseWriter, r *http.Request, status int, data map[string]any) {
	list, err := s.st.Providers(me(r).ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	allList, err := s.st.Providers(0)
	if err != nil {
		s.fail(w, err)
		return
	}
	allByID := map[int64]*store.Provider{}
	var others []*store.Provider
	for _, p := range allList {
		allByID[p.ID] = p
		if me(r).IsAdmin && p.OwnerID != me(r).ID {
			others = append(others, p)
		}
	}
	modelsByProv, _ := s.st.AllProviderModelsMap()
	loansByProv, _ := s.st.AllProviderLoansMap()

	if data == nil {
		data = map[string]any{}
	}
	if r.URL.Query().Has("deleted") {
		data["Notice"] = "Provider deleted."
	}
	if r.URL.Query().Has("trusted") {
		data["Notice"] = "Saved."
	}
	if r.URL.Query().Has("approved") {
		data["Notice"] = "Frontier reviewer approved — their MCP client is now active for the selected workspaces."
	}
	if r.URL.Query().Has("rejected") {
		data["Notice"] = "Frontier reviewer request rejected."
	}
	if r.URL.Query().Has("inf_approved") {
		data["Notice"] = "Inference donation approved — provider created, models enabled, and lent to the selected workspaces."
	}
	if r.URL.Query().Has("inf_rejected") {
		data["Notice"] = "Inference donation rejected and credentials wiped."
	}
	if r.URL.Query().Has("hw_approved") {
		data["Notice"] = "Test hardware approved — the donor's connector will automatically come online for the selected workspaces."
	}
	if r.URL.Query().Has("hw_rejected") {
		data["Notice"] = "Test hardware donation rejected and token wiped."
	}
	if r.URL.Query().Has("invite_created") {
		data["Notice"] = "Shareable repo-scoped join link created."
	}
	if r.URL.Query().Has("invite_revoked") {
		data["Notice"] = "Shareable join link revoked."
	}
	if r.URL.Query().Has("revoked_reviewer") {
		data["Notice"] = "Contributor reviewer token revoked and any in-flight claims returned to the queue."
	}

	myViews := make([]providerRowView, 0, len(list))
	totalInFlight := 0
	for _, p := range list {
		v := s.buildProviderRowView(p, modelsByProv, loansByProv)
		totalInFlight += v.InFlight
		myViews = append(myViews, v)
	}
	otherViews := make([]providerRowView, 0, len(others))
	for _, p := range others {
		v := s.buildProviderRowView(p, modelsByProv, loansByProv)
		totalInFlight += v.InFlight
		otherViews = append(otherViews, v)
	}

	routing, activeReviewers := s.buildWorkspaceRouting(me(r), allByID)

	// Pending community donations & shareable repo-scoped join links right on /providers!
	wss, err := s.st.Workspaces(me(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	wsIDs := make([]int64, 0, len(wss))
	for _, ws := range wss {
		wsIDs = append(wsIDs, ws.ID)
	}
	pRev, err := s.st.PendingReviewerRequests(wsIDs, me(r).IsAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	pInf, err := s.st.PendingInferenceRequests(wsIDs, me(r).IsAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	pHW, err := s.st.PendingHardwareRequests(wsIDs, me(r).IsAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	invites, err := s.st.ContributeInvites(me(r).ID, me(r).IsAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}

	// Active Frontier Reviewer tokens + per-token and per-contributor review statistics for admins/maintainers.
	var filterWSIDs []int64
	if !me(r).IsAdmin {
		filterWSIDs = wsIDs
	}
	activeRevToks, err := s.st.ActiveReviewerTokens(filterWSIDs)
	if err != nil {
		s.fail(w, err)
		return
	}
	revStats, err := s.st.ReviewerStatsByToken(filterWSIDs)
	if err != nil {
		s.fail(w, err)
		return
	}
	claimCounts, _ := s.st.ActiveClaimCountsByToken()
	memberWS := map[int64]bool{}
	for _, id := range wsIDs {
		memberWS[id] = true
	}
	nowT := s.clockNow()
	revTokenViews := make([]reviewerTokenAdminView, 0, len(activeRevToks))
	type contribAgg struct {
		discord   string
		pub       bool
		models    map[string]bool
		toks      int
		claims    int
		online    bool
		readyOK   bool
		lowQuota  bool
		cooldown  bool
		exhausted bool
		note      string
		total     int
		recent7d  int
		lastAt    time.Time
	}
	contribByKey := map[string]*contribAgg{}
	totalCompletedReviews := 0
	for i := range activeRevToks {
		t := activeRevToks[i]
		st := revStats[t.ID]
		claims := claimCounts[t.ID]
		sv := formatReviewerStatus(t, claims, nowT)
		scope := t.WorkspaceName
		if scope == "" {
			scope = "All workspaces"
		}
		rv := reviewerTokenAdminView{
			TokenID:         t.ID,
			Discord:         t.ReviewerDiscord,
			CreditPublic:    t.CreditPublic,
			Model:           t.ReviewerModel,
			Prefix:          t.Prefix,
			Client:          t.WorkerClient,
			Scope:           scope,
			State:           sv.State,
			Tone:            sv.Tone,
			QuotaText:       sv.QuotaText,
			ResetText:       sv.ResetText,
			LastSeen:        sv.LastSeen,
			ActiveClaims:    claims,
			ReviewsTotal:    st.TotalCompleted,
			Reviews7d:       st.Recent7d,
			Reviews24h:      st.Recent24h,
			LastCompletedAt: st.LastCompletedAt,
			CreatedAt:           t.CreatedAt,
			ExpiresAt:           t.ExpiresAt,
			LeaderboardUnranked: t.LeaderboardUnranked,
			CanRevoke:           store.CanManageReviewerToken(me(r), &t, memberWS),
		}
		revTokenViews = append(revTokenViews, rv)
		totalCompletedReviews += st.TotalCompleted

		key := strings.ToLower(strings.TrimSpace(t.ReviewerDiscord))
		if key == "" {
			key = fmt.Sprintf("token-%d", t.ID)
		}
		ca := contribByKey[key]
		if ca == nil {
			ca = &contribAgg{discord: t.ReviewerDiscord, pub: t.CreditPublic, models: map[string]bool{}}
			contribByKey[key] = ca
		}
		if t.CreditPublic {
			ca.pub = true
		}
		ca.toks++
		ca.claims += claims
		ca.total += st.TotalCompleted
		ca.recent7d += st.Recent7d
		if st.LastCompletedAt.After(ca.lastAt) {
			ca.lastAt = st.LastCompletedAt
		}
		if sv.Online {
			ca.online = true
			if sv.State == "Low quota" {
				ca.lowQuota = true
			} else {
				ca.readyOK = true
			}
		} else {
			switch sv.State {
			case "Cooldown":
				ca.cooldown = true
			case "Exhausted":
				ca.exhausted = true
			}
		}
		if ca.note == "" && (sv.Note != "" || sv.ResetText != "") {
			parts := []string{}
			if sv.Note != "" {
				parts = append(parts, sv.Note)
			}
			if sv.ResetText != "" {
				parts = append(parts, sv.ResetText)
			}
			ca.note = strings.Join(parts, " · ")
		}
		if t.ReviewerModel != "" {
			ca.models[t.ReviewerModel] = true
		}
	}
	sort.Slice(revTokenViews, func(i, j int) bool {
		if revTokenViews[i].ReviewsTotal != revTokenViews[j].ReviewsTotal {
			return revTokenViews[i].ReviewsTotal > revTokenViews[j].ReviewsTotal
		}
		if revTokenViews[i].ActiveClaims != revTokenViews[j].ActiveClaims {
			return revTokenViews[i].ActiveClaims > revTokenViews[j].ActiveClaims
		}
		return strings.ToLower(revTokenViews[i].Discord) < strings.ToLower(revTokenViews[j].Discord)
	})
	contribSummaries := make([]contributorSummaryView, 0, len(contribByKey))
	for _, ca := range contribByKey {
		models := make([]string, 0, len(ca.models))
		for m := range ca.models {
			models = append(models, m)
		}
		sort.Strings(models)
		statusLabel, statusTone := "Idle", "muted"
		switch {
		case ca.claims > 0:
			statusLabel, statusTone = fmt.Sprintf("Reviewing (%d)", ca.claims), "busy"
		case ca.readyOK:
			statusLabel, statusTone = "Online", "ok"
		case ca.lowQuota:
			statusLabel, statusTone = "Low quota", "warn"
		case ca.cooldown:
			statusLabel, statusTone = "Cooldown", "warn"
		case ca.exhausted:
			statusLabel, statusTone = "Exhausted", "err"
		}
		contribSummaries = append(contribSummaries, contributorSummaryView{
			Discord:         ca.discord,
			CreditPublic:    ca.pub,
			Models:          models,
			TokenCount:      ca.toks,
			ActiveClaims:    ca.claims,
			Online:          ca.online,
			StatusLabel:     statusLabel,
			StatusTone:      statusTone,
			StatusTitle:     ca.note,
			ReviewsTotal:    ca.total,
			Reviews7d:       ca.recent7d,
			LastCompletedAt: ca.lastAt,
		})
	}
	sort.Slice(contribSummaries, func(i, j int) bool {
		if contribSummaries[i].ReviewsTotal != contribSummaries[j].ReviewsTotal {
			return contribSummaries[i].ReviewsTotal > contribSummaries[j].ReviewsTotal
		}
		if contribSummaries[i].Online != contribSummaries[j].Online {
			return contribSummaries[i].Online
		}
		return strings.ToLower(contribSummaries[i].Discord) < strings.ToLower(contribSummaries[j].Discord)
	})

	data["Title"] = "Providers & Donations"
	data["Wide"] = true
	data["Providers"] = myViews
	data["Others"] = otherViews
	data["Presets"] = presets
	data["Workspaces"] = wss
	data["WorkspaceRouting"] = routing
	data["TotalProviders"] = len(myViews) + len(otherViews)
	data["TotalInFlight"] = totalInFlight
	data["ActiveReviewers"] = len(revTokenViews)
	data["TotalCompletedReviews"] = totalCompletedReviews
	data["ReviewerTokens"] = revTokenViews
	data["ContributorSummaries"] = contribSummaries
	data["PendingReviewerRequests"] = pRev
	data["PendingInferenceRequests"] = pInf
	data["PendingHardwareRequests"] = pHW
	data["PendingDonations"] = len(pRev) + len(pInf) + len(pHW)
	data["ContributeInvites"] = invites
	data["SiteURL"] = s.publicSiteURL(r)
	_ = activeReviewers
	if me(r).IsAdmin {
		hosts, err := s.st.TrustedHosts()
		if err != nil {
			s.fail(w, err)
			return
		}
		if _, ok := data["Trusted"]; !ok {
			data["Trusted"] = strings.Join(hosts, "\n")
		}
	}
	s.render(w, r, status, "providers.html", data)
}

func parseMaxConcurrent(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, inputf("Max concurrent requests must be a whole number from 0 (no limit) to 100.")
	}
	return n, nil
}

func (s *Server) createProvider(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	mc, err := parseMaxConcurrent(f.Get("max_concurrent"))
	if msg, ok := inputError(err); ok {
		f.Del("api_key")
		s.providersPage(w, r, http.StatusBadRequest, map[string]any{"Error": msg, "Form": f})
		return
	}
	e := store.ProviderEdit{Name: f.Get("name"), Kind: store.KindOpenAI, Endpoint: f.Get("endpoint"), Key: f.Get("api_key"), MaxConcurrent: mc}
	pre, ok := findPreset(f.Get("preset"))
	if ok {
		e.Kind = pre.Kind
		if pre.Endpoint != "" {
			e.Endpoint = pre.Endpoint
		}
	}
	if strings.TrimSpace(e.Name) == "" && ok && pre.Endpoint != "" {
		e.Name, _, _ = strings.Cut(pre.Label, " (") // "System One (decisions)" is named "System One"
	}
	p, err := s.st.CreateProvider(e, me(r))
	if msg, ok := inputError(err); ok {
		f.Del("api_key") // never send a key back to the browser
		s.providersPage(w, r, http.StatusBadRequest, map[string]any{"Error": msg, "Form": f})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.checkRoutes(r.Context(), p) // a failure shows as "not checked", with a button to ask again
	http.Redirect(w, r, providerPath(p.ID)+"?created=1", http.StatusSeeOther)
}

func providerPath(id int64) string { return "/providers/" + strconv.FormatInt(id, 10) }

// viewProvider resolves the provider in the URL for viewing: its owner and admins may; to anyone
// else it does not exist.
func (s *Server) viewProvider(w http.ResponseWriter, r *http.Request) (*store.Provider, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := s.st.Provider(id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && p.OwnerID != me(r).ID && !me(r).IsAdmin) {
		http.NotFound(w, r)
		return nil, false
	}
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	return p, true
}

// targetProvider resolves the provider in the URL for a change, which only its owner may make: an
// admin can look but not change.
func (s *Server) targetProvider(w http.ResponseWriter, r *http.Request) (*store.Provider, bool) {
	p, ok := s.viewProvider(w, r)
	if ok && p.OwnerID != me(r).ID {
		http.Error(w, "Only the provider's owner can change it.", http.StatusForbidden)
		return nil, false
	}
	return p, ok
}

// lendable lists the workspaces a provider's owner may lend it to: every workspace for an admin,
// otherwise the ones the owner is assigned to.
func (s *Server) lendable(p *store.Provider) ([]store.Workspace, error) {
	owner, err := s.st.User(p.OwnerID)
	if err != nil {
		return nil, err
	}
	return s.st.Workspaces(owner)
}

// liveModelProbe stores the latest live /v1/models discovery result for a provider.
type liveModelProbe struct {
	Models    []providers.Model
	CheckedAt time.Time
	Err       string
}

func (s *Server) recordLiveModels(id int64, models []providers.Model, err error) {
	s.liveModelsMu.Lock()
	defer s.liveModelsMu.Unlock()
	if s.liveModels == nil {
		s.liveModels = map[int64]liveModelProbe{}
	}
	prev := s.liveModels[id]
	p := liveModelProbe{Models: models, CheckedAt: s.clockNow().UTC()}
	if err != nil {
		p.Err = err.Error()
		// Preserve last-known-good advertised models/roots across probe errors so
		// wire-model alias resolution never silently reverts to an unmapped name.
		if len(p.Models) == 0 && len(prev.Models) > 0 {
			p.Models = prev.Models
		}
	}
	s.liveModels[id] = p
}

func (s *Server) getLiveModels(id int64) (liveModelProbe, bool) {
	s.liveModelsMu.RLock()
	defer s.liveModelsMu.RUnlock()
	if s.liveModels == nil {
		return liveModelProbe{}, false
	}
	p, ok := s.liveModels[id]
	return p, ok
}

// normalizeModelKey canonicalizes a model name for matching across provider aliases
// such as "DeepSeek-V4.1-Flash-1214" vs "deepseek-4.1-flash-1214".
func normalizeModelKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 'v' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' &&
			(i == 0 || s[i-1] == '-' || s[i-1] == '_' || s[i-1] == '/' || s[i-1] == ' ') {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isReadableModelName reports whether a /v1/models "root" field looks like a human-readable
// model identifier (e.g. "DeepSeek-V4.1-Flash-1214") rather than an empty string, a raw hex
// digest (e.g. Flare's 40-char core hash), or a local filesystem path.
func isReadableModelName(root string) bool {
	r := strings.TrimSpace(root)
	if r == "" {
		return false
	}
	if strings.HasPrefix(r, "/") || strings.HasPrefix(r, ".") || strings.Contains(r, "\\") || strings.Count(r, "/") > 1 {
		return false
	}
	if len(r) >= 16 {
		allHex := true
		for i := 0; i < len(r); i++ {
			c := r[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				allHex = false
				break
			}
		}
		if allHex {
			return false
		}
	}
	return true
}

// resolveProviderModel maps a workflow's canonical requested model (e.g. "deepseek-4.1-flash-1214")
// using the provider's latest live /v1/models probe into:
//   - wireModel: the model ID to send in the HTTP request body (matching the provider's advertised ID
//     even when the provider aliases a checkpoint behind a legacy or generic ID).
//   - recordedModel: the model name to record in agent_runs, case files, and logs — preferring the
//     live probed "root" checkpoint name when human-readable (e.g. "DeepSeek-V4.1-Flash-1214"),
//     falling back to canonical otherwise.
func (s *Server) resolveProviderModel(provID int64, canonical string) (wireModel, recordedModel string) {
	wireModel, recordedModel = canonical, canonical
	probe, ok := s.getLiveModels(provID)
	if !ok || len(probe.Models) == 0 {
		return wireModel, recordedModel
	}
	var matched *providers.Model
	// 1. Exact advertised ID match.
	for i := range probe.Models {
		if probe.Models[i].ID == canonical {
			matched = &probe.Models[i]
			break
		}
	}
	// 2. Case-insensitive advertised ID match.
	if matched == nil {
		for i := range probe.Models {
			if strings.EqualFold(probe.Models[i].ID, canonical) {
				matched = &probe.Models[i]
				break
			}
		}
	}
	// 3. Normalized advertised ID match (e.g. DeepSeek-V4.1-Flash-1214 vs deepseek-4.1-flash-1214).
	wantNorm := normalizeModelKey(canonical)
	if matched == nil {
		for i := range probe.Models {
			if normalizeModelKey(probe.Models[i].ID) == wantNorm {
				matched = &probe.Models[i]
				break
			}
		}
	}
	// 4. Normalized root checkpoint match (provider advertises an alias, e.g. deepseek-4.1-flash-1017
	//    or DeepSeek-V4.1-Flash, whose live root is DeepSeek-V4.1-Flash-1214).
	if matched == nil {
		for i := range probe.Models {
			if probe.Models[i].Root != "" && normalizeModelKey(probe.Models[i].Root) == wantNorm {
				matched = &probe.Models[i]
				break
			}
		}
	}
	// 5. Single-model server/proxy fallback: if this provider serves only one model (either a single
	//    entry in /v1/models or multiple aliases all pointing to the same non-empty root), send its
	//    advertised ID and record its live root checkpoint.
	if matched == nil {
		if len(probe.Models) == 1 {
			matched = &probe.Models[0]
		} else if root0 := strings.TrimSpace(probe.Models[0].Root); root0 != "" {
			allSameRoot := true
			for i := 1; i < len(probe.Models); i++ {
				if strings.TrimSpace(probe.Models[i].Root) != root0 {
					allSameRoot = false
					break
				}
			}
			if allSameRoot {
				matched = &probe.Models[0]
			}
		}
	}
	if matched == nil {
		return wireModel, recordedModel
	}
	if id := strings.TrimSpace(matched.ID); id != "" {
		wireModel = id
	}
	if isReadableModelName(matched.Root) {
		recordedModel = strings.TrimSpace(matched.Root)
	}
	return wireModel, recordedModel
}

// formatModelLog formats recordedModel with wireModel when an alias rewrite occurred.
func formatModelLog(recordedModel, wireModel string) string {
	if wireModel != "" && wireModel != recordedModel {
		return fmt.Sprintf("%s (wire=%s)", recordedModel, wireModel)
	}
	return recordedModel
}

func formatLiveModelsLog(models []providers.Model) string {
	if len(models) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(models))
	for _, m := range models {
		desc := m.ID
		if m.Root != "" {
			short := m.Root
			if len(short) > 48 {
				short = short[:48] + "…"
			}
			desc += " root=" + short
		}
		if m.Window > 0 {
			desc += fmt.Sprintf(" ctx=%d", m.Window)
		}
		if m.OwnedBy != "" {
			desc += " by=" + m.OwnedBy
		}
		parts = append(parts, desc)
	}
	return strings.Join(parts, ", ")
}

func (s *Server) probeProviderModels(ctx context.Context, p *store.Provider) ([]providers.Model, error) {
	key, err := s.st.ProviderKey(p.ID)
	if err != nil {
		s.recordLiveModels(p.ID, nil, err)
		return nil, err
	}
	found, err := providers.Discover(ctx, p.Kind, p.Endpoint, key)
	s.recordLiveModels(p.ID, found, err)
	return found, err
}

// probeProviderJSON handles GET /providers/{id}/probe (owner or admin) to live-probe /v1/models
// and return exact served model IDs, Flare/vLLM root core hashes, owned_by, and context windows.
func (s *Server) probeProviderJSON(w http.ResponseWriter, r *http.Request) {
	p, ok := s.viewProvider(w, r)
	if !ok {
		return
	}
	if store.SearchKind(p.Kind) {
		writeDecisionJSON(w, http.StatusBadRequest, map[string]any{"error": "search provider has no /v1/models endpoint"})
		return
	}
	found, err := s.probeProviderModels(r.Context(), p)
	if err != nil {
		writeDecisionJSON(w, http.StatusBadGateway, map[string]any{
			"provider_id": p.ID,
			"name":        p.Name,
			"permitted":   p.Models,
			"error":       err.Error(),
		})
		return
	}
	type jsonModel struct {
		ID      string `json:"id"`
		Name    string `json:"name,omitempty"`
		Root    string `json:"root,omitempty"`
		OwnedBy string `json:"owned_by,omitempty"`
		Created int64  `json:"created,omitempty"`
		Window  int    `json:"window,omitempty"`
	}
	out := make([]jsonModel, 0, len(found))
	for _, m := range found {
		out = append(out, jsonModel{ID: m.ID, Name: m.Name, Root: m.Root, OwnedBy: m.OwnedBy, Created: m.Created, Window: m.Window})
	}
	writeDecisionJSON(w, http.StatusOK, map[string]any{
		"provider_id": p.ID,
		"name":        p.Name,
		"is_tunnel":   p.IsTunnel,
		"permitted":   p.Models,
		"models":      out,
		"checked_at":  s.clockNow().UTC().Format(time.RFC3339),
	})
}

// modelRow is one line of the models checklist.
type modelRow struct {
	ID, Name  string // Name is the provider's friendly name, or ""
	Root      string // full model root/core hash when reported
	ShortRoot string // first 12 chars of Root for display
	OwnedBy   string
	Window    int
	Checked   bool
}

// providerPage shows a provider. discovered is the list the provider just offered, if it was asked;
// checked is the set of ticked models, or nil to tick the permitted ones.
func (s *Server) providerPage(w http.ResponseWriter, r *http.Request, status int, p *store.Provider, discovered []providers.Model, checked map[string]bool, data map[string]any) {
	if checked == nil {
		checked = map[string]bool{}
		for _, m := range p.Models {
			checked[m] = true
		}
	}
	metaByID := map[string]providers.Model{}
	ids := map[string]bool{}
	if live, ok := s.getLiveModels(p.ID); ok {
		for _, m := range live.Models {
			metaByID[m.ID] = m
		}
		data["LiveProbe"] = live
	}
	for _, m := range discovered {
		metaByID[m.ID] = m
		ids[m.ID] = true
	}
	for _, m := range p.Models {
		ids[m] = true
	}
	for m := range checked {
		ids[m] = true
	}
	rows := make([]modelRow, 0, len(ids))
	for id := range ids {
		meta := metaByID[id]
		sr := meta.Root
		if len(sr) > 48 {
			sr = sr[:48] + "…"
		}
		rows = append(rows, modelRow{
			ID:        id,
			Name:      meta.Name,
			Root:      meta.Root,
			ShortRoot: sr,
			OwnedBy:   meta.OwnedBy,
			Window:    meta.Window,
			Checked:   checked[id],
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	workspaces, err := s.lendable(p)
	if err != nil {
		s.fail(w, err)
		return
	}
	loans, err := s.st.ProviderLoans(p.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	data["Title"], data["P"], data["Rows"], data["Discovered"] = p.Name+" · Providers", p, rows, discovered != nil
	known, err := s.st.ModelWindows(p.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, m := range discovered { // what the provider just said fills what is not set
		if known[m.ID] == 0 && m.Window > 0 {
			known[m.ID] = m.Window
		}
	}
	data["Windows"] = windowLines(known)
	data["IsOwner"], data["Workspaces"], data["Loans"] = p.OwnerID == me(r).ID, workspaces, loans
	data["Pool"] = s.pool.snapshot(p.ID)
	s.render(w, r, status, "provider.html", data)
}

func (s *Server) provider(w http.ResponseWriter, r *http.Request) {
	p, ok := s.viewProvider(w, r)
	if !ok {
		return
	}
	data := map[string]any{}
	switch {
	case r.URL.Query().Has("created"):
		data["Notice"] = "Provider added. Discover its models or enter them below."
	case r.URL.Query().Has("saved"):
		data["Notice"] = "Saved."
	case r.URL.Query().Has("checked"):
		data["Notice"] = "Checked."
	}
	s.providerPage(w, r, http.StatusOK, p, nil, nil, data)
}

func (s *Server) updateProvider(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	f := r.PostForm
	mc, err := parseMaxConcurrent(f.Get("max_concurrent"))
	if err == nil {
		err = s.st.UpdateProvider(p.ID, store.ProviderEdit{
			Name: f.Get("name"), Kind: f.Get("kind"), Endpoint: f.Get("endpoint"),
			Key: f.Get("api_key"), RemoveKey: f.Get("remove_key") == "on", MaxConcurrent: mc,
		})
	}
	if msg, ok := inputError(err); ok {
		f.Del("api_key") // never send a key back to the browser
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, map[string]any{"Error": msg, "Form": f})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if p, err = s.st.Provider(p.ID); err == nil { // the endpoint or key may have changed
		s.checkRoutes(r.Context(), p)
	}
	http.Redirect(w, r, providerPath(p.ID)+"?saved=1", http.StatusSeeOther)
}

// checkRoutes asks the provider's endpoint which decision routes it serves, with its saved key,
// and records the answer. An Anthropic provider has none, and is not asked.
func (s *Server) checkRoutes(ctx context.Context, p *store.Provider) error {
	if p.Kind != store.KindOpenAI { // the other kinds' APIs are known: nothing to ask
		return s.st.SetProviderRoutes(p.ID, false, false)
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil {
		return err
	}
	d, sys, err := providers.Routes(ctx, p.Endpoint, key)
	if err != nil {
		return err
	}
	return s.st.SetProviderRoutes(p.ID, d, sys)
}

// CheckRoutes asks every OpenAI-compatible provider which decision routes and live models it serves.
// It runs once when Autobot starts, and schedules a short follow-up probe for tunnel providers so
// outbound autobot-connector workers have a few seconds to reconnect after a service restart.
func (s *Server) CheckRoutes(ctx context.Context) {
	all, err := s.st.Providers(0)
	if err != nil {
		log.Printf("checking decision routes: %v", err)
		return
	}
	var tunnelRetry []*store.Provider
	probeOne := func(p *store.Provider) {
		if store.SearchKind(p.Kind) {
			return
		}
		found, derr := s.probeProviderModels(ctx, p)
		if derr != nil {
			log.Printf("probing live /v1/models of provider %d (%s): %v", p.ID, p.Name, derr)
			if p.IsTunnel {
				tunnelRetry = append(tunnelRetry, p)
			}
		} else {
			log.Printf("provider %d (%s) live /v1/models: %s", p.ID, p.Name, formatLiveModelsLog(found))
			_ = s.applyDiscoveredWindows(p.ID, found)
		}
		if p.Kind != store.KindOpenAI {
			return
		}
		if err := s.checkRoutes(ctx, p); err != nil {
			log.Printf("checking decision routes of provider %d: %v", p.ID, err)
		}
	}
	for _, p := range all {
		probeOne(p)
	}
	if len(tunnelRetry) > 0 {
		go func(retry []*store.Provider) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(12 * time.Second):
			}
			for _, p := range retry {
				pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				found, derr := s.probeProviderModels(pctx, p)
				cancel()
				if derr != nil {
					log.Printf("probing live /v1/models of tunnel provider %d (%s) after reconnect: %v", p.ID, p.Name, derr)
				} else {
					log.Printf("provider %d (%s) live /v1/models: %s", p.ID, p.Name, formatLiveModelsLog(found))
					_ = s.applyDiscoveredWindows(p.ID, found)
				}
			}
		}(tunnelRetry)
	}
}

// ProbeModelsLoop periodically re-probes /v1/models on every non-search provider so checkpoint
// upgrades, unhealthy backends behind online tunnels, or reconnected tunnel workers automatically
// refresh advertised IDs, live root names, and pool eligibility.
// Unhealthy providers are re-probed every 1 minute for fast recovery; healthy ones every 5 minutes.
func (s *Server) ProbeModelsLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			all, err := s.st.Providers(0)
			if err != nil {
				continue
			}
			now := s.clockNow().UTC()
			for _, p := range all {
				if store.SearchKind(p.Kind) {
					continue
				}
				if p.IsTunnel && s.infTunnel.OnlineWorkers(p.ID) == 0 {
					continue
				}
				prev, hadPrev := s.getLiveModels(p.ID)
				if hadPrev && prev.Err == "" && now.Sub(prev.CheckedAt) < 5*time.Minute {
					s.runDegradedCanaries(ctx, p)
					continue
				}
				prevSig := ""
				if hadPrev && len(prev.Models) > 0 {
					prevSig = formatLiveModelsLog(prev.Models)
				}
				pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				found, derr := s.probeProviderModels(pctx, p)
				cancel()
				if derr != nil {
					if !hadPrev || prev.Err == "" {
						log.Printf("provider %d (%s) live /v1/models probe failed (skipping in pools until recovered): %v", p.ID, p.Name, derr)
					}
					continue
				}
				newSig := formatLiveModelsLog(found)
				if hadPrev && prev.Err != "" {
					log.Printf("provider %d (%s) live /v1/models recovered: %s", p.ID, p.Name, newSig)
				} else if newSig != prevSig {
					log.Printf("provider %d (%s) live /v1/models updated: %s", p.ID, p.Name, newSig)
				}
				_ = s.applyDiscoveredWindows(p.ID, found)
				// Run a live 16-token inference canary for any degraded model whose cooldown has
				// elapsed so broken/crawling donors stay quarantined until they prove fast inference.
				s.runDegradedCanaries(ctx, p)
			}
		}
	}
}

var canaryHTTP = &http.Client{
	Transport:     netguard.Transport(),
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *Server) runDegradedCanaries(ctx context.Context, p *store.Provider) {
	if s.pool == nil || p == nil || p.Kind != store.KindOpenAI {
		return
	}
	targets := s.pool.canaryTargets(p.ID)
	if len(targets) == 0 {
		return
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil {
		return
	}
	for _, model := range targets {
		wireModel, _ := s.resolveProviderModel(p.ID, model)
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		start := s.clockNow()
		cerr := probeChatCanary(cctx, p.Endpoint, key, wireModel)
		elapsed := s.clockNow().Sub(start)
		cancel()
		if cerr == nil && elapsed < canaryMaxLatency {
			s.pool.recordCanary(p.ID, model, true, elapsed, "")
			log.Printf("provider %d (%s) model=%s passed inference canary in %s — restored to healthy pool",
				p.ID, p.Name, model, elapsed.Round(time.Millisecond))
		} else {
			reason := ""
			if cerr != nil {
				reason = cerr.Error()
			}
			s.pool.recordCanary(p.ID, model, false, elapsed, reason)
			log.Printf("provider %d (%s) model=%s failed inference canary (%s, elapsed=%s) — keeping quarantined",
				p.ID, p.Name, model, reason, elapsed.Round(time.Millisecond))
		}
	}
}

func probeChatCanary(ctx context.Context, endpoint, key, wireModel string) error {
	payload := map[string]any{
		"model":      wireModel,
		"max_tokens": 16,
		"messages": []map[string]string{
			{"role": "user", "content": "Reply with just OK."},
		},
	}
	body, _ := json.Marshal(payload)
	url := strings.TrimRight(endpoint, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := canaryHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return fmt.Errorf("invalid canary JSON: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return errors.New("empty choices in canary response")
	}
	return nil
}

// seedProviderPoolHealth replays the last 2 hours of finished agent runs from SQLite into s.pool
// on startup so restarts and deploys never erase a degraded donor's recent reliability history.
func (s *Server) seedProviderPoolHealth() {
	if s.pool == nil || s.st == nil {
		return
	}
	since := s.clockNow().Add(-2 * time.Hour)
	samples, err := s.st.RecentProviderRuns(since)
	if err != nil || len(samples) == 0 {
		return
	}
	// Map each provider's configured model names so recorded root names (e.g. DeepSeek-V4.1-Flash-1214)
	// seed the matching configured pool key (e.g. deepseek-4.1-flash-1214).
	provModels := map[int64][]string{}
	if all, err := s.st.Providers(0); err == nil {
		for _, p := range all {
			if full, err := s.st.Provider(p.ID); err == nil && full != nil {
				provModels[p.ID] = full.Models
			}
		}
	}
	for _, r := range samples {
		var tr agent.Transcript
		_ = json.Unmarshal([]byte(r.Summary), &tr)
		ok := r.Status == agent.Met
		reason := ""
		if !ok {
			if r.Status == agent.Budget && strings.TrimSpace(tr.Report) != "" {
				// Budget runs that still produced a report (turn cap on fast providers) are not provider faults.
				continue
			}
			reason = cmp.Or(tr.Error, r.Status)
		}
		targetModel := r.Model
		for _, cfgM := range provModels[r.ProviderID] {
			if strings.EqualFold(cfgM, r.Model) || normalizeModelKey(cfgM) == normalizeModelKey(r.Model) {
				targetModel = cfgM
				break
			}
		}
		s.pool.seedOutcome(r.ProviderID, targetModel, ok, r.StartedAt, reason)
	}
}

func (s *Server) applyDiscoveredWindows(providerID int64, found []providers.Model) error {
	known, err := s.st.ModelWindows(providerID)
	if err != nil {
		return err
	}
	set := map[string]int{}
	for _, m := range found {
		if m.Window > 0 && known[m.ID] == 0 {
			set[m.ID] = m.Window
		}
	}
	if len(set) == 0 {
		return nil
	}
	return s.st.SetModelWindows(providerID, set)
}

// fillWindows sets the context window of each permitted model that has none, from what the
// provider's model list says; a window someone set is kept. Without it an agent would assume a
// small window and compact far too early.
func (s *Server) fillWindows(ctx context.Context, p *store.Provider) error {
	p, err := s.st.Provider(p.ID) // with its permitted models
	if err != nil {
		return err
	}
	known, err := s.st.ModelWindows(p.ID)
	if err != nil {
		return err
	}
	missing := false
	for _, m := range p.Models {
		missing = missing || known[m] == 0
	}
	if !missing {
		return nil
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil {
		return err
	}
	found, err := providers.Discover(ctx, p.Kind, p.Endpoint, key)
	if err != nil {
		return err
	}
	set := map[string]int{}
	for _, m := range found {
		if m.Window > 0 && known[m.ID] == 0 {
			set[m.ID] = m.Window
		}
	}
	if len(set) == 0 {
		return nil
	}
	return s.st.SetModelWindows(p.ID, set)
}

// recheckRoutes is the provider page's "Check again".
func (s *Server) recheckRoutes(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	err := s.checkRoutes(r.Context(), p)
	if err != nil {
		s.providerPage(w, r, http.StatusBadGateway, p, nil, nil, map[string]any{"Error": "Could not check the decision routes. " + err.Error()})
		return
	}
	http.Redirect(w, r, providerPath(p.ID)+"?checked=1", http.StatusSeeOther)
}

// discoverModels asks the provider, with its saved connection settings, which models it offers.
func (s *Server) discoverModels(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	if store.SearchKind(p.Kind) {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, map[string]any{"Error": "A search provider has no models."})
		return
	}
	key, err := s.st.ProviderKey(p.ID)
	if errors.Is(err, store.ErrKeyUnreadable) {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, map[string]any{"Error": err.Error() + "."})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	found, err := providers.Discover(r.Context(), p.Kind, p.Endpoint, key)
	s.recordLiveModels(p.ID, found, err)
	if err != nil {
		s.providerPage(w, r, http.StatusBadGateway, p, nil, nil, map[string]any{
			"Error": "Could not list the models. " + err.Error() + " You can still enter model IDs by hand."})
		return
	}
	if found == nil {
		found = []providers.Model{} // asked, and the answer was empty
	}
	if s.checkRoutes(r.Context(), p) == nil {
		if fresh, err := s.st.Provider(p.ID); err == nil {
			p = fresh
		}
	}
	s.providerPage(w, r, http.StatusOK, p, found, nil, map[string]any{})
}

func (s *Server) setProviderModels(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	f := r.PostForm
	picked := map[string]bool{}
	chosen := append([]string{}, f["model"]...)
	for _, m := range chosen {
		picked[m] = true
	}
	for _, line := range strings.Split(f.Get("other"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			chosen = append(chosen, line)
		}
	}
	windows, err := parseWindows(f.Get("windows"))
	if err != nil {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, picked, map[string]any{"Error": err.Error(), "Form": f})
		return
	}
	err = s.st.SetProviderModels(p.ID, chosen)
	if msg, ok := inputError(err); ok {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, picked, map[string]any{"Error": msg, "Form": f})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	// The box holds every window: a permitted model it does not name has none.
	all := map[string]int{}
	for _, m := range chosen {
		all[m] = windows[m]
	}
	if err := s.st.SetModelWindows(p.ID, all); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, providerPath(p.ID)+"?saved=1", http.StatusSeeOther)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm")), p.Name) {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, map[string]any{
			"Error": "The provider was not deleted: type its name, " + p.Name + ", to confirm."})
		return
	}
	if err := s.st.DeleteProvider(p.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.infTunnel.Invalidate(p.ID)
	http.Redirect(w, r, "/providers?deleted=1", http.StatusSeeOther)
}

// sampleQuestions is what "Try a decision" asks: enough to show the protocol works end to end.
var sampleInput = `A pull request changes a retry loop: it now retries a failed upload forever, with no delay
between attempts, instead of three times with a one-second back-off.`

func sampleQuestions(kind string) []decisions.Question {
	qs := []decisions.Question{
		{Name: "verdict", Type: "choice", Instructions: "Should a reviewer approve this change?", Options: []decisions.Option{
			{Name: "approve", Description: "The change is safe to merge."},
			{Name: "request-changes", Description: "The change needs work before it can merge."}}},
		{Name: "risky", Type: "yesno", Instructions: "Could this change overload the upload service?"},
	}
	if kind == store.KindSystemOne {
		qs = append(qs, decisions.Question{Name: "severity", Type: "score", Instructions: "How severe is the problem?",
			Levels: []string{"No problem", "Minor", "Serious", "Critical"}})
	}
	return qs
}

// tryDecision asks a permitted model the sample questions and shows its answers.
func (s *Server) tryDecision(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	model := r.PostForm.Get("model")
	permitted := false
	for _, m := range p.Models {
		permitted = permitted || m == model
	}
	api := p.DecisionAPI()
	if !permitted || api == "" {
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, map[string]any{"Error": "Choose one of this provider's permitted models."})
		return
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil && !errors.Is(err, store.ErrKeyUnreadable) {
		s.fail(w, err)
		return
	}
	wireModel, recordedModel := s.resolveProviderModel(p.ID, model)
	answers, err := decisions.Ask(r.Context(), api, p.Endpoint, key, wireModel, sampleInput, sampleQuestions(api))
	data := map[string]any{"Form": r.PostForm}
	if err != nil {
		data["Error"] = "The decision failed: " + err.Error() + "."
		s.providerPage(w, r, http.StatusBadGateway, p, nil, nil, data)
		return
	}
	data["Tried"], data["Notice"] = answers, "Answered by "+recordedModel+"."
	s.providerPage(w, r, http.StatusOK, p, nil, nil, data)
}

// trySearch runs a search with a search provider and shows the results.
func (s *Server) trySearch(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	if !store.SearchKind(p.Kind) {
		http.NotFound(w, r)
		return
	}
	key, err := s.st.ProviderKey(p.ID)
	if err != nil && !errors.Is(err, store.ErrKeyUnreadable) {
		s.fail(w, err)
		return
	}
	data := map[string]any{"Form": r.PostForm}
	if key == "" {
		data["Error"] = "Save the API key first."
		s.providerPage(w, r, http.StatusBadRequest, p, nil, nil, data)
		return
	}
	results, err := search.Search(r.Context(), p.Kind, p.Endpoint, key, r.PostForm.Get("q"), 5)
	if err != nil {
		data["Error"] = "The search failed: " + err.Error() + "."
		s.providerPage(w, r, http.StatusBadGateway, p, nil, nil, data)
		return
	}
	data["Results"], data["Searched"] = results, true
	s.providerPage(w, r, http.StatusOK, p, nil, nil, data)
}

// lendProvider sets the workspaces the provider is lent to. Only the owner may, and only to
// workspaces the owner is assigned to.
func (s *Server) lendProvider(w http.ResponseWriter, r *http.Request) {
	p, ok := s.targetProvider(w, r)
	if !ok {
		return
	}
	workspaces, err := s.lendable(p)
	if err != nil {
		s.fail(w, err)
		return
	}
	allowed := map[int64]bool{}
	for _, ws := range workspaces {
		allowed[ws.ID] = true
	}
	var ids []int64
	for _, v := range r.PostForm["workspace"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || !allowed[id] {
			http.Error(w, "You can lend a provider only to workspaces you are assigned to.", http.StatusForbidden)
			return
		}
		ids = append(ids, id)
	}
	if err := s.st.LendProvider(p, ids, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, providerPath(p.ID)+"?saved=1", http.StatusSeeOther)
}

// windowLines writes context windows as the provider page's box shows them: "model tokens" a line.
func windowLines(windows map[string]int) string {
	ids := make([]string, 0, len(windows))
	for id, n := range windows {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "%s %d\n", id, windows[id])
	}
	return b.String()
}

// parseWindows reads the box: one "model tokens" a line, the number perhaps with commas, or ending
// in k or m (128k).
func parseWindows(text string) (map[string]int, error) {
	out := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		bad := fmt.Errorf("%q is not a context window: write a model ID, a space and a number of tokens, such as deepseek-flash 1000000.", strings.TrimSpace(line))
		if len(fields) != 2 {
			return nil, bad
		}
		num, mult := strings.ReplaceAll(strings.ToLower(fields[1]), ",", ""), 1
		switch {
		case strings.HasSuffix(num, "k"):
			num, mult = strings.TrimSuffix(num, "k"), 1000
		case strings.HasSuffix(num, "m"):
			num, mult = strings.TrimSuffix(num, "m"), 1_000_000
		}
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 || n*mult > 100_000_000 {
			return nil, bad
		}
		out[fields[0]] = n * mult
	}
	return out, nil
}
