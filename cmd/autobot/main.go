// Command autobot runs the Autobot web service and manages its users from the command line.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/eidonix-ai/autobot/internal/discord"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/netguard"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/web"
	"github.com/eidonix-ai/autobot/internal/workflow"
	"golang.org/x/term"
)

const usage = `Usage:
  autobot serve   [-db FILE] [-addr HOST:PORT]     run the web service
  autobot useradd [-db FILE] [-admin] [-name "Display Name"] USERNAME
  autobot passwd  [-db FILE] USERNAME              set a user's password (signs them out)
  autobot machine [-db FILE] add OWNER/REPO NAME   add a donated machine; prints its token once
  autobot run     [-db FILE] [-ref REF] [-gpus N] [-minutes M] OWNER/REPO MACHINE < SCRIPT
                                                   queue a test run, as the first admin; prints its id
  autobot case    [-db FILE] open OWNER/REPO NUMBER   open the case for an issue or PR (public repos)
  autobot case    [-db FILE] note OWNER/REPO NUMBER AUTHOR < TEXT
                                                   add a finalized contribution to a case
  autobot charter [-db FILE] get OWNER/REPO        print a workspace's current charter
  autobot charter [-db FILE] [-as USERNAME] set OWNER/REPO < FILE
                                                   save FILE as the next charter revision
  autobot stop-run [-db FILE] [-by NAME] RUN_ID... mark queued/running workflow run(s) stopped
  autobot inference [-db FILE] [-key FILE] approve [-max N] ID
                                                   approve a pending inference donation request
  autobot pool-model [-db FILE] MODEL              switch pinned provider refs for MODEL to pooled (provider=0) on live canvases
  autobot switch-model [-db FILE] [-providers IDs] OLD_MODEL NEW_MODEL
                                                   migrate OLD_MODEL -> NEW_MODEL on selected providers and live canvases (archiving snapshots)
  autobot wire-owner-decision [-db FILE]           add & link an Owner Decision trigger block onto live PR canvases missing one
  autobot wire-ci-approval-gate [-db FILE] [-route-backlog] add .github/* CI approval gate before Merge Queue on live PR canvases (and optionally route reviewed backlog CI PRs)
  autobot sync-tentative-merge-ready [-db FILE]    add Tentative Merge Ready (available-hardware verification) policy to live PR canvases
  autobot revert-overview-section [-db FILE]       remove Overview block from GitHub PR review/summary prompts on live canvases
  autobot sync-testing-workflows [-db FILE]        sync direct Test Engineer Testing canvases and critical-only Test Recommendation gates on live repos

The first visitor to the web interface creates the first admin account. useradd and passwd
are for recovery; they read the password from the terminal, or from the first line of stdin.
`

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "useradd":
		err = useradd(os.Args[2:])
	case "passwd":
		err = passwd(os.Args[2:])
	case "charter":
		err = charter(os.Args[2:])
	case "machine":
		err = machine(os.Args[2:])
	case "run":
		err = queueRun(os.Args[2:])
	case "case":
		err = caseCmd(os.Args[2:])
	case "stop-run":
		err = stopRunCmd(os.Args[2:])
	case "resume-runs":
		err = resumeRunsCmd(os.Args[2:])
	case "inference":
		err = inferenceCmd(os.Args[2:])
	case "pool-model":
		err = poolModelCmd(os.Args[2:])
	case "switch-model":
		err = switchModelCmd(os.Args[2:])
	case "wire-owner-decision":
		err = wireOwnerDecisionCmd(os.Args[2:])
	case "wire-ci-approval-gate":
		err = wireCIApprovalGateCmd(os.Args[2:])
	case "wire-charter-exemption":
		err = wireCharterExemptionCmd(os.Args[2:])
	case "repair-discord-rollups":
		err = repairDiscordRollupsCmd(os.Args[2:])
	case "sync-tentative-merge-ready":
		err = syncTentativeMergeReadyCmd(os.Args[2:])
	case "revert-overview-section":
		err = revertOverviewSectionCmd(os.Args[2:])
	case "sync-testing-workflows":
		err = syncTestingWorkflowsCmd(os.Args[2:])
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal("autobot: ", err)
	}
}

func dbFlag(fs *flag.FlagSet) *string {
	return fs.String("db", "autobot.db", "SQLite database file")
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	db := dbFlag(fs)
	addr := fs.String("addr", "127.0.0.1:8080", "address to listen on")
	keyFile := fs.String("key", "", "file holding the hex key that encrypts GitHub tokens (default: the systemd credential secret-key, else DB.key, created if missing)")
	fs.Parse(args)

	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	key, err := loadKey(*keyFile, *db)
	if err != nil {
		return err
	}
	if err := st.UseKey(key); err != nil {
		return err
	}
	if n, err := st.MigrateLegacyDiscordBots(); err != nil {
		log.Printf("migrating legacy Discord bots: %v", err)
	} else if n > 0 {
		log.Printf("migrated %d legacy workspace Discord bot(s) to shared Discord bots", n)
	}
	if err := st.StopOrphanRuns(); err != nil { // their goroutines died with the last process
		return err
	}
	if err := st.StopOrphanWorkflows(workflow.Restartable); err != nil { // what may run again goes back to the queue
		return err
	}
	if err := st.MoveRunFiles(); err != nil { // test-run output and agent messages that earlier versions kept in the database
		return err
	}
	// Providers reach only public addresses, and these hosts, which an admin trusts on the LAN.
	trusted, err := st.TrustedHosts()
	if err != nil {
		return err
	}
	netguard.SetTrusted(trusted)
	if users, err := st.Users(); err != nil {
		return err
	} else if len(users) == 0 {
		log.Printf("no users yet: the first visitor to the web interface creates the admin account")
	}
	ui, err := web.New(st, &github.Client{})
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           ui.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go ui.Watch(ctx)
	go ui.CheckRoutes(ctx)
	go ui.ProbeModelsLoop(ctx)
	go ui.ResumeWorkflows(ctx) // runs that were waiting for a person when Autobot stopped
	go ui.RunQueue(ctx)        // starts the queued runs that fit, now and every 30 seconds
	go ui.Poll(ctx)
	go ui.RunDiscord(ctx)
	go ui.Retain(ctx) // deletes run details that have outlived their keeping
	go ui.Index(ctx)          // the local copy of each workspace's pull requests and issues
	go ui.WarmMergeGates(ctx) // pre-warms live GitHub CI & conflict status for instant /merge-ready clicks
	ui.UseRepos(*db)  // a local copy of each workspace's repository, for the agents' code tools
	go ui.SyncRepos(ctx)
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- srv.Shutdown(shutdown)
	}()
	log.Printf("autobot listening on http://%s (database %s)", *addr, *db)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}

// loadKey reads the 32-byte key that encrypts GitHub tokens, written as 64 hex digits. Without
// -key it uses the systemd credential "secret-key" when the service has one, and otherwise
// DB.key next to the database, creating that file on first use (for development).
func loadKey(path, db string) ([]byte, error) {
	if path == "" {
		if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
			path = filepath.Join(dir, "secret-key")
		}
	}
	if path == "" {
		path = db + ".key"
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			key := make([]byte, 32)
			rand.Read(key)
			if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
				return nil, err
			}
			log.Printf("created the encryption key %s: back it up separately from the database; without it saved GitHub tokens cannot be read", path)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("encryption key: %w", err)
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("encryption key %s must be 64 hex digits", path)
	}
	return key, nil
}

func useradd(args []string) error {
	fs := flag.NewFlagSet("useradd", flag.ExitOnError)
	db := dbFlag(fs)
	admin := fs.Bool("admin", false, "make the user an admin")
	name := fs.String("name", "", "display name")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("useradd needs exactly one USERNAME")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	pw, err := readPassword()
	if err != nil {
		return err
	}
	u, err := st.CreateUser(fs.Arg(0), *name, pw, *admin)
	if err != nil {
		return err
	}
	role := "regular user"
	if u.IsAdmin {
		role = "admin"
	}
	fmt.Printf("added %s (%s)\n", u.Username, role)
	return nil
}

func passwd(args []string) error {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("passwd needs exactly one USERNAME")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	u, err := st.UserByUsername(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("user %q: %w", fs.Arg(0), err)
	}
	pw, err := readPassword()
	if err != nil {
		return err
	}
	if err := st.SetPassword(u.ID, pw, ""); err != nil {
		return err
	}
	fmt.Printf("password set for %s\n", u.Username)
	return nil
}

