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
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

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
  autobot wire-owner-decision [-db FILE]           add & link an Owner Decision trigger block onto live PR canvases missing one
  autobot add-overview-section [-db FILE]          add plain-English Overview section & collapsible drawer to live PR review/summary blocks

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
	case "inference":
		err = inferenceCmd(os.Args[2:])
	case "pool-model":
		err = poolModelCmd(os.Args[2:])
	case "wire-owner-decision":
		err = wireOwnerDecisionCmd(os.Args[2:])
	case "add-overview-section":
		err = addOverviewSectionCmd(os.Args[2:])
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

// addOverviewSectionCmd idempotently adds a plain-English `## Overview` section to live PR review
// blocks (Final review, Re-review, Frontier Final Review, Frontier Re-review) and a collapsed
// `<details><summary><strong>Overview</strong></summary>` drawer to live PR summary-formatting
// blocks, validated and saved via workflow.Check + SaveWorkflow.
func addOverviewSectionCmd(args []string) error {
	fs := flag.NewFlagSet("add-overview-section", flag.ExitOnError)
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

			// 1. Summary-formatting blocks (output <details><summary><strong>Walkthrough</strong></summary>)
			if strings.Contains(instr, "<summary><strong>Walkthrough</strong></summary>") && !strings.Contains(instr, "<summary><strong>Overview</strong></summary>") {
				instr = strings.Replace(instr, "the 3 `<details>` blocks below (`Walkthrough`, `Merge Risk`, `Pre-merge checks`). STOP immediately after the third `</details>`.", "the 4 `<details>` blocks below (`Overview`, `Walkthrough`, `Merge Risk`, `Pre-merge checks`). STOP immediately after the fourth `</details>`.", 1)
				instr = strings.Replace(instr, "<details>\n<summary><strong>Walkthrough</strong></summary>", summaryOverviewBlock, 1)
				if strings.Contains(goal, "the 3 collapsible blocks (Walkthrough, Merge Risk, Pre-merge checks)") {
					goal = strings.Replace(goal, "the 3 collapsible blocks (Walkthrough, Merge Risk, Pre-merge checks)", "the 4 collapsible blocks (Overview, Walkthrough, Merge Risk, Pre-merge checks)", 1)
					m["goal"] = goal
				}
				m["instruction"] = instr
				updated = true
			}

			// 2. Full Review / Re-review blocks (output ### Recommendation: ... ## Merge Risk ... ## Walkthrough)
			if strings.Contains(instr, "## Merge Risk") && strings.Contains(instr, "## Walkthrough") && !strings.Contains(instr, "## Overview") {
				isReReview := strings.Contains(strings.ToLower(n.Name), "re-review") || strings.Contains(strings.ToLower(instr), "prior round")
				rep := reviewOverviewBlock
				if isReReview {
					rep = reReviewOverviewBlock
				}
				instr = strings.Replace(instr, "## Merge Risk", rep, 1)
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
		fmt.Printf("updated Overview section on %s (%d nodes): v%d -> v%d\n", ws.Name, changedNodes, wf.Version, newVer)
	}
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
