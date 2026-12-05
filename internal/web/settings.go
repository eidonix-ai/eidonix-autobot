package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/index"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

// checkRepo confirms the repository name exists on GitHub, using token when there is one, and
// returns it as GitHub spells it, or a *store.InputError to show the admin. When GitHub cannot be
// asked, the name is refused rather than saved unchecked.
func (s *Server) checkRepo(ctx context.Context, name, token string) (string, error) {
	canonical, err := s.gh.RepoName(ctx, token, name)
	switch {
	case errors.Is(err, github.ErrNoRepo) && token == "":
		return "", inputf("GitHub has no public repository named %s. If it is private, enter the GitHub user and token Autobot should use for it.", name)
	case errors.Is(err, github.ErrNoRepo):
		return "", inputf("%s is not on GitHub, or this workspace's GitHub user cannot see it.", name)
	case err != nil:
		return "", inputf("Could not confirm %s on GitHub (%v), so nothing was saved.", name, err)
	}
	return canonical, nil
}

// checkIdentity confirms a GitHub user and token can see the repository, as an input error if not.
func (s *Server) checkIdentity(ctx context.Context, login, token, name string) (*github.Identity, error) {
	if login == "" || token == "" {
		return nil, inputf("Enter both the GitHub user and that user's token.")
	}
	id, err := s.gh.CheckIdentity(ctx, login, token, name)
	if err != nil {
		return nil, inputf("The GitHub identity was not saved: %v.", err)
	}
	return id, nil
}

func inputf(format string, a ...any) error { return &store.InputError{Msg: fmt.Sprintf(format, a...)} }