// machine adds a donated machine to a workspace, recorded as the first admin, and prints the
// token its connector signs in with. Only the token's hash is kept, so this is the only copy.
func machine(args []string) error {
	fs := flag.NewFlagSet("machine", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	if fs.NArg() != 3 || fs.Arg(0) != "add" {
		return errors.New("usage: autobot machine [-db FILE] add OWNER/REPO NAME")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ws, err := st.Workspace(fs.Arg(1))
	if err != nil {
		return fmt.Errorf("workspace %s: %w", fs.Arg(1), err)
	}
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	_, token, err := st.AddMachine(ws.ID, fs.Arg(2), admin)
	if err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}

// queueRun queues a test run on a machine, as the Run button does.
func queueRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	db := dbFlag(fs)
	ref := fs.String("ref", "", "branch, tag or commit of the repository to check out")
	gpus := fs.Int("gpus", 1, "GPUs the run needs")
	minutes := fs.Int("minutes", 30, "time limit")
	fs.Parse(args)
	if fs.NArg() != 2 {
		return errors.New("usage: autobot run [-db FILE] [-ref REF] [-gpus N] [-minutes M] OWNER/REPO MACHINE < SCRIPT")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ws, err := st.Workspace(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("workspace %s: %w", fs.Arg(0), err)
	}
	machines, err := st.Machines(ws.ID)
	if err != nil {
		return err
	}
	var m *store.Machine
	for i := range machines {
		if machines[i].Name == fs.Arg(1) {
			m = &machines[i]
		}
	}
	if m == nil {
		return fmt.Errorf("no machine %s in %s", fs.Arg(1), ws.Name)
	}
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	script, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		return err
	}
	commit := ""
	if *ref != "" {
		if commit, err = (&github.Client{}).CommitSHA(context.Background(), "", ws.Name, *ref); err != nil {
			return err
		}
	}
	// Without the service's key the command has no token, so it handles public repositories only.
	run, err := st.QueueRun(m, strings.TrimSpace(string(script)), *ref, commit, false, *gpus, time.Duration(*minutes)*time.Minute, admin)
	if err != nil {
		return err
	}
	fmt.Println(run.ID)
	return nil
}

// caseCmd opens a case or adds a note to one, as intake and Autobot's agents will.
func caseCmd(args []string) error {
	fs := flag.NewFlagSet("case", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	op := fs.Arg(0)
	if !(op == "open" && fs.NArg() == 3) && !(op == "note" && fs.NArg() == 4) {
		return errors.New("usage: autobot case [-db FILE] open OWNER/REPO NUMBER | note OWNER/REPO NUMBER AUTHOR < TEXT")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ws, err := st.Workspace(fs.Arg(1))
	if err != nil {
		return fmt.Errorf("workspace %s: %w", fs.Arg(1), err)
	}
	number, err := strconv.Atoi(fs.Arg(2))
	if err != nil {
		return fmt.Errorf("%q is not an issue or PR number", fs.Arg(2))
	}
	if op == "open" {
		// Without the service's key the command has no token, so it reads public repositories only.
		c, created, err := web.OpenCase(context.Background(), st, &github.Client{}, "", ws, number)
		if err != nil {
			return err
		}
		what := "opened"
		if !created {
			what = "already open:"
		}
		fmt.Printf("%s %s %s, case %s\n", what, ws.Name, c.Label(), c.UUID)
		return nil
	}
	c, err := st.CaseByNumber(ws.ID, number)
	if err != nil {
		return fmt.Errorf("no case for #%d in %s: %w", number, ws.Name, err)
	}
	text, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	id, err := st.StartContribution(c.UUID, fs.Arg(3))
	if err != nil {
		return err
	}
	if err := st.SetDraft(id, string(text)); err != nil {
		return err
	}
	contrib, err := st.FinalizeContribution(id)
	if err != nil {
		return err
	}
	fmt.Printf("added lines %d-%d to %s\n", contrib.StartLine, contrib.EndLine, c.Label())
	return nil
}

func firstAdmin(st *store.Store) (*store.User, error) {
	users, err := st.Users()
	if err != nil {
		return nil, err
	}
	var first *store.User
	for i := range users {
		if users[i].IsAdmin && (first == nil || users[i].ID < first.ID) {
			first = &users[i]
		}
	}
	if first == nil {
		return nil, errors.New("there is no admin yet")
	}
	return first, nil
}

// charter prints or replaces a workspace's charter. A replacement is saved as the next revision,
// exactly as the web editor saves one, recorded under -as (default: the first admin).
func charter(args []string) error {
	fs := flag.NewFlagSet("charter", flag.ExitOnError)
	db := dbFlag(fs)
	as := fs.String("as", "", "username recorded as the author (default: the first admin)")
	fs.Parse(args)
	if fs.NArg() != 2 || (fs.Arg(0) != "get" && fs.Arg(0) != "set") {
		return errors.New("usage: autobot charter [-db FILE] [-as USERNAME] get|set OWNER/REPO")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ws, err := st.Workspace(fs.Arg(1))
	if errors.Is(err, store.ErrNotFound) {
		all, _ := st.Workspaces(&store.User{IsAdmin: true})
		var names []string
		for _, w := range all {
			names = append(names, w.Name)
		}
		return fmt.Errorf("no workspace %s; there are: %s", fs.Arg(1), strings.Join(names, ", "))
	}
	if err != nil {
		return err
	}
	cur, err := st.Charter(ws.ID, 0)
	if err != nil {
		return err
	}
	if fs.Arg(0) == "get" {
		fmt.Print(cur.Body)
		fmt.Fprintf(os.Stderr, "(revision %d, saved by %s)\n", cur.Rev, cur.Author)
		return nil
	}

	var author *store.User
	if *as != "" {
		if author, err = st.UserByUsername(*as); err != nil {
			return fmt.Errorf("user %q: %w", *as, err)
		}
	} else if author, err = firstAdmin(st); err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(os.Stdin, store.MaxCharterBytes+1))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(body)) == "" {
		return errors.New("the new charter on stdin is empty")
	}
	rev, err := st.SaveCharter(ws.ID, cur.Rev, string(body), author)
	if err != nil {
		return err
	}
	if rev == cur.Rev {
		fmt.Printf("%s charter unchanged (revision %d)\n", ws.Name, rev)
	} else {
		fmt.Printf("saved revision %d of the %s charter, recorded as %s\n", rev, ws.Name, author.Username)
	}
	return nil
}

func stopRunCmd(args []string) error {
	fs := flag.NewFlagSet("stop-run", flag.ExitOnError)
	db := dbFlag(fs)
	by := fs.String("by", "admin", "actor recorded on stopped_by")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("usage: autobot stop-run [-db FILE] [-by NAME] RUN_ID [RUN_ID...]")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, raw := range fs.Args() {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("invalid run id %q", raw)
		}
		stopped, _, err := st.StopWorkflowRun(id, *by)
		if err != nil {
			return fmt.Errorf("run %d: %w", id, err)
		}
		if stopped {
			fmt.Printf("stopped run %d\n", id)
		} else {
			fmt.Printf("run %d unchanged (already ended)\n", id)
		}
	}
	return nil
}

// inferenceCmd approves or lists pending inference donation requests through the exact same
// validated store path as the web admin UI.
func inferenceCmd(args []string) error {
	fs := flag.NewFlagSet("inference", flag.ExitOnError)
	db := dbFlag(fs)
	keyFile := fs.String("key", "", "file holding the hex key (optional for tunnel requests)")
	maxConc := fs.Int("max", 0, "optional concurrency ceiling override (0 = keep donor's cap)")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("usage: autobot inference [-db FILE] [-key FILE] [-max N] approve ID | list")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	if *keyFile != "" {
		key, err := loadKey(*keyFile, *db)
		if err != nil {
			return err
		}
		if err := st.UseKey(key); err != nil {
			return err
		}
	}
	switch fs.Arg(0) {
	case "list":
		reqs, err := st.PendingInferenceRequests(nil, true)
		if err != nil {
			return err
		}
		for _, r := range reqs {
			fmt.Printf("#%d  mode=%s  donor=@%s  name=%q  models=%q  max=%d  ws=%v\n",
				r.ID, r.Mode, r.DonorDiscord, r.Name, r.Models, r.MaxConcurrent, r.WorkspaceIDs)
		}
		return nil
	case "approve":
		if fs.NArg() != 2 {
			return errors.New("usage: autobot inference [-db FILE] [-key FILE] [-max N] approve ID")
		}
		id, err := strconv.ParseInt(strings.TrimSpace(fs.Arg(1)), 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("invalid inference request id %q", fs.Arg(1))
		}
		admin, err := firstAdmin(st)
		if err != nil {
			return err
		}
		reqs, err := st.PendingInferenceRequests(nil, true)
		if err != nil {
			return err
		}
		var target *store.InferenceRequest
		for i := range reqs {
			if reqs[i].ID == id {
				target = &reqs[i]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("pending inference request #%d not found", id)
		}
		prov, err := st.ApproveInferenceRequest(id, admin, target.WorkspaceIDs, *maxConc)
		if err != nil {
			return err
		}
		fmt.Printf("approved inference request #%d -> provider #%d %q (max_concurrent=%d, tunnel=%v)\n",
			id, prov.ID, prov.Name, prov.MaxConcurrent, prov.IsTunnel)
		return nil
	default:
		return fmt.Errorf("unknown inference subcommand %q (want list or approve)", fs.Arg(0))
	}
}

// poolModelCmd updates live workflows across all workspaces so any pinned ModelRef for modelName
// (Provider > 0) becomes pooled (Provider = 0), validated and saved via workflow.Check + SaveWorkflow.
func poolModelCmd(args []string) error {
	fs := flag.NewFlagSet("pool-model", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: autobot pool-model [-db FILE] MODEL")
	}
	modelName := strings.TrimSpace(fs.Arg(0))
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}
	kinds := []string{workflow.PR, workflow.Issue, workflow.Discord, workflow.Testing}
	for _, ws := range wss {
		for _, k := range kinds {
			wf, err := st.Workflow(ws.ID, k)
			if err != nil || !wf.Live {
				continue
			}
			var g workflow.Graph
			if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
				return fmt.Errorf("%s/%s: unmarshal: %w", ws.Name, k, err)
			}
			changed := false
			if g.Defaults.Agent.Model == modelName && g.Defaults.Agent.Provider > 0 {
				g.Defaults.Agent.Provider = 0
				changed = true
			}
			if g.Defaults.Decision.Model == modelName && g.Defaults.Decision.Provider > 0 {
				g.Defaults.Decision.Provider = 0
				changed = true
			}
			if g.Defaults.Super.Model == modelName && g.Defaults.Super.Provider > 0 {
				g.Defaults.Super.Provider = 0
				changed = true
			}
			for i := range g.Nodes {
				if len(g.Nodes[i].Settings) == 0 {
					continue
				}
				var m map[string]any
				if err := json.Unmarshal(g.Nodes[i].Settings, &m); err != nil {
					continue
				}
				if rawM, ok := m["model"].(map[string]any); ok {
					if mn, _ := rawM["model"].(string); mn == modelName {
						if pv, _ := rawM["provider"].(float64); pv > 0 {
							delete(rawM, "provider")
							m["model"] = rawM
							if b, err := json.Marshal(m); err == nil {
								g.Nodes[i].Settings = b
								changed = true
							}
						}
					}
				}
			}
			if !changed {
				continue
			}
			if err := g.Check(k); err != nil {
				return fmt.Errorf("%s/%s: check failed: %w", ws.Name, k, err)
			}
			out, err := json.Marshal(g)
			if err != nil {
				return err
			}
			newVer, err := st.SaveWorkflow(ws.ID, k, wf.Version, string(out), admin)
			if err != nil {
				return fmt.Errorf("%s/%s: save failed: %w", ws.Name, k, err)
			}
			fmt.Printf("pooled %s on %s (%s): v%d -> v%d\n", modelName, ws.Name, k, wf.Version, newVer)
		}
	}
	return nil
}

// resumeRunsCmd resumes one or more failed/stopped non-dry workflow runs from their exact point
// of failure (preserving completed steps such as finished Frontier reviews and already-posted
// comments, and resetting only failed/stopped/running steps plus their downstream skipped nodes).
func resumeRunsCmd(args []string) error {
	fs := flag.NewFlagSet("resume-runs", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("usage: autobot resume-runs [-db FILE] RUN_ID [RUN_ID...]")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, raw := range fs.Args() {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("invalid run ID %q", raw)
		}
		run, err := st.WorkflowRun(id)
		if err != nil {
			return fmt.Errorf("run %d: %w", id, err)
		}
		if run.DryRun || (run.Status != "failed" && run.Status != "stopped") {
			fmt.Printf("skip run %d (item #%d): status=%s dry_run=%v\n", run.ID, run.Item, run.Status, run.DryRun)
			continue
		}
		steps, err := st.WorkflowSteps(run.ID)
		if err != nil {
			return fmt.Errorf("run %d steps: %w", id, err)
		}
		var g workflow.Graph
		_ = json.Unmarshal([]byte(run.Graph), &g)
		resetSet := map[string]bool{}
		for nid, stp := range steps {
			if stp.Status == "failed" || stp.Status == "stopped" || stp.Status == "running" {
				resetSet[nid] = true
				for rid := range g.ReachableFrom(nid) {
					if rid != nid && steps[rid].Status == "skipped" {
						resetSet[rid] = true
					}
				}
			}
		}
		var resetNodes []string
		for nid := range resetSet {
			resetNodes = append(resetNodes, nid)
		}
		updatedGraph := ""
		if wf, err := st.Workflow(run.WorkspaceID, run.Kind); err == nil && wf != nil && wf.Live {
			var liveG workflow.Graph
			if json.Unmarshal([]byte(wf.Graph), &liveG) == nil {
				liveNodes := make(map[string]workflow.Node, len(liveG.Nodes))
				for _, ln := range liveG.Nodes {
					liveNodes[ln.ID] = ln
				}
				changed := false
				if g.Defaults != liveG.Defaults {
					g.Defaults = liveG.Defaults
					changed = true
				}
				for i, n := range g.Nodes {
					if !resetSet[n.ID] && steps[n.ID].Status != "pending" {
						continue
					}
					if ln, ok := liveNodes[n.ID]; ok && ln.Type == n.Type {
						if string(ln.Settings) != string(n.Settings) || ln.Name != n.Name {
							g.Nodes[i].Settings = ln.Settings
							g.Nodes[i].Name = ln.Name
							changed = true
						}
					}
				}
				if changed {
					if b, merr := json.Marshal(g); merr == nil {
						updatedGraph = string(b)
					}
				}
			}
		}
		resumed, err := st.ResumeFailedRunWithGraph(run.ID, resetNodes, updatedGraph)
		if err != nil {
			return fmt.Errorf("resume run %d: %w", id, err)
		}
		fmt.Printf("resumed run %d (ws=%d #%d): ok=%v reset=%d steps\n", run.ID, run.WorkspaceID, run.Item, resumed, len(resetNodes))
	}
	return nil
}

// switchModelCmd migrates OLD_MODEL -> NEW_MODEL across selected providers (preserving context_window)
// and all live workflows (archiving snapshots and validating each graph via workflow.Graph.Check).
func switchModelCmd(args []string) error {
	fs := flag.NewFlagSet("switch-model", flag.ExitOnError)
	db := dbFlag(fs)
	provFlag := fs.String("providers", "", "comma-separated provider IDs to update OLD_MODEL -> NEW_MODEL (empty = skip provider update)")
	fs.Parse(args)
	if fs.NArg() != 2 {
		return errors.New("usage: autobot switch-model [-db FILE] [-providers IDs] OLD_MODEL NEW_MODEL")
	}
	oldModel := strings.TrimSpace(fs.Arg(0))
	newModel := strings.TrimSpace(fs.Arg(1))
	if oldModel == "" || newModel == "" || oldModel == newModel {
		return errors.New("OLD_MODEL and NEW_MODEL must be distinct non-empty model IDs")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*provFlag) != "" {
		allMods, merr := st.AllProviderModelsMap()
		if merr != nil {
			return fmt.Errorf("AllProviderModelsMap: %w", merr)
		}
		for _, tok := range strings.Split(*provFlag, ",") {
			pid, perr := strconv.ParseInt(strings.TrimSpace(tok), 10, 64)
			if perr != nil || pid <= 0 {
				return fmt.Errorf("invalid provider ID %q", tok)
			}
			cur := allMods[pid]
			oldWin := st.ModelWindow(pid, oldModel)
			next := make([]string, 0, len(cur))
			replaced := false
			hasNew := false
			for _, m := range cur {
				if m == newModel {
					hasNew = true
				}
				if m == oldModel {
					replaced = true
					continue
				}
				next = append(next, m)
			}
			if !hasNew {
				next = append(next, newModel)
			}
			if err := st.SetProviderModels(pid, next); err != nil {
				return fmt.Errorf("provider %d SetProviderModels: %w", pid, err)
			}
			if oldWin > 0 && st.ModelWindow(pid, newModel) == 0 {
				_ = st.SetModelWindows(pid, map[string]int{newModel: oldWin})
			}
			fmt.Printf("provider %d models updated (replaced=%v): %v (ctx=%d)\n", pid, replaced, next, oldWin)
		}
	}

	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}
	kinds := []string{workflow.PR, workflow.Issue, workflow.Discord, workflow.Testing}
	for _, ws := range wss {
		for _, k := range kinds {
			wf, err := st.Workflow(ws.ID, k)
			if err != nil || !wf.Live || wf.Graph == "" {
				continue
			}
			var g workflow.Graph
			if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
				return fmt.Errorf("%s/%s: unmarshal: %w", ws.Name, k, err)
			}
			changed := false
			if g.Defaults.Agent.Model == oldModel {
				g.Defaults.Agent.Model = newModel
				changed = true
			}
			if g.Defaults.Decision.Model == oldModel {
				g.Defaults.Decision.Model = newModel
				changed = true
			}
			if g.Defaults.Super.Model == oldModel {
				g.Defaults.Super.Model = newModel
				changed = true
			}
			for i := range g.Nodes {
				if len(g.Nodes[i].Settings) == 0 {
					continue
				}
				var m map[string]any
				if err := json.Unmarshal(g.Nodes[i].Settings, &m); err != nil {
					continue
				}
				if rawM, ok := m["model"].(map[string]any); ok {
					if mn, _ := rawM["model"].(string); mn == oldModel {
						rawM["model"] = newModel
						m["model"] = rawM
						if b, err := json.Marshal(m); err == nil {
							g.Nodes[i].Settings = b
							changed = true
						}
					}
				}
			}
			if !changed {
				continue
			}
			if err := g.Check(k); err != nil {
				return fmt.Errorf("%s/%s: check failed: %w", ws.Name, k, err)
			}
			_, _ = st.SaveWorkflowSnapshot(ws.ID, k, fmt.Sprintf("archive: %s v%d (pre-%s)", k, wf.Version, newModel), fmt.Sprintf("Archived before switching %s -> %s", oldModel, newModel), wf.Graph, wf.Version, admin)
			out, err := json.Marshal(g)
			if err != nil {
				return err
			}
			newVer, err := st.SaveWorkflow(ws.ID, k, wf.Version, string(out), admin)
			if err != nil {
				return fmt.Errorf("%s/%s: save failed: %w", ws.Name, k, err)
			}
			fmt.Printf("switched %s -> %s on %s (%s): v%d -> v%d\n", oldModel, newModel, ws.Name, k, wf.Version, newVer)
		}
	}
	return nil
}

// wireOwnerDecisionCmd adds a visible Owner Decision trigger block (pr_owner_decision) linked to
// the same entry target as pr_activity on every live PR workflow that does not already have one,
// validated and saved through workflow.Check + SaveWorkflow.
func wireOwnerDecisionCmd(args []string) error {
	fs := flag.NewFlagSet("wire-owner-decision", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}
	for _, ws := range wss {
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}
		already := false
		actID := ""
		for _, n := range g.Nodes {
			if n.Type == workflow.PROwnerDecision {
				already = true
				break
			}
			if n.Type == "pr_activity" && actID == "" {
				actID = n.ID
			}
		}
		if already || actID == "" {
			continue
		}
		targetID := ""
		for _, l := range g.Links {
			if l.From == actID && (l.Out == "" || l.Out == "out") {
				targetID = l.To
				break
			}
		}
		if targetID == "" {
			continue
		}
		nodeID := "prownerdec01"
		settingsBytes, _ := json.Marshal(workflow.EventSettings{})
		g.Nodes = append(g.Nodes, workflow.Node{
			ID:       nodeID,
			Type:     workflow.PROwnerDecision,
			Name:     "Owner Decision",
			X:        -1563,
			Y:        520,
			Settings: settingsBytes,
		})
		g.Links = append(g.Links, workflow.Link{From: nodeID, Out: "out", To: targetID, In: "in"})
		if err := g.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: check failed: %w", ws.Name, err)
		}
		out, err := json.Marshal(g)
		if err != nil {
			return err
		}
		newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		fmt.Printf("wired Owner Decision on %s (pr -> %s): v%d -> v%d\n", ws.Name, targetID, wf.Version, newVer)
	}
	return nil
}

// revertOverviewSectionCmd cleanly reverts the `## Overview` and `<details>Overview</details>`
// additions from live PR review/summary canvas blocks so GitHub comments stay strictly
// Walkthrough / Merge Risk / Pre-merge checks (while Merge-Ready Overview is distilled on-demand
// exclusively for Ready-to-Merge PRs on /merge-ready).
func revertOverviewSectionCmd(args []string) error {
	fs := flag.NewFlagSet("revert-overview-section", flag.ExitOnError)
	db := dbFlag(fs)
	fs.Parse(args)
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}
	const reviewOverviewBlock = "## Overview\n<2-4 plain-English sentences (optionally followed by 2-3 high-level bullets) restating what the latest version of this patch does overall against `main` in its current final form — written so a maintainer can understand the whole PR without reading earlier commits or review rounds. Keep internal symbol names and file:line details in `## Walkthrough`.>\n\n## Merge Risk"
	const reReviewOverviewBlock = "## Overview\n<2-4 plain-English sentences (optionally followed by 2-3 high-level bullets) restating what the ENTIRE latest version of this patch does overall against `main` in its current final form — do NOT recount review-round history; write so a maintainer can understand the whole PR fresh without reading earlier rounds. Keep internal symbol names and file:line details in `## Walkthrough`.>\n\n## Merge Risk"
	const summaryOverviewBlock = "<details>\n<summary><strong>Overview</strong></summary>\n\n<copy the plain-English overview from ## Overview describing what the latest version of the patch does overall in its current final form (if ## Overview is absent, write 2-4 plain-English sentences restating what the final patch does overall against main without review-round history)>\n\n</details>\n\n<details>\n<summary><strong>Walkthrough</strong></summary>"

	for _, ws := range wss {
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}
		changedNodes := 0
		for i := range g.Nodes {
			n := &g.Nodes[i]
			if (n.Type != workflow.Agent && n.Type != workflow.ExternalReview) || len(n.Settings) == 0 {
				continue
			}
			var m map[string]any
			if json.Unmarshal(n.Settings, &m) != nil {
				continue
			}
			instr, _ := m["instruction"].(string)
			goal, _ := m["goal"].(string)
			updated := false

			if strings.Contains(instr, summaryOverviewBlock) {
				instr = strings.Replace(instr, "the 4 `<details>` blocks below (`Overview`, `Walkthrough`, `Merge Risk`, `Pre-merge checks`). STOP immediately after the fourth `</details>`.", "the 3 `<details>` blocks below (`Walkthrough`, `Merge Risk`, `Pre-merge checks`). STOP immediately after the third `</details>`.", 1)
				instr = strings.Replace(instr, summaryOverviewBlock, "<details>\n<summary><strong>Walkthrough</strong></summary>", 1)
				if strings.Contains(goal, "the 4 collapsible blocks (Overview, Walkthrough, Merge Risk, Pre-merge checks)") {
					goal = strings.Replace(goal, "the 4 collapsible blocks (Overview, Walkthrough, Merge Risk, Pre-merge checks)", "the 3 collapsible blocks (Walkthrough, Merge Risk, Pre-merge checks)", 1)
					m["goal"] = goal
				}
				m["instruction"] = instr
				updated = true
			}
			if strings.Contains(instr, reviewOverviewBlock) {
				instr = strings.Replace(instr, reviewOverviewBlock, "## Merge Risk", 1)
				m["instruction"] = instr
				updated = true
			}
			if strings.Contains(instr, reReviewOverviewBlock) {
				instr = strings.Replace(instr, reReviewOverviewBlock, "## Merge Risk", 1)
				m["instruction"] = instr
				updated = true
			}
			if updated {
				if b, merr := json.Marshal(m); merr == nil {
					n.Settings = b
					changedNodes++
				}
			}
		}
		if changedNodes == 0 {
			continue
		}
		if err := g.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: check failed: %w", ws.Name, err)
		}
		out, err := json.Marshal(g)
		if err != nil {
			return err
		}
		newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		fmt.Printf("reverted Overview section on %s (%d nodes): v%d -> v%d\n", ws.Name, changedNodes, wf.Version, newVer)
	}
	return nil
}