// identity returns a workspace's GitHub identity, or nil when it has none.
func (s *Server) identity(ws *store.Workspace) (*store.GitHubIdentity, error) {
	id, err := s.st.GitHub(ws.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return id, err
}

// token is the workspace's GitHub token for API calls, or "" when it has none that can be read.
func (s *Server) token(ws *store.Workspace) (string, error) {
	id, err := s.identity(ws)
	if err != nil || id == nil {
		return "", err
	}
	return id.Token, nil
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	login, token := strings.TrimSpace(f.Get("gh_login")), strings.TrimSpace(f.Get("gh_token"))
	name, err := store.NormalizeWorkspaceName(f.Get("name"))
	if err == nil {
		if login == "" && token == "" {
			name, err = s.checkRepo(r.Context(), name, "")
		} else {
			var id *github.Identity
			if id, err = s.checkIdentity(r.Context(), login, token, name); err == nil {
				name, login = id.Repo, id.Login
			}
		}
	}
	var ws *store.Workspace
	if err == nil {
		ws, err = s.st.CreateWorkspace(name, me(r), login, token)
	}
	if msg, ok := inputError(err); ok {
		f.Del("gh_token") // never send a token back to the browser
		s.homePage(w, r, http.StatusBadRequest, map[string]any{"Error": msg, "Form": f})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, kind := range []string{workflow.PR, workflow.Issue} {
		if raw := workflow.StarterGraph(kind, ws.Name, login); raw != "" {
			if _, err := s.st.SaveWorkflow(ws.ID, kind, 0, raw, me(r)); err != nil {
				log.Printf("seeding %s starter workflow for %s: %v", kind, ws.Name, err)
			}
		}
	}
	http.Redirect(w, r, ws.Path(), http.StatusSeeOther)
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	data := map[string]any{}
	if msg := strings.TrimSpace(r.URL.Query().Get("notice")); msg != "" {
		data["Notice"] = msg
	} else if r.URL.Query().Has("saved") {
		data["Notice"] = "Saved."
	}
	if derr := strings.TrimSpace(r.URL.Query().Get("discord_error")); derr != "" {
		data["DiscordError"] = derr
	}
	if dnotice := strings.TrimSpace(r.URL.Query().Get("discord_notice")); dnotice != "" {
		data["DiscordNotice"] = dnotice
	}
	s.settingsPage(w, r, http.StatusOK, ws, data)
}

// wsSettingsProbe caches the slow live external checks (GitHub CheckIdentity + Discord Me/Channels)
// shown on the Settings page so opening Settings is instant (<50ms) instead of blocking on 7+ HTTP calls.
type wsSettingsProbe struct {
	at            time.Time
	ghLogin       string
	ghLive        *github.Identity
	ghProblem     string
	botKey        string
	botName       string
	forums        []discord.Channel
	mergeChannels []discord.Channel
	discordErr    string
	refreshing    bool
}

const settingsProbeTTL = 5 * time.Minute

func (s *Server) invalidateSettingsProbe(wsID int64) {
	s.settingsCacheMu.Lock()
	delete(s.settingsCache, wsID)
	s.settingsCacheMu.Unlock()
}

// loadSettingsProbe returns cached GitHub + Discord probe results for ws, running both external
// checks concurrently on a cold miss and refreshing stale entries asynchronously in the background.
func (s *Server) loadSettingsProbe(ctx context.Context, ws *store.Workspace, gh *store.GitHubIdentity, bot *discord.Bot, botKey string) *wsSettingsProbe {
	ghLogin := ""
	if gh != nil {
		ghLogin = gh.Login
	}
	s.settingsCacheMu.Lock()
	cached := s.settingsCache[ws.ID]
	if cached != nil && cached.ghLogin == ghLogin && cached.botKey == botKey {
		age := time.Since(cached.at)
		if age < settingsProbeTTL {
			if age >= 2*time.Minute && !cached.refreshing {
				cached.refreshing = true
				wsCopy := *ws
				go func() {
					defer survive("settings probe refresh", nil)
					rctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					s.fetchSettingsProbe(rctx, &wsCopy, gh, bot, botKey)
				}()
			}
			out := *cached
			s.settingsCacheMu.Unlock()
			return &out
		}
	}
	s.settingsCacheMu.Unlock()
	return s.fetchSettingsProbe(ctx, ws, gh, bot, botKey)
}

func (s *Server) fetchSettingsProbe(ctx context.Context, ws *store.Workspace, gh *store.GitHubIdentity, bot *discord.Bot, botKey string) *wsSettingsProbe {
	p := &wsSettingsProbe{at: time.Now(), botKey: botKey}
	if gh != nil {
		p.ghLogin = gh.Login
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	if gh != nil {
		if gh.Err != nil {
			p.ghProblem = gh.Err.Error()
		} else {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if live, err := s.gh.CheckIdentity(pctx, gh.Login, gh.Token, ws.Name); err != nil {
					p.ghProblem = "GitHub no longer accepts this identity: " + err.Error() + "."
				} else {
					p.ghLive = live
				}
			}()
		}
	}
	if bot != nil {
		var meRes *discord.Me
		var meErr error
		var texts, forums []discord.Channel
		var chErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			meRes, meErr = bot.Me(pctx)
		}()
		go func() {
			defer wg.Done()
			texts, forums, chErr = bot.Channels(pctx)
		}()
		wg.Wait()
		if meErr != nil {
			p.discordErr = meErr.Error() + "."
		} else {
			p.botName = meRes.Username
			p.forums = forums
			p.mergeChannels = append(append([]discord.Channel(nil), texts...), forums...)
			if chErr != nil {
				p.discordErr = "Could not ask Discord for its forums: " + chErr.Error() + "."
			}
		}
	} else {
		wg.Wait()
	}

	s.settingsCacheMu.Lock()
	if s.settingsCache == nil {
		s.settingsCache = map[int64]*wsSettingsProbe{}
	}
	s.settingsCache[ws.ID] = p
	s.settingsCacheMu.Unlock()
	return p
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, status int, ws *store.Workspace, data map[string]any) {
	users, err := s.st.Users()
	if err != nil {
		s.fail(w, err)
		return
	}
	members, err := s.st.Members(ws.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	assigned := map[int64]bool{}
	for _, m := range members {
		assigned[m.ID] = true
	}
	gh, err := s.identity(ws)
	if err != nil {
		s.fail(w, err)
		return
	}
	login := ""
	if f, ok := data["Form"].(url.Values); ok && f.Has("gh_login") {
		login = f.Get("gh_login")
	}
	if gh != nil && login == "" {
		login = gh.Login
	}
	bot, botKey := s.bot(ws)
	probe := s.loadSettingsProbe(r.Context(), ws, gh, bot, botKey)
	if gh != nil {
		if probe.ghProblem != "" {
			data["GHProblem"] = probe.ghProblem
		} else if probe.ghLive != nil {
			data["Live"] = probe.ghLive
		}
	}
	data["Title"], data["WS"], data["Users"], data["Assigned"] = "Settings · "+ws.Name, ws, users, assigned
	data["GH"], data["GHLogin"] = gh, login
	if _, typed := data["OptOutTyped"]; typed {
		data["OptOut"] = data["OptOutTyped"]
	} else {
		data["OptOut"] = s.optOut(ws)
	}
	if _, typed := data["MaxRunsTyped"]; typed {
		data["MaxRuns"] = data["MaxRunsTyped"]
	} else {
		data["MaxRuns"] = s.st.MaxRuns(ws.ID)
	}
	data["MaxRunsMin"], data["MaxRunsMax"] = store.MinMaxRuns, store.MaxMaxRuns
	data["SecretPath"], data["NewSecret"] = SecretPath, newSecret()
	s.discordSettingsFromProbe(r, ws, bot != nil, botKey, probe, data)
	if st, err := index.StatusOf(s.st, ws.ID); err == nil {
		data["Index"] = st
	}
	s.repoSettings(ws, data)

	s.render(w, r, status, "settings.html", data)
}

func (s *Server) renameWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	token, err := s.token(ws)
	if err != nil {
		s.fail(w, err)
		return
	}
	name, err := store.NormalizeWorkspaceName(r.PostForm.Get("name"))
	if err == nil {
		name, err = s.checkRepo(r.Context(), name, token)
	}
	var renamed *store.Workspace
	if err == nil {
		renamed, err = s.st.RenameWorkspace(ws.ID, name, me(r))
	}
	if msg, ok := inputError(err); ok {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"Error": msg, "Form": r.PostForm})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateSettingsProbe(renamed.ID)
	http.Redirect(w, r, renamed.Path()+"/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) setGitHub(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	login, token := strings.TrimSpace(r.PostForm.Get("gh_login")), strings.TrimSpace(r.PostForm.Get("gh_token"))
	id, err := s.checkIdentity(r.Context(), login, token, ws.Name)
	if err == nil {
		err = s.st.SetGitHub(ws.ID, id.Login, token, me(r))
	}
	if msg, ok := inputError(err); ok {
		form := r.PostForm
		form.Del("gh_token")
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"Error": msg, "Form": form})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateSettingsProbe(ws.ID)
	http.Redirect(w, r, ws.Path()+"/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) removeGitHub(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	// A private repository needs an identity: check it is visible without one before removing it.
	if _, err := s.gh.RepoName(r.Context(), "", ws.Name); err != nil {
		msg := fmt.Sprintf("%s is private, so Autobot needs a GitHub identity for it. Save a new user and token instead of removing it.", ws.Name)
		if !errors.Is(err, github.ErrNoRepo) {
			msg = fmt.Sprintf("Could not check whether %s is public (%v), so the identity was kept.", ws.Name, err)
		}
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{"Error": msg})
		return
	}
	if err := s.st.RemoveGitHub(ws.ID, me(r)); err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateSettingsProbe(ws.ID)
	http.Redirect(w, r, ws.Path()+"/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) setMembers(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	var ids []int64
	for _, v := range r.PostForm["member"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	if err := s.st.SetMembers(ws.ID, ids, me(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "One of those users no longer exists; reload the page.", http.StatusBadRequest)
			return
		}
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, ws.Path()+"/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm")), ws.Name) {
		s.settingsPage(w, r, http.StatusBadRequest, ws, map[string]any{
			"Error": "The workspace was not deleted: type its name, " + ws.Name + ", to confirm."})
		return
	}
	if err := s.st.DeleteWorkspace(ws.ID); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/?deleted=1", http.StatusSeeOther)
}