// syncTestingWorkflowsCmd deploys the streamlined direct Test Engineer Testing canvas (any_machine: true)
// and tightens/wires the critical-only Decision to Test -> Test Recommendation -> Publish Test Recommendation
// chain (merge-ready drawer only, zero GitHub comment noise) on every workspace with a live PR canvas.
func syncTestingWorkflowsCmd(args []string) error {
	fs := flag.NewFlagSet("sync-testing-workflows", flag.ContinueOnError)
	dbPath := fs.String("db", "autobot.db", "SQLite database file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}

	const decQuestion = "Does this Ready-to-Merge PR carry a CRITICAL, unverified runtime/hardware breakage risk that is genuinely likely to break in production and cannot be ruled out by existing PR/CI tests?"
	const decContext = `STRICT DEFAULT: Answer 'no' for ~85-90% of PRs. Recommend hardware testing ONLY for CRITICAL items that are genuinely likely to break in production.

ALWAYS answer 'no' when ANY of the following holds:
- The PR verdict is Changes Requested or Close (fix code blockers first — never recommend hardware tests before code review passes).
- The diff is docs, comments, tests, CI/build scripts, tooling, formatting, logging, or small isolated refactors.
- The author or CI ALREADY ran tests covering the modified runtime path.
- The only concern is a speculative micro-edge-case (e.g. contrived subnormal floats like 1e-45, unreachable inputs, or theoretical issues unlikely in real workloads).
- The PR is low-risk or easily verified by code inspection alone.

Answer 'yes' ONLY when ALL of the following hold:
1. The PR verdict is Ready to Merge.
2. It modifies critical execution paths likely to fail on real hardware (CUDA/GPU kernels, numerical correctness/quantization, memory/VMM/KV-cache lifetime, captured CUDA graph replay, ABI/core-format backward compatibility, multi-rank/RoCE synchronization, deadlocks/hangs, or hot-path regressions).
3. A concrete, high-impact breakage scenario remains UNVERIFIED by PR/CI tests and can be falsified by targeted testing on hardware.

Available Hardware:
{machines}

Discovery Summary:
{explore.summary}

Verified Final Review:
{input.report}

PR Description:
{pr:body}`

	const recInstruction = `Write a concise, executive-scannable **Critical Test Recommendation** report for PR #{pr:number} ({pr:title}) grounded strictly in unverified critical breakage risks.

Rules:
- Recommend ONLY critical items genuinely likely to break in production that are NOT already proven in PR comments, PR description, or CI.
- Omit speculative micro-edge-cases and routine checks.
- Keep the report crisp (~120-200 words) using ONLY these sections:

**Summary:** <1 crisp sentence naming the critical breakage risk and the exact targeted test to run>

**What to cover (critical breakage risks)**
- 1-2 concrete, high-impact breakage hypotheses (what is likely to fail in production and the minimal test that confirms or rules it out)

**Estimated time**
- Realistic wall-clock estimate (e.g. ~5-10 min)

**Hardware required**
- Exact suitable machine(s) from Available Hardware below (or target GPU class if none is attached yet)

**Expected benefit**
- 1 sentence on the specific production failure prevented beyond existing PR/CI checks.

Available Hardware:
{machines}

Verified Final Review:
{input.report}

PR Description:
{pr:body}

Case File:
{case}`
	const recGoal = "A crisp critical-only test recommendation report starting with **Summary:** followed by what to cover, estimated time, hardware required, and expected benefit."

	mustMarshal := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return b
	}

	for _, ws := range wss {
		prWF, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !prWF.Live || prWF.Graph == "" {
			continue
		}
		var prG workflow.Graph
		if err := json.Unmarshal([]byte(prWF.Graph), &prG); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}

		// 1. Deploy streamlined direct Test Engineer Testing canvas (archiving any existing Testing canvas first).
		if existingTest, terr := st.Workflow(ws.ID, workflow.Testing); terr == nil && existingTest.Graph != "" {
			_, _ = st.SaveWorkflowSnapshot(ws.ID, workflow.Testing, fmt.Sprintf("archive: testing v%d (pre-direct-test-engineer)", existingTest.Version), "Archived prior Testing workflow before switching to direct Test Engineer (any_machine) flow.", existingTest.Graph, existingTest.Version, admin)
		}
		var testG workflow.Graph
		if err := json.Unmarshal([]byte(workflow.StarterGraph(workflow.Testing, ws.Name, "")), &testG); err != nil {
			return fmt.Errorf("%s/testing: starter unmarshal: %w", ws.Name, err)
		}
		testG.Defaults = prG.Defaults
		for i := range testG.Nodes {
			switch testG.Nodes[i].Type {
			case workflow.MergeQueue:
				var mq workflow.MergeQueueSettings
				_ = json.Unmarshal(testG.Nodes[i].Settings, &mq)
				mq.Trial = false
				testG.Nodes[i].Settings = mustMarshal(mq)
			case workflow.Post:
				var ps workflow.PostSettings
				_ = json.Unmarshal(testG.Nodes[i].Settings, &ps)
				ps.Trial = false
				testG.Nodes[i].Settings = mustMarshal(ps)
			}
		}
		if err := testG.Check(workflow.Testing); err != nil {
			return fmt.Errorf("%s/testing: check failed: %w", ws.Name, err)
		}
		testOut, err := json.Marshal(testG)
		if err != nil {
			return err
		}
		curTestVer := 0
		if curTest, cerr := st.Workflow(ws.ID, workflow.Testing); cerr == nil {
			curTestVer = curTest.Version
		}
		newTestVer, err := st.SaveWorkflow(ws.ID, workflow.Testing, curTestVer, string(testOut), admin)
		if err != nil {
			return fmt.Errorf("%s/testing: save failed: %w", ws.Name, err)
		}
		if err := st.SetWorkflowLive(ws.ID, workflow.Testing, true, admin); err != nil {
			return fmt.Errorf("%s/testing: set live failed: %w", ws.Name, err)
		}
		fmt.Printf("synced live Testing canvas on %s: v%d -> v%d (direct Test Engineer, any_machine=true)\n", ws.Name, curTestVer, newTestVer)

		// 2. Archive PR canvas, tighten/wire critical-only Decision to Test -> Test Recommendation -> Publish Test Recommendation (merge-ready drawer only).
		_, _ = st.SaveWorkflowSnapshot(ws.ID, workflow.PR, fmt.Sprintf("archive: pr v%d (pre-critical-test-rec)", prWF.Version), "Archived prior PR workflow before tightening critical-only Test Recommendation gate.", prWF.Graph, prWF.Version, admin)

		// Find Gather Final Review junction node.
		gatherID := ""
		for _, n := range prG.Nodes {
			if n.ID == "prverifyjnc1" || (n.Type == workflow.Junction && strings.Contains(strings.ToLower(n.Name), "final review")) {
				gatherID = n.ID
				break
			}
		}
		if gatherID == "" {
			fmt.Printf("skipping PR Test Recommendation wiring on %s: no Gather Final Review junction found\n", ws.Name)
			continue
		}

		decSettings := mustMarshal(workflow.DecisionSettings{
			Question: decQuestion,
			Context:  decContext,
			Choices: []workflow.Choice{
				{Name: "yes", Description: "CRITICAL breakage risk only: PR is Ready to Merge, touches a high-risk runtime/kernel/memory/compatibility path, and has a concrete likely-to-break failure mode not covered by PR/CI tests."},
				{Name: "no", Description: "Default: no critical unverified breakage risk warrants scarce hardware testing (PR is not Ready to Merge, already tested by author/CI, low-risk/code-only/docs, or only speculative/minor edge cases)."},
			},
			Output:   "decision",
			OutputTo: "decision_to_test",
		})
		recSettings := mustMarshal(workflow.AgentSettings{
			Persona:     "custom",
			Instruction: recInstruction,
			Goal:        recGoal,
			NoTools:     true,
			MaxTurns:    8,
			MaxMinutes:  5,
			OutputTo:    "test_recommendation",
			Rerun:       "fresh",
		})
		mqRecSettings := mustMarshal(workflow.MergeQueueSettings{
			ReviewReport:       "",
			TestRecommendation: "{input.report}",
			Trial:              false,
		})

		upsertNode := func(node workflow.Node) {
			for i := range prG.Nodes {
				if prG.Nodes[i].ID == node.ID {
					prG.Nodes[i].Name = node.Name
					prG.Nodes[i].Settings = node.Settings
					return
				}
			}
			prG.Nodes = append(prG.Nodes, node)
		}
		upsertNode(workflow.Node{ID: "f3y7ta1tjeru", Type: workflow.Decision, Name: "Decision to Test", X: 3642, Y: -410, Settings: decSettings})
		upsertNode(workflow.Node{ID: "uczq2ucuz8l6", Type: workflow.Agent, Name: "Test Recommendation", X: 4017, Y: -410, Settings: recSettings})
		upsertNode(workflow.Node{ID: "mqtestrec001", Type: workflow.MergeQueue, Name: "Publish Test Recommendation", X: 4400, Y: -410, Settings: mqRecSettings})

		// Remove noisy optional GitHub comment post node (posttestrec1) so recommendations live cleanly in the /merge-ready drawer.
		keptNodes := make([]workflow.Node, 0, len(prG.Nodes))
		for _, n := range prG.Nodes {
			if n.ID == "posttestrec1" {
				continue
			}
			keptNodes = append(keptNodes, n)
		}
		prG.Nodes = keptNodes

		keptLinks := make([]workflow.Link, 0, len(prG.Links))
		for _, l := range prG.Links {
			if l.From == "posttestrec1" || l.To == "posttestrec1" {
				continue
			}
			keptLinks = append(keptLinks, l)
		}
		prG.Links = keptLinks

		ensureLink := func(from, out, to, in string) {
			for _, l := range prG.Links {
				if l.From == from && l.Out == out && l.To == to && l.In == in {
					return
				}
			}
			prG.Links = append(prG.Links, workflow.Link{From: from, Out: out, To: to, In: in})
		}
		ensureLink(gatherID, "out", "f3y7ta1tjeru", "in")
		ensureLink("f3y7ta1tjeru", "yes", "uczq2ucuz8l6", "in")
		ensureLink("uczq2ucuz8l6", "out", "mqtestrec001", "in")

		if err := prG.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: check failed: %w", ws.Name, err)
		}
		if err := prG.CheckNodeTemplates(workflow.PR, "f3y7ta1tjeru", decQuestion, decContext); err != nil {
			return fmt.Errorf("%s/pr: decision template check failed: %w", ws.Name, err)
		}
		if err := prG.CheckNodeTemplates(workflow.PR, "uczq2ucuz8l6", recInstruction, recGoal); err != nil {
			return fmt.Errorf("%s/pr: rec template check failed: %w", ws.Name, err)
		}
		prOut, err := json.Marshal(prG)
		if err != nil {
			return err
		}
		newPRVer, err := st.SaveWorkflow(ws.ID, workflow.PR, prWF.Version, string(prOut), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		fmt.Printf("synced critical-only Test Recommendation on %s/pr: v%d -> v%d\n", ws.Name, prWF.Version, newPRVer)
	}
	return nil
}

// wireCIApprovalGateCmd adds a canvas-first Condition ("Touches CI / .github", files=".github/*")
// and Human Approval ("Approve CI / Workflow Edit", 168h) gate between Gather Final Review
// (prverifyjnc1) and Merge Queue (prmergeq0001) on live PR canvases, archiving the prior version
// in the Workflow Library first. With -route-backlog, also queues cloned runs starting at the new
// gate for already-reviewed fresh Ready-To-Merge PRs that touch .github/* so they immediately land
// in Decisions Needed without re-running LLM reviews.
func wireCIApprovalGateCmd(args []string) error {
	fs := flag.NewFlagSet("wire-ci-approval-gate", flag.ExitOnError)
	db := dbFlag(fs)
	keyFile := fs.String("key", "", "file holding the hex key for unsealing provider API keys (default: DB.key)")
	routeBacklog := fs.Bool("route-backlog", false, "also route already-reviewed fresh Ready-To-Merge PRs touching .github/* into Decisions Needed")
	refreshPending := fs.Bool("refresh-pending", false, "update pending Approve CI / Workflow Edit cards with plain-English CI summary and collapsible .github/* diff drawer")
	reclassifyPending := fs.Bool("reclassify-pending", false, "auto-approve pending Approve CI / Workflow Edit cards whose .github/* diff strictly classifies as benign_test_addition")
	fs.Parse(args)
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	if *refreshPending {
		if key, kerr := loadKey(*keyFile, *db); kerr == nil {
			_ = st.UseKey(key)
		} else {
			log.Printf("warning: could not load encryption key (%v); non-trivial CI diffs will use deterministic summary", kerr)
		}
		if trusted, terr := st.TrustedHosts(); terr == nil {
			netguard.SetTrusted(trusted)
		}
	}
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}
	const (
		condID = "prcigatcond1"
		apprID = "prcigatappr1"
		jncID  = "prverifyjnc1"
		mqID   = "prmergeq0001"
	)
	condSettings, _ := json.Marshal(workflow.ConditionSettings{
		Match: "all",
		Files: ".github/*",
		TagRules: []workflow.TagRule{
			{Tag: "pr:github_change_kind", Op: "not_equals", Value: "benign_test_addition"},
		},
	})
	apprReq := "{pr:github_summary}\n\n---details---\n```diff\n{pr:github_diff}\n```\n\n[[input.report|Full Review Report]] · [[case|Case File]]"
	apprQ := "Approve this PR's `.github/*` workflow/CI changes to enter Merge Queue & CI approval?"
	apprSettings, _ := json.Marshal(workflow.ApprovalSettings{
		Request:  apprReq,
		Question: apprQ,
		Hours:    168,
	})

	wsIDs := make([]int64, 0, len(wss))
	liveGraph := map[int64]string{}
	for _, ws := range wss {
		wsIDs = append(wsIDs, ws.ID)
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}
		condIdx, apprIdx := -1, -1
		hasJnc, hasMQ := false, false
		for i := range g.Nodes {
			switch g.Nodes[i].ID {
			case condID:
				condIdx = i
			case apprID:
				apprIdx = i
			case jncID:
				hasJnc = true
			case mqID:
				hasMQ = true
			}
		}
		if condIdx >= 0 {
			needCondUpgrade := !strings.Contains(string(g.Nodes[condIdx].Settings), "pr:github_change_kind")
			needApprUpgrade := apprIdx >= 0 && !strings.Contains(string(g.Nodes[apprIdx].Settings), "{pr:github_summary}")
			if needCondUpgrade || needApprUpgrade {
				snap, err := st.SaveWorkflowSnapshot(ws.ID, workflow.PR, fmt.Sprintf("Pre-CI-Gate-Upgrade v%d", wf.Version),
					"Backup before upgrading .github/* CI gate condition (skip benign pure test additions) and/or approval card", wf.Graph, wf.Version, admin)
				if err != nil {
					return fmt.Errorf("%s/pr: archive snapshot: %w", ws.Name, err)
				}
				if needCondUpgrade {
					g.Nodes[condIdx].Settings = condSettings
				}
				if needApprUpgrade {
					g.Nodes[apprIdx].Settings = apprSettings
				}
				if err := g.Check(workflow.PR); err != nil {
					return fmt.Errorf("%s/pr: graph check failed: %w", ws.Name, err)
				}
				if err := g.CheckNodeTemplates(workflow.PR, apprID, apprReq, apprQ); err != nil {
					return fmt.Errorf("%s/pr: approval template check failed: %w", ws.Name, err)
				}
				out, err := json.Marshal(g)
				if err != nil {
					return err
				}
				newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
				if err != nil {
					return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
				}
				liveGraph[ws.ID] = string(out)
				fmt.Printf("upgraded CI gate on %s/pr: archived snapshot #%d, v%d -> v%d\n", ws.Name, snap.ID, wf.Version, newVer)
				continue
			}
			liveGraph[ws.ID] = wf.Graph
			fmt.Printf("%s/pr: already wired (%s present at v%d)\n", ws.Name, condID, wf.Version)
			continue
		}
		if !hasJnc || !hasMQ {
			fmt.Printf("%s/pr: skipped (missing %s or %s)\n", ws.Name, jncID, mqID)
			continue
		}
		// Archive current live graph in Workflow Library before mutating.
		snap, err := st.SaveWorkflowSnapshot(ws.ID, workflow.PR, fmt.Sprintf("Pre-CI-Gate v%d", wf.Version),
			"Backup before wiring .github/* CI approval gate before Merge Queue", wf.Graph, wf.Version, admin)
		if err != nil {
			return fmt.Errorf("%s/pr: archive snapshot: %w", ws.Name, err)
		}
		for i := range g.Nodes {
			if g.Nodes[i].ID == mqID {
				g.Nodes[i].X = 4360
				g.Nodes[i].Y = -140
			}
		}
		g.Nodes = append(g.Nodes,
			workflow.Node{ID: condID, Type: workflow.Condition, Name: "Touches CI / .github", X: 3640, Y: -140, Settings: condSettings},
			workflow.Node{ID: apprID, Type: workflow.Approval, Name: "Approve CI / Workflow Edit", X: 4000, Y: -40, Settings: apprSettings},
		)
		var keptLinks []workflow.Link
		for _, lk := range g.Links {
			if lk.From == jncID && lk.To == mqID {
				continue
			}
			keptLinks = append(keptLinks, lk)
		}
		keptLinks = append(keptLinks,
			workflow.Link{From: jncID, Out: "out", To: condID, In: "in"},
			workflow.Link{From: condID, Out: "no", To: mqID, In: "in"},
			workflow.Link{From: condID, Out: "yes", To: apprID, In: "in"},
			workflow.Link{From: apprID, Out: "approved", To: mqID, In: "in"},
		)
		g.Links = keptLinks
		if err := g.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: graph check failed: %w", ws.Name, err)
		}
		if err := g.CheckNodeTemplates(workflow.PR, apprID, apprReq, apprQ); err != nil {
			return fmt.Errorf("%s/pr: approval template check failed: %w", ws.Name, err)
		}
		out, err := json.Marshal(g)
		if err != nil {
			return err
		}
		newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		liveGraph[ws.ID] = string(out)
		fmt.Printf("wired CI approval gate on %s/pr: archived snapshot #%d, v%d -> v%d\n", ws.Name, snap.ID, wf.Version, newVer)
	}

	if *refreshPending {
		pending, err := st.PendingApprovalsForWorkspaces(wsIDs)
		if err != nil {
			return err
		}
		type llmCfg struct {
			endpoint string
			apiKey   string
			model    string
		}
		wsLLM := map[int64]llmCfg{}
		resolveWSLLM := func(wsID int64) llmCfg {
			if cfg, ok := wsLLM[wsID]; ok {
				return cfg
			}
			var cfg llmCfg
			avail, err := st.AvailableModels(wsID)
			if err == nil {
				// Pick a fast, direct (non-tunnel) OpenAI-compatible provider lent to this workspace.
				// Prefer deepseek-4.1-flash / glm-5.3 / gemini over heavy models.
				bestScore := -1
				var chosen *store.AvailableModel
				for i := range avail {
					a := &avail[i]
					if a.IsTunnel || a.Kind != store.KindOpenAI {
						continue
					}
					low := strings.ToLower(a.Model)
					score := 1
					switch {
					case strings.Contains(low, "deepseek-4.1-flash"):
						score = 5
					case strings.Contains(low, "glm-5.3"):
						score = 4
					case strings.Contains(low, "flash"):
						score = 3
					case strings.Contains(low, "gemini"):
						score = 2
					}
					if score > bestScore {
						bestScore = score
						chosen = a
					}
				}
				if chosen != nil {
					if p, perr := st.Provider(chosen.ProviderID); perr == nil && p.Endpoint != "" {
						k, _ := st.ProviderKey(chosen.ProviderID)
						cfg = llmCfg{endpoint: p.Endpoint, apiKey: k, model: chosen.Model}
						fmt.Printf("workspace %d: using %s (%s) for non-trivial CI diff summaries\n", wsID, chosen.Model, p.Name)
					}
				}
			}
			wsLLM[wsID] = cfg
			return cfg
		}
		reposRoot := filepath.Join(filepath.Dir(*db), "repos")
		refreshed := 0
		for _, ap := range pending {
			if ap.NodeID != apprID {
				continue
			}
			it, err := st.MergeReadyPR(ap.WorkspaceID, ap.ItemNumber)
			if err != nil || it == nil {
				continue
			}
			if len(it.Files) == 0 {
				_ = st.EnrichMergeReadyItem(it)
			}
			var ghFiles []github.ChangedFile
			seenGH := map[string]bool{}
			for _, f := range it.Files {
				if strings.HasPrefix(f.Path, ".github/") && !seenGH[f.Path] {
					seenGH[f.Path] = true
					ghFiles = append(ghFiles, github.ChangedFile{
						Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions,
					})
				}
			}
			mirror := filepath.Join(reposRoot, fmt.Sprintf("%d.git", ap.WorkspaceID))
			baseRef := strings.TrimSpace(it.BaseRef)
			if baseRef == "" {
				baseRef = "main"
			}
			rawDiff := ""
			if it.HeadSHA != "" {
				for _, baseSpec := range []string{"refs/heads/" + baseRef, "refs/remotes/origin/" + baseRef, baseRef} {
					cmd := exec.Command("git", "-C", mirror, "diff", "--no-color", baseSpec+"..."+it.HeadSHA, "--", ".github/")
					if out, derr := cmd.Output(); derr == nil && len(out) > 0 {
						rawDiff = string(out)
						break
					}
				}
			}
			ghDiff := web.ExtractGitHubDiff(rawDiff, ghFiles, 6000)
			summary := ""
			mode := "deterministic"
			if web.IsBenignGitHubTestListDiff(ghDiff, ghFiles, it.Title) {
				summary = web.SummarizeGitHubDiff(ghDiff, ghFiles, it.Title)
			} else {
				cfg := resolveWSLLM(ap.WorkspaceID)
				ctxText := it.ExploreSummary
				if ctxText == "" {
					ctxText = it.ValueProp
				}
				if cfg.endpoint != "" {
					mode = "llm:" + cfg.model
				}
				summary = web.SummarizeGitHubDiffLLM(context.Background(), cfg.endpoint, cfg.apiKey, cfg.model, ghDiff, ghFiles, it.Title, ctxText)
			}
			newReq := summary + "\n\n---details---\n```diff\n" + ghDiff + "\n```"
			if err := st.UpdateApprovalRequest(ap.ApprovalID, newReq); err != nil {
				return fmt.Errorf("refresh approval #%d: %w", ap.ApprovalID, err)
			}
			refreshed++
			fmt.Printf("refreshed pending CI approval #%d (%s#%d, diff=%dB, mode=%s)\n", ap.ApprovalID, ap.WorkspaceName, ap.ItemNumber, len(ghDiff), mode)
		}
		fmt.Printf("refreshed %d pending CI approval card(s)\n", refreshed)
	}

	if *reclassifyPending {
		pending, err := st.PendingApprovalsForWorkspaces(wsIDs)
		if err != nil {
			return err
		}
		reposRoot := filepath.Join(filepath.Dir(*db), "repos")
		bypassed, kept := 0, 0
		for _, ap := range pending {
			if ap.NodeID != apprID {
				continue
			}
			it, err := st.MergeReadyPR(ap.WorkspaceID, ap.ItemNumber)
			if err != nil || it == nil {
				kept++
				continue
			}
			if len(it.Files) == 0 {
				_ = st.EnrichMergeReadyItem(it)
			}
			var ghFiles []github.ChangedFile
			seenGH := map[string]bool{}
			for _, f := range it.Files {
				if strings.HasPrefix(f.Path, ".github/") && !seenGH[f.Path] {
					seenGH[f.Path] = true
					ghFiles = append(ghFiles, github.ChangedFile{
						Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions,
					})
				}
			}
			mirror := filepath.Join(reposRoot, fmt.Sprintf("%d.git", ap.WorkspaceID))
			baseRef := strings.TrimSpace(it.BaseRef)
			if baseRef == "" {
				baseRef = "main"
			}
			rawDiff := ""
			if it.HeadSHA != "" {
				for _, baseSpec := range []string{"refs/heads/" + baseRef, "refs/remotes/origin/" + baseRef, baseRef} {
					cmd := exec.Command("git", "-C", mirror, "diff", "--no-color", baseSpec+"..."+it.HeadSHA, "--", ".github/")
					if out, derr := cmd.Output(); derr == nil && len(out) > 0 {
						rawDiff = string(out)
						break
					}
				}
			}
			kind := web.ClassifyGitHubChangeKind(rawDiff, ghFiles)
			if kind == web.GitHubChangeBenignTestAddition {
				ok, derr := st.Decide(ap.ApprovalID, "approved", "autobot (benign test-list addition)", "cli")
				if derr != nil {
					return fmt.Errorf("reclassify approval #%d: %w", ap.ApprovalID, derr)
				}
				if ok {
					bypassed++
					fmt.Printf("auto-approved benign CI test-list addition #%d (%s#%d, run=%d)\n", ap.ApprovalID, ap.WorkspaceName, ap.ItemNumber, ap.RunID)
				}
			} else {
				kept++
				fmt.Printf("kept pending CI approval #%d (%s#%d, kind=%s)\n", ap.ApprovalID, ap.WorkspaceName, ap.ItemNumber, kind)
			}
		}
		fmt.Printf("reclassified pending CI approvals: %d auto-approved (benign_test_addition), %d kept pending\n", bypassed, kept)
	}

	if !*routeBacklog {
		return nil
	}
	items, err := st.MergeReadyPRs(wsIDs)
	if err != nil {
		return err
	}
	ghFiles, err := st.PRWorkflowFileTouches(wsIDs)
	if err != nil {
		return err
	}
	apStates, err := st.PRApprovalGateStates(wsIDs)
	if err != nil {
		return err
	}
	routed := 0
	reposRoot := filepath.Join(filepath.Dir(*db), "repos")
	for _, it := range items {
		graphJSON := liveGraph[it.WorkspaceID]
		if graphJSON == "" || it.HeadSHA == "" || it.LatestRunID == 0 {
			continue
		}
		ref := store.PRRef{WorkspaceID: it.WorkspaceID, Number: it.Number}
		if len(ghFiles[ref]) == 0 {
			continue
		}
		ap := apStates[ref]
		if ap.Pending || ap.ApprovedOnHead {
			continue
		}
		// Skip benign pure test-list additions (they bypass the CI approval gate on the canvas).
		mirror := filepath.Join(reposRoot, fmt.Sprintf("%d.git", it.WorkspaceID))
		baseRef := strings.TrimSpace(it.BaseRef)
		if baseRef == "" {
			baseRef = "main"
		}
		rawDiff := ""
		for _, baseSpec := range []string{"refs/heads/" + baseRef, "refs/remotes/origin/" + baseRef, baseRef} {
			cmd := exec.Command("git", "-C", mirror, "diff", "--no-color", baseSpec+"..."+it.HeadSHA, "--", ".github/")
			if out, derr := cmd.Output(); derr == nil && len(out) > 0 {
				rawDiff = string(out)
				break
			}
		}
		var cf []github.ChangedFile
		for _, p := range ghFiles[ref] {
			cf = append(cf, github.ChangedFile{Path: p})
		}
		if web.ClassifyGitHubChangeKind(rawDiff, cf) == web.GitHubChangeBenignTestAddition {
			continue
		}
		// Only route fresh Ready-To-Merge backlog PRs (Changes Requested / stale PRs will hit the gate on re-review).
		if it.ReviewedSHA != "" && !strings.HasPrefix(strings.ToLower(it.HeadSHA), strings.ToLower(it.ReviewedSHA[:min(7, len(it.ReviewedSHA))])) {
			continue
		}
		low := strings.ToLower(it.ReviewSummary + "\n" + it.ReviewReport)
		isReady := strings.Contains(low, "ready to merge") || strings.Contains(low, "tentative merge ready")
		if !isReady || strings.Contains(low, "not ready to merge") || strings.Contains(low, "changes requested") {
			continue
		}
		srcRun, err := st.WorkflowRun(it.LatestRunID)
		if err != nil || srcRun == nil {
			continue
		}
		srcSteps, err := st.WorkflowSteps(srcRun.ID)
		if err != nil {
			continue
		}
		if srcSteps[jncID].Status != "done" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(graphJSON), &g); err != nil {
			continue
		}
		nowTS := time.Now()
		matchedFiles := ghFiles[ref]
		cloned := map[string]store.WorkflowStep{}
		for _, n := range g.Nodes {
			switch n.ID {
			case condID:
				cloned[n.ID] = store.WorkflowStep{
					NodeID:     n.ID,
					Status:     "done",
					Port:       "yes",
					Output:     "✓ a changed file matches .github/* (" + matchedFiles[0] + ")",
					StartedAt:  nowTS,
					FinishedAt: nowTS,
				}
			case apprID:
				cloned[n.ID] = store.WorkflowStep{
					NodeID:    n.ID,
					Status:    "waiting",
					StartedAt: nowTS,
				}
			case mqID:
				cloned[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "pending"}
			default:
				if prev, ok := srcSteps[n.ID]; ok {
					cloned[n.ID] = prev
				} else {
					cloned[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "skipped"}
				}
			}
		}
		runID, err := st.StartClonedWorkflowRun(store.WorkflowRun{
			WorkspaceID: it.WorkspaceID,
			Kind:        workflow.PR,
			EventNode:   srcRun.EventNode,
			Item:        it.Number,
			HeadSHA:     it.HeadSHA,
			Graph:       graphJSON,
			Status:      "running",
			Note:        "Routed through .github/* CI approval gate (cloned from run #" + strconv.FormatInt(srcRun.ID, 10) + ")",
		}, cloned)
		if err != nil {
			return fmt.Errorf("route backlog %s#%d: %w", it.WorkspaceName, it.Number, err)
		}
		reqBody := fmt.Sprintf("This PR modifies GitHub Actions / `.github/*` files and needs maintainer sign-off before entering Merge Queue & CI approval.\n\n✓ a changed file matches `.github/*` (`%s`)\n\nTouched `.github/*` files:\n- `%s`\n\nReviewed at `%s` (cloned from run #%d).",
			matchedFiles[0], strings.Join(matchedFiles, "`\n- `"), it.HeadSHA[:min(7, len(it.HeadSHA))], srcRun.ID)
		openedAp, err := st.OpenApproval(runID, apprID, reqBody, apprQ, nowTS.Add(168*time.Hour))
		if err != nil {
			return fmt.Errorf("open approval %s#%d: %w", it.WorkspaceName, it.Number, err)
		}
		routed++
		fmt.Printf("routed backlog CI PR %s#%d (head=%s, files=%s) -> waiting run #%d / approval #%d (cloned from #%d)\n",
			it.WorkspaceName, it.Number, it.HeadSHA[:min(7, len(it.HeadSHA))], strings.Join(matchedFiles, ","), runID, openedAp.ID, srcRun.ID)
	}
	fmt.Printf("backlog routing complete: %d PR(s) awaiting CI approval in Decisions Needed\n", routed)
	return nil
}

// syncTentativeMergeReadyCmd updates live PR canvases (Gates and contracts, Final review,
// Re-review, Frontier Final Review, Frontier Re-review, and Post * Summary formatters) with the
// available-hardware verification policy: when SOME meaningful testing was done on the
// contributor's available hardware and is complete and sufficient to validate the change with zero
// code/contract defects, unrun testing on OTHER hardware/topologies MUST NOT block merging —
// emit "Tentative Merge Ready" with calibrated Merge Risk and a 3-line Hardware Verification Gap.
func syncTentativeMergeReadyCmd(args []string) error {
	fs := flag.NewFlagSet("sync-tentative-merge-ready", flag.ExitOnError)
	db := dbFlag(fs)
	regrade := fs.String("regrade", "", "comma-separated owner/repo#number PRs to re-run from Gates & contracts under the updated rubric")
	fs.Parse(args)
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}

	const marker = "MAX 15 words each, plain English"
	const gateAddendum = "\n\n### Available-Hardware Verification Policy (`Tentative Merge Ready`)\n" +
		"- If SOME meaningful testing was done on the contributor's available hardware (e.g., CPU CI, lint, unit/parity/CUDA tests or benchmarks on the GPU they own such as GB10/SM121 or single-node) and it is complete and sufficient to validate the change with ZERO verified code bugs, architectural/wire-debt defects, or contract violations, missing verification on OTHER hardware/topologies the contributor does not own (e.g., SM120, SM103, multi-GPU TP2/TP4, or multi-host `flare run`) MUST NOT be classified as a blocking `Blocker` / `Major` failure.\n" +
		"- Instead, report that secondary-hardware gap explicitly as **`Hardware Verification Gap (non-blocking — Tentative Merge Ready)`** in 3 short plain-English bullets (MAX 15 words each, plain English — no file paths, doc line numbers, or test filenames): Ideal, Gap, and Risk.\n" +
		"- Still flag `Blocker`/`Major` when there is a verified code/contract/architecture defect, a failing test, or ZERO meaningful verification from the author."

	const adjAddendum = "\n\n### Available-Hardware Verification Rule (`Tentative Merge Ready`)\n" +
		"- **Do NOT block on unowned other hardware when available-hardware testing is solid:** If SOME meaningful testing was done on the contributor's available hardware (e.g., CPU CI, lint, unit/parity/CUDA tests or benchmarks on their GPU such as GB10/SM121 or single-node) and it is complete and sufficient to validate the change with ZERO verified code bugs, architectural/wire-debt defects, or contract violations, missing verification on OTHER hardware/topologies the contributor does not own (e.g., SM120, SM103, multi-GPU TP2/TP4, or multi-host `flare run`) MUST NOT block merging (`Changes Requested`).\n" +
		"- Instead, output **`### Recommendation: Tentative Merge Ready`** with `## Blockers` = `None.` and `## Should Fix` = `None.`, calibrate **`## Merge Risk`** honestly from the testing done + blast radius, and include **`## Hardware Verification Gap`** right under `## Merge Risk` using **EXACTLY 3 ultra-short bullets (MAX 15 words each, plain English — NO file paths, NO test filenames, NO doc line numbers, NO commit SHAs, NO backticks)**:\n" +
		"  - **Ideal:** <e.g. Live serve & multi-GPU TP2/TP4 on SM120>\n" +
		"  - **Gap:** <e.g. Passed CPU + SM121 CUDA parity; SM120 live serve unrun>\n" +
		"  - **Risk:** <e.g. Low — opt-in path, parity-verified on SM121>\n" +
		"- Keep **`Changes Requested`** strictly for verified code/contract/architecture defects, failing tests, or PRs with zero meaningful verification."

	const postSummaryOld = "### Recommendation: <Ready To Merge|Changes Requested|Close>\n<1-2 short sentences summarizing the verified verdict.>"
	const postSummaryV1 = "(If the recommendation is `Tentative Merge Ready`, immediately include these 3 lines copied verbatim from `## Hardware Verification Gap`:)\n" +
		"- **Ideal condition:** <ideal verification condition>\n" +
		"- **Current deviation:** <what was verified vs. what remains unrun>\n" +
		"- **Merge risk assessment:** <Low|Medium|High — concise rationale>"
	const postSummaryV2 = "(If the recommendation is `Tentative Merge Ready`, immediately include these 3 ultra-short bullets — MAX 15 words each, plain English, NO file paths, NO test filenames, NO doc line numbers, NO commit SHAs, NO backticks:)\n" +
		"- **Ideal:** <short plain-English ideal test>\n" +
		"- **Gap:** <short plain-English what was tested vs. missing>\n" +
		"- **Risk:** <Low|Medium|High — 1 short plain-English clause>"
	const postSummaryNew = "### Recommendation: <Ready To Merge|Tentative Merge Ready|Changes Requested|Close>\n" +
		"<1-2 short sentences summarizing the verified verdict.>\n\n" + postSummaryV2

	adjNodes := map[string]bool{
		"prverifyadj1": true,
		"prextfin0001": true,
		"prverifyre01": true,
		"prextrerev01": true,
	}
	postNodes := map[string]bool{
		"prfmtpost001": true,
		"prfmtpostre1": true,
		"prfmtfext001": true,
		"prfmtfrext01": true,
	}

	for _, ws := range wss {
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}
		changed := 0
		for i := range g.Nodes {
			n := &g.Nodes[i]
			if n.ID != "opt2gate0001" && !adjNodes[n.ID] && !postNodes[n.ID] {
				continue
			}
			var m map[string]any
			if json.Unmarshal(n.Settings, &m) != nil {
				continue
			}
			instr, _ := m["instruction"].(string)
			if instr == "" || strings.Contains(instr, marker) {
				continue
			}
			switch {
			case n.ID == "opt2gate0001":
				if idx := strings.Index(instr, "\n\n### Available-Hardware Verification Policy"); idx >= 0 {
					instr = instr[:idx]
				}
				instr = strings.TrimRight(instr, "\n") + gateAddendum
			case adjNodes[n.ID]:
				if idx := strings.Index(instr, "\n\n### Available-Hardware Verification Rule"); idx >= 0 {
					instr = instr[:idx]
				}
				instr = strings.ReplaceAll(instr, "### Recommendation: <Ready To Merge|Changes Requested|Close>", "### Recommendation: <Ready To Merge|Tentative Merge Ready|Changes Requested|Close>")
				instr = strings.TrimRight(instr, "\n") + adjAddendum
			case postNodes[n.ID]:
				if strings.Contains(instr, postSummaryV1) {
					instr = strings.Replace(instr, postSummaryV1, postSummaryV2, 1)
				} else if strings.Contains(instr, postSummaryOld) {
					instr = strings.Replace(instr, postSummaryOld, postSummaryNew, 1)
				} else {
					instr = strings.ReplaceAll(instr, "### Recommendation: <Ready To Merge|Changes Requested|Close>", "### Recommendation: <Ready To Merge|Tentative Merge Ready|Changes Requested|Close>")
					instr = strings.TrimRight(instr, "\n") + "\n\n" + postSummaryV2
				}
			}
			m["instruction"] = instr
			b, err := json.Marshal(m)
			if err != nil {
				return err
			}
			n.Settings = b
			changed++
		}
		if changed == 0 {
			fmt.Printf("%s/pr: already synced at v%d\n", ws.Name, wf.Version)
			continue
		}
		snap, err := st.SaveWorkflowSnapshot(ws.ID, workflow.PR, fmt.Sprintf("Pre-Tentative-Merge-Ready v%d", wf.Version),
			"Backup before adding Tentative Merge Ready (available-hardware verification) policy", wf.Graph, wf.Version, admin)
		if err != nil {
			return fmt.Errorf("%s/pr: archive snapshot: %w", ws.Name, err)
		}
		if err := g.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: graph check failed: %w", ws.Name, err)
		}
		out, err := json.Marshal(g)
		if err != nil {
			return err
		}
		newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		fmt.Printf("synced Tentative Merge Ready rubric on %s/pr (%d nodes): archived snapshot #%d, v%d -> v%d\n",
			ws.Name, changed, snap.ID, wf.Version, newVer)
	}

	if strings.TrimSpace(*regrade) == "" {
		return nil
	}
	wsByName := map[string]store.Workspace{}
	for _, ws := range wss {
		wsByName[strings.ToLower(ws.Name)] = ws
	}
	queued := 0
	for _, raw := range strings.Split(*regrade, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		repo, numStr, ok := strings.Cut(raw, "#")
		if !ok {
			return fmt.Errorf("invalid -regrade target %q (want owner/repo#number)", raw)
		}
		num, err := strconv.Atoi(strings.TrimSpace(numStr))
		if err != nil || num <= 0 {
			return fmt.Errorf("invalid PR number in %q", raw)
		}
		ws, ok := wsByName[strings.ToLower(strings.TrimSpace(repo))]
		if !ok {
			return fmt.Errorf("unknown workspace %q", repo)
		}
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			return fmt.Errorf("%s/pr: no live workflow", ws.Name)
		}
		it, err := st.MergeReadyPR(ws.ID, num)
		if err != nil || it == nil || it.LatestRunID == 0 {
			fmt.Printf("skip %s#%d: no completed review run found\n", ws.Name, num)
			continue
		}
		srcRun, err := st.WorkflowRun(it.LatestRunID)
		if err != nil || srcRun == nil {
			continue
		}
		srcSteps, err := st.WorkflowSteps(srcRun.ID)
		if err != nil {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return err
		}
		resetSet := g.ReachableFrom("opt2gate0001")
		if len(resetSet) == 0 {
			return fmt.Errorf("%s/pr: opt2gate0001 not found in live graph", ws.Name)
		}
		cloned := map[string]store.WorkflowStep{}
		for _, n := range g.Nodes {
			if resetSet[n.ID] {
				cloned[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "pending"}
			} else if prev, ok := srcSteps[n.ID]; ok {
				cloned[n.ID] = prev
			} else {
				cloned[n.ID] = store.WorkflowStep{NodeID: n.ID, Status: "skipped"}
			}
		}
		runID, err := st.StartClonedWorkflowRun(store.WorkflowRun{
			WorkspaceID: ws.ID,
			Kind:        workflow.PR,
			EventNode:   srcRun.EventNode,
			Item:        num,
			HeadSHA:     it.HeadSHA,
			Graph:       wf.Graph,
			Status:      "queued",
			StartedByID: admin.ID,
			Note:        "Re-evaluating under Tentative Merge Ready available-hardware rubric (cloned from run #" + strconv.FormatInt(srcRun.ID, 10) + ")",
		}, cloned)
		if err != nil {
			return fmt.Errorf("regrade %s#%d: %w", ws.Name, num, err)
		}
		queued++
		fmt.Printf("queued re-evaluation %s#%d (head=%s) -> run #%d (cloned from #%d)\n",
			ws.Name, num, it.HeadSHA[:min(7, len(it.HeadSHA))], runID, srcRun.ID)
	}
	fmt.Printf("regrade complete: queued %d PR(s)\n", queued)
	return nil
}

// wireCharterExemptionCmd wires a deterministic canvas Condition ("Exempt from Charter Gate?")
// between Value Proposition (k9k6c0o8s4zf) and Decide Value (v4tbavlof7y0) so repo owners,
// GitHub members/collaborators, configured core maintainers, and any PR with an already-approved
// Bypass Low Value Review proceed directly to code review without ever being halted by Decide Value.
func wireCharterExemptionCmd(args []string) error {
	fs := flag.NewFlagSet("wire-charter-exemption", flag.ExitOnError)
	db := dbFlag(fs)
	maintainers := fs.String("maintainers", "", "comma-separated GitHub handles exempt from the Charter/Value gate (handles private org membership)")
	unblockPending := fs.Bool("unblock-pending", false, "auto-approve currently pending Bypass Low Value Review cards that satisfy the new exemption condition")
	fs.Parse(args)

	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := firstAdmin(st)
	if err != nil {
		return err
	}
	wss, err := st.Workspaces(admin)
	if err != nil {
		return err
	}

	const (
		vpID     = "k9k6c0o8s4zf"
		exemptID = "prvalexempt1"
		decID    = "v4tbavlof7y0"
		jncID    = "mbjimr8t3g73"
		bypassID = "7j8n1i45r2bf"
	)
	rules := []workflow.TagRule{}
	if m := strings.TrimSpace(*maintainers); m != "" {
		rules = append(rules, workflow.TagRule{Tag: "pr:author", Op: "in", Value: m})
	}
	rules = append(rules, workflow.TagRule{Tag: "bypass_low_value_review", Op: "contains", Value: "Approved"})
	condCfg := workflow.ConditionSettings{
		Match:    "any",
		Author:   "member",
		TagRules: rules,
	}
	if err := condCfg.Check(workflow.PR); err != nil {
		return fmt.Errorf("invalid exemption condition: %w", err)
	}
	condRaw, _ := json.Marshal(condCfg)
	const vpNote = "Core maintainer exemption: Repo owners and core maintainers define and maintain project direction — they are exempt from Charter Non-Goal rejection. Summarize their PR's value accurately and never rate their PR 'Not worth it'."

	wsIDs := make([]int64, 0, len(wss))
	for _, ws := range wss {
		wsIDs = append(wsIDs, ws.ID)
		wf, err := st.Workflow(ws.ID, workflow.PR)
		if err != nil || !wf.Live || wf.Graph == "" {
			continue
		}
		var g workflow.Graph
		if err := json.Unmarshal([]byte(wf.Graph), &g); err != nil {
			return fmt.Errorf("%s/pr: unmarshal: %w", ws.Name, err)
		}
		vpIdx, exemptIdx := -1, -1
		hasDec, hasJnc := false, false
		for i := range g.Nodes {
			switch g.Nodes[i].ID {
			case vpID:
				vpIdx = i
			case exemptID:
				exemptIdx = i
			case decID:
				hasDec = true
			case jncID:
				hasJnc = true
			}
		}
		if vpIdx < 0 || !hasDec || !hasJnc {
			fmt.Printf("%s/pr: skipped (missing value prop / decide value / review junction)\n", ws.Name)
			continue
		}
		snap, err := st.SaveWorkflowSnapshot(ws.ID, workflow.PR, fmt.Sprintf("Pre-Charter-Exemption v%d", wf.Version),
			"Backup before wiring core-maintainer & prior-bypass exemption before Decide Value", wf.Graph, wf.Version, admin)
		if err != nil {
			return fmt.Errorf("%s/pr: archive snapshot: %w", ws.Name, err)
		}
		if exemptIdx >= 0 {
			g.Nodes[exemptIdx].Name = "Exempt from Charter Gate?"
			g.Nodes[exemptIdx].Settings = condRaw
		} else {
			g.Nodes = append(g.Nodes, workflow.Node{
				ID:       exemptID,
				Type:     workflow.Condition,
				Name:     "Exempt from Charter Gate?",
				X:        230,
				Y:        -270,
				Settings: condRaw,
			})
		}
		// Update Value Proposition instruction so it does not rate core maintainer PRs "Not worth it".
		var vpSet workflow.AgentSettings
		if err := json.Unmarshal(g.Nodes[vpIdx].Settings, &vpSet); err == nil && !strings.Contains(vpSet.Instruction, "Core maintainer exemption:") {
			if idx := strings.Index(vpSet.Instruction, "\n## Project Charter"); idx >= 0 {
				vpSet.Instruction = vpSet.Instruction[:idx] + "\n\n" + vpNote + vpSet.Instruction[idx:]
			} else {
				vpSet.Instruction = strings.TrimRight(vpSet.Instruction, "\n") + "\n\n" + vpNote
			}
			if raw, merr := json.Marshal(vpSet); merr == nil {
				g.Nodes[vpIdx].Settings = raw
			}
		}
		// Rewire k9k6c0o8s4zf.out -> prvalexempt1.in, prvalexempt1.yes -> mbjimr8t3g73.in, prvalexempt1.no -> v4tbavlof7y0.in.
		var keptLinks []workflow.Link
		for _, lk := range g.Links {
			if lk.From == vpID && lk.To == decID {
				continue
			}
			if lk.From == exemptID || lk.To == exemptID {
				continue
			}
			keptLinks = append(keptLinks, lk)
		}
		keptLinks = append(keptLinks,
			workflow.Link{From: vpID, Out: "out", To: exemptID, In: "in"},
			workflow.Link{From: exemptID, Out: "yes", To: jncID, In: "in"},
			workflow.Link{From: exemptID, Out: "no", To: decID, In: "in"},
		)
		g.Links = keptLinks
		if err := g.Check(workflow.PR); err != nil {
			return fmt.Errorf("%s/pr: graph check failed: %w", ws.Name, err)
		}
		out, err := json.Marshal(g)
		if err != nil {
			return err
		}
		newVer, err := st.SaveWorkflow(ws.ID, workflow.PR, wf.Version, string(out), admin)
		if err != nil {
			return fmt.Errorf("%s/pr: save failed: %w", ws.Name, err)
		}
		fmt.Printf("wired charter exemption on %s/pr: archived snapshot #%d, v%d -> v%d\n", ws.Name, snap.ID, wf.Version, newVer)
	}

	if !*unblockPending {
		return nil
	}
	pending, err := st.PendingApprovalsForWorkspaces(wsIDs)
	if err != nil {
		return err
	}
	unblocked, kept := 0, 0
	for _, ap := range pending {
		if ap.NodeID != bypassID {
			continue
		}
		author := ap.ItemAuthor
		assoc := ""
		if it, ierr := st.MergeReadyPR(ap.WorkspaceID, ap.ItemNumber); ierr == nil && it != nil {
			if author == "" {
				author = it.Author
			}
			assoc = it.Association
		}
		tags := map[string]string{"pr:author": author}
		if cs, cerr := st.CaseByNumber(ap.WorkspaceID, ap.ItemNumber); cerr == nil && cs != nil {
			if vals, verr := st.CaseValues(cs.UUID); verr == nil {
				for k, v := range vals {
					tags[k] = v
				}
			}
		}
		ok, notes := condCfg.Holds(workflow.ItemFacts{Author: author, Association: assoc, Tags: tags})
		if ok {
			decided, derr := st.Decide(ap.ApprovalID, "approved", "autobot (core maintainer / prior bypass)", "cli")
			if derr != nil {
				return fmt.Errorf("unblock approval #%d: %w", ap.ApprovalID, derr)
			}
			if decided {
				unblocked++
				fmt.Printf("unblocked pending bypass #%d (%s#%d by %s, run=%d): %s\n",
					ap.ApprovalID, ap.WorkspaceName, ap.ItemNumber, author, ap.RunID, strings.Join(notes, "; "))
			}
		} else {
			kept++
			fmt.Printf("kept pending bypass #%d (%s#%d by %s)\n", ap.ApprovalID, ap.WorkspaceName, ap.ItemNumber, author)
		}
	}
	fmt.Printf("unblocked %d pending bypass approval(s), kept %d\n", unblocked, kept)
	return nil
}

// repairDiscordRollupsCmd inspects all stored discord_author_post/* rollups, resolves each
// author's Discord user ID using the upgraded multi-handle + flair matcher, and with -apply
// edits unresolved Discord messages in place so @github_author becomes a real <@userID> mention.
func repairDiscordRollupsCmd(args []string) error {
	fs := flag.NewFlagSet("repair-discord-rollups", flag.ExitOnError)
	db := dbFlag(fs)
	keyFile := fs.String("key", "", "file holding the hex key for unsealing Discord bot tokens")
	apply := fs.Bool("apply", false, "edit unresolved Discord rollup messages in place and update stored headers")
	onlyUnresolved := fs.Bool("unresolved-only", true, "only inspect rollups whose header lacks a <@userID> mention")
	fs.Parse(args)

	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	key, err := loadKey(*keyFile, *db)
	if err != nil {
		return err
	}
	if err := st.UseKey(key); err != nil {
		return err
	}
	rollups, err := st.SettingsWithPrefix("discord_author_post/")
	if err != nil {
		return err
	}
	type rollupItem struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}
	type rollup struct {
		MessageID string       `json:"message_id"`
		Header    string       `json:"header"`
		Items     []rollupItem `json:"items"`
		UpdatedAt string       `json:"updated_at"`
	}
	ctx := context.Background()
	wsBot := map[int64]*discord.Bot{}
	wsGuild := map[int64]string{}
	getBot := func(wsID int64) (*discord.Bot, string) {
		if b, ok := wsBot[wsID]; ok {
			return b, wsGuild[wsID]
		}
		tok, _, err := st.DiscordBot(wsID)
		if err != nil || tok == "" {
			wsBot[wsID] = nil
			return nil, ""
		}
		b := &discord.Bot{Token: tok}
		texts, forums, err := b.Channels(ctx)
		guildID := ""
		if err == nil {
			for _, ch := range append(texts, forums...) {
				if ch.GuildID != "" {
					guildID = ch.GuildID
					break
				}
			}
		}
		wsBot[wsID] = b
		wsGuild[wsID] = guildID
		return b, guildID
	}
	resolved, repaired, unresolved := 0, 0, 0
	for k, raw := range rollups {
		parts := strings.Split(k, "/")
		if len(parts) != 5 {
			continue
		}
		wsID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		channelID := parts[2]
		author := parts[4]
		var r rollup
		if json.Unmarshal([]byte(raw), &r) != nil {
			continue
		}
		if *onlyUnresolved && strings.Contains(r.Header, "<@") {
			continue
		}
		b, guildID := getBot(wsID)
		if b == nil || guildID == "" {
			continue
		}
		var cands []string
		seen := map[string]bool{}
		add := func(h string) {
			h = strings.TrimSpace(strings.TrimPrefix(h, "@"))
			if h == "" {
				return
			}
			low := strings.ToLower(h)
			if !seen[low] {
				seen[low] = true
				cands = append(cands, h)
			}
		}
		for _, h := range st.AuthorDiscordHandles(author) {
			add(h)
		}
		add(author)
		uid, matched := "", ""
		for _, c := range cands {
			id, lerr := b.LookupGuildMemberID(ctx, guildID, c)
			if lerr == nil && id != "" {
				uid, matched = id, c
				break
			}
		}
		if uid == "" {
			unresolved++
			fmt.Printf("UNRESOLVED %-22s cands=%v\n", author, cands)
			continue
		}
		resolved++
		fmt.Printf("RESOLVED   %-22s -> <@%s> (via %q, cands=%v)\n", author, uid, matched, cands)
		if *apply && r.MessageID != "" {
			// Replace leading @<author> (case-insensitive) in Header with <@uid>.
			newHeader := r.Header
			if strings.HasPrefix(strings.ToLower(newHeader), "@"+strings.ToLower(author)) {
				newHeader = "<@" + uid + ">" + newHeader[1+len(author):]
			} else if !strings.Contains(newHeader, "<@") {
				newHeader = "<@" + uid + "> " + newHeader
			}
			var body strings.Builder
			body.WriteString(strings.TrimSpace(newHeader))
			for _, it := range r.Items {
				line := fmt.Sprintf("\n• #%d — <%s>", it.Number, it.URL)
				if body.Len()+len(line) > 1940 {
					body.WriteString("\n• …")
					break
				}
				body.WriteString(line)
			}
			if eerr := b.Edit(ctx, channelID, r.MessageID, discord.Message{Text: body.String(), AllowUserMentions: true}); eerr != nil {
				fmt.Printf("  warn: edit msg %s in %s: %v\n", r.MessageID, channelID, eerr)
			} else {
				r.Header = newHeader
				if b2, merr := json.Marshal(r); merr == nil {
					_ = st.SetSetting(k, string(b2))
				}
				repaired++
			}
		}
	}
	fmt.Printf("summary: resolved=%d repaired=%d unresolved=%d\n", resolved, repaired, unresolved)
	return nil
}

func readPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !(errors.Is(err, io.EOF) && line != "") {
			return "", errors.New("no password on stdin")
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, "Password: ")
	a, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Password again: ")
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(a) != string(b) {
		return "", errors.New("the passwords did not match")
	}
	return string(a), nil
}
