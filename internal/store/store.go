// Package store keeps all of Autobot's settings and data in one SQLite file.
package store

import (
	"crypto/cipher"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a lookup matches nothing.
var ErrNotFound = errors.New("not found")

// InputError is a problem with what a person entered. Its message is written to be shown to them.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &InputError{fmt.Sprintf(format, a...)} }

// Store is the database. It is safe for concurrent use.
type Store struct {
	db    *sql.DB     // single-connection writer pool (eliminates SQLITE_BUSY between writes)
	rdb   *sql.DB     // concurrent WAL reader pool (HTTP page reads never stall behind background writers)
	path  string      // the database file; the runs folder is beside it
	files sync.Mutex  // one write to a run file at a time
	aead  cipher.AEAD // seals GitHub tokens and provider API keys; set once at start by UseKey
}

// ro returns the concurrent read-only SQLite pool (falling back to db for in-memory test DBs).
func (s *Store) ro() *sql.DB {
	if s.rdb != nil {
		return s.rdb
	}
	return s.db
}

// querier is satisfied by both *sql.DB and *sql.Tx, so helpers can run inside or outside a transaction.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Open opens (creating if needed) the database at path and brings its schema up to date.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-32000)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One writer connection: SQLite has a single writer anyway, and this rules out SQLITE_BUSY between
	// our own writes. Code holding a transaction must therefore use the tx, never s.db.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, rdb: db, path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// Open a separate read-only WAL connection pool for file-backed databases so HTTP page loads
	// and Discord interaction checks never queue behind background poller/agent/retention writes.
	if path != "" && path != ":memory:" && !strings.HasPrefix(path, "file::memory:") {
		rdsn := "file:" + path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)&_pragma=cache_size(-32000)&_pragma=temp_store(MEMORY)"
		if rdb, rerr := sql.Open("sqlite", rdsn); rerr == nil {
			rdb.SetMaxOpenConns(8)
			rdb.SetMaxIdleConns(4)
			if rdb.Ping() == nil {
				s.rdb = rdb
			} else {
				rdb.Close()
			}
		}
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s.rdb != nil && s.rdb != s.db {
		_ = s.rdb.Close()
	}
	return s.db.Close()
}

// schemaMachineNotes: what people write about a machine that its connector cannot report (its GPUs'
// architecture, driver, what it pairs with), for the {machines} summary.
const schemaMachineNotes = `ALTER TABLE machines ADD COLUMN notes TEXT NOT NULL DEFAULT '';`

// schemaStopped: who stopped a workflow run or an agent run, and when. A stopped run has the status
// "stopped" (as do its steps and its approvals that were still open).
const schemaStopped = `
ALTER TABLE workflow_runs ADD COLUMN stopped_by TEXT    NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN stopped_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_runs    ADD COLUMN stopped_by TEXT    NOT NULL DEFAULT '';
ALTER TABLE agent_runs    ADD COLUMN stopped_at INTEGER NOT NULL DEFAULT 0;
`

// schemaDryCases: a dry run has a case file of its own. The cases table's key is (workspace, number), and
// SQLite cannot change a table's constraints without rebuilding it (and its five children), so a
// dry-run case keeps the key free by storing minus its run's id in number, and the item's number in
// item; it is read back as the item's (see scanCase). So no lookup by an item's number can find one.
const schemaDryCases = `
ALTER TABLE cases ADD COLUMN dry_run_of INTEGER NOT NULL DEFAULT 0;
ALTER TABLE cases ADD COLUMN item       INTEGER NOT NULL DEFAULT 0;
CREATE INDEX cases_by_dry_run ON cases (dry_run_of) WHERE dry_run_of != 0;
`

// schemaDiscordRuns: workflow runs started by non-PR/issue triggers (such as a Discord @mention)
// store their trigger details as JSON so queued or resumed runs keep full context.
const schemaDiscordRuns = `ALTER TABLE workflow_runs ADD COLUMN trigger_data TEXT NOT NULL DEFAULT '';`

// schemaWorkflowPages: user-defined Large Feature Addition (LFA) workflow pages per workspace.
// Each page's canvas graph is stored in workflows under kind = "lfa:<id>".
const schemaWorkflowPages = `
CREATE TABLE workflow_pages (
	id           TEXT    PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title        TEXT    NOT NULL,
	description  TEXT    NOT NULL DEFAULT '',
	created_by   INTEGER REFERENCES users(id),
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
);
CREATE INDEX workflow_pages_ws ON workflow_pages (workspace_id, created_at);
`

// schemaRetryQueue: queue-backed backoff retries for transient workflow failures (e.g. GitHub 5xx).
// A run waiting for backoff stays queued with retry_after > now() so other runs keep flowing and
// it picks back up once its backoff elapses.
const schemaRetryQueue = `
ALTER TABLE workflow_runs ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workflow_runs ADD COLUMN retry_after INTEGER NOT NULL DEFAULT 0;
`

// schemaWorkflowLibrary: named snapshots of workflows per workspace and base kind ("pr", "issue",
// "discord", "lfa") so teams can archive a working workflow before iterating on a new variant and
// restore any saved version later.
const schemaWorkflowLibrary = `
CREATE TABLE workflow_library (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind         TEXT    NOT NULL,
	name         TEXT    NOT NULL,
	description  TEXT    NOT NULL DEFAULT '',
	graph        TEXT    NOT NULL,
	source_ver   INTEGER NOT NULL DEFAULT 0,
	created_by   INTEGER REFERENCES users(id),
	created_at   INTEGER NOT NULL
);
CREATE INDEX workflow_library_ws_kind ON workflow_library (workspace_id, kind, created_at DESC, id DESC);
`

// One-time escalation tokens embedded in GitHub review comments so the author or a maintainer can
// click once (GET confirmation page -> POST) to re-adjudicate a completed local review with the
// workflow's Super Agent without signing in to Autobot.
const schemaSuperReviewTokens = `
CREATE TABLE super_review_tokens (
	token        TEXT    PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	source_run   INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
	item         INTEGER NOT NULL,
	head_sha     TEXT    NOT NULL DEFAULT '',
	node_id      TEXT    NOT NULL,
	created_at   INTEGER NOT NULL,
	used_at      INTEGER NOT NULL DEFAULT 0,
	new_run      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX super_review_tokens_source ON super_review_tokens (source_run);
`

// schemaWorkflowRunHeadSHA records the PR head SHA reviewed by non-draft PR workflow runs so
// co-occurring ready/pushes or backlog/ready triggers cannot start duplicate reviews of the same commit.
const schemaWorkflowRunHeadSHA = `
ALTER TABLE workflow_runs ADD COLUMN head_sha TEXT NOT NULL DEFAULT '';
CREATE INDEX workflow_runs_item_sha ON workflow_runs (workspace_id, kind, item, head_sha) WHERE dry_run = 0 AND head_sha != '';
`

// schemaProviderPoolAndAttribution records which provider served each agent run (for internal logs
// and debugging when a donated endpoint misbehaves) and adds an optional per-provider concurrency cap.
const schemaProviderPoolAndAttribution = `
ALTER TABLE agent_runs ADD COLUMN provider_id    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_runs ADD COLUMN provider_name  TEXT    NOT NULL DEFAULT '';
ALTER TABLE agent_runs ADD COLUMN provider_owner TEXT    NOT NULL DEFAULT '';
ALTER TABLE providers  ADD COLUMN max_concurrent INTEGER NOT NULL DEFAULT 0;
`

// schemaAPITokens stores scoped personal access tokens for MCP and API access. Raw tokens are never
// stored; only SHA-256 hashes are persisted.
const schemaAPITokens = `
CREATE TABLE api_tokens (
	id           INTEGER PRIMARY KEY,
	user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name         TEXT    NOT NULL,
	prefix       TEXT    NOT NULL,
	token_hash   TEXT    NOT NULL UNIQUE,
	scope        TEXT    NOT NULL,
	workspace_id INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL DEFAULT 0,
	last_used_at INTEGER NOT NULL DEFAULT 0,
	revoked_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX api_tokens_user ON api_tokens (user_id, created_at DESC);
`

// schemaMergeReadyIndexes adds composite indexes used by the Merge Ready dashboard so per-PR
// lookups on agent_runs, published pages, and test_runs never fall back to table scans.
const schemaMergeReadyIndexes = `
CREATE INDEX IF NOT EXISTS agent_runs_item ON agent_runs (workspace_id, kind, item, id DESC);
CREATE INDEX IF NOT EXISTS published_case_tag ON published (case_uuid, tag, created_at DESC);
CREATE INDEX IF NOT EXISTS test_runs_ws_sha ON test_runs (workspace_id, commit_sha, id DESC);
`

// schemaPerfIndexes adds composite indexes covering the hot Web UI listing & lookup paths so
// items, cases, workflow runs, canvas tests, and test runs never scan full tables.
const schemaPerfIndexes = `
CREATE INDEX IF NOT EXISTS items_kind_author ON items (kind, author, updated_at DESC);
CREATE INDEX IF NOT EXISTS items_ws_kind_state_num ON items (workspace_id, kind, state, number DESC);
CREATE INDEX IF NOT EXISTS cases_ws_dry_updated ON cases (workspace_id, dry_run_of, updated_at DESC, number DESC);
CREATE INDEX IF NOT EXISTS workflow_runs_ws_id ON workflow_runs (workspace_id, id DESC);
CREATE INDEX IF NOT EXISTS workflow_runs_ws_status_id ON workflow_runs (workspace_id, status, id DESC);
CREATE INDEX IF NOT EXISTS workflow_runs_ws_item_id ON workflow_runs (workspace_id, item, id DESC);
CREATE INDEX IF NOT EXISTS agent_runs_ws_test_id ON agent_runs (workspace_id, test, id DESC);
CREATE INDEX IF NOT EXISTS test_runs_ws_state ON test_runs (workspace_id, state);
`

// schemaDiscordBots moves Discord bots to user-owned shared resources lent to workspaces (just like
// providers and machines), so one bot can serve multiple workspaces with a single token & Gateway.
const schemaDiscordBots = `
CREATE TABLE discord_bots (
	id         INTEGER PRIMARY KEY,
	owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name       TEXT    NOT NULL,
	token      BLOB    NOT NULL,
	public_key TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE discord_bot_loans (
	bot_id       INTEGER NOT NULL REFERENCES discord_bots(id) ON DELETE CASCADE,
	workspace_id INTEGER NOT NULL UNIQUE REFERENCES workspaces(id) ON DELETE CASCADE,
	PRIMARY KEY (bot_id, workspace_id)
);
CREATE INDEX discord_bots_owner ON discord_bots (owner_id, name);
`

// schemaExternalReviews adds reviewer-scoped MCP token metadata (Discord handle + agreed model)
// and the review_jobs queue backing External Review canvas blocks so trusted reviewers can pull,
// claim, and submit reviews from their own local agent client via MCP.
const schemaExternalReviews = `
ALTER TABLE api_tokens ADD COLUMN reviewer_discord TEXT NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN reviewer_model   TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS review_jobs (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id    INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	run_id          INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
	node_id         TEXT    NOT NULL,
	node_name       TEXT    NOT NULL DEFAULT '',
	item_kind       TEXT    NOT NULL DEFAULT 'pr',
	item_number     INTEGER NOT NULL DEFAULT 0,
	head_sha        TEXT    NOT NULL DEFAULT '',
	title           TEXT    NOT NULL DEFAULT '',
	instruction     TEXT    NOT NULL DEFAULT '',
	goal            TEXT    NOT NULL DEFAULT '',
	allowed_models  TEXT    NOT NULL DEFAULT '',
	status          TEXT    NOT NULL DEFAULT 'open',
	lease_minutes   INTEGER NOT NULL DEFAULT 20,
	claimed_by      INTEGER REFERENCES users(id) ON DELETE SET NULL,
	claimed_token   INTEGER REFERENCES api_tokens(id) ON DELETE SET NULL,
	claimed_discord TEXT    NOT NULL DEFAULT '',
	claimed_model   TEXT    NOT NULL DEFAULT '',
	claimed_at      INTEGER NOT NULL DEFAULT 0,
	lease_expires   INTEGER NOT NULL DEFAULT 0,
	submitted_by    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	submitted_discord TEXT  NOT NULL DEFAULT '',
	submitted_model TEXT    NOT NULL DEFAULT '',
	summary         TEXT    NOT NULL DEFAULT '',
	report          TEXT    NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	expires_at      INTEGER NOT NULL,
	finished_at     INTEGER NOT NULL DEFAULT 0,
	UNIQUE(run_id, node_id)
);
CREATE INDEX IF NOT EXISTS review_jobs_ws_status ON review_jobs (workspace_id, status, created_at);
CREATE INDEX IF NOT EXISTS review_jobs_run ON review_jobs (run_id);
`

// schemaReviewerStatus tracks live external-reviewer worker health, 5h/weekly quota percentages,
// and exact reset timestamps reported via the report_worker_status MCP tool.
const schemaReviewerStatus = `
ALTER TABLE api_tokens ADD COLUMN worker_state       TEXT    NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN quota_short_pct    INTEGER NOT NULL DEFAULT -1;
ALTER TABLE api_tokens ADD COLUMN quota_short_reset  INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN quota_weekly_pct   INTEGER NOT NULL DEFAULT -1;
ALTER TABLE api_tokens ADD COLUMN quota_weekly_reset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN worker_note        TEXT    NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN worker_updated_at  INTEGER NOT NULL DEFAULT 0;
`

// schemaReviewerHardeningAndContribute adds per-claim lease tokens (claim_id), explicit
// cooldown deadlines, MCP client harness tracking, and the public reviewer_requests approval queue.
const schemaReviewerHardeningAndContribute = `
ALTER TABLE review_jobs ADD COLUMN claim_id       TEXT    NOT NULL DEFAULT '';
ALTER TABLE api_tokens  ADD COLUMN cooldown_until INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens  ADD COLUMN worker_client  TEXT    NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS reviewer_requests (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	prefix           TEXT    NOT NULL,
	token_hash       TEXT    NOT NULL UNIQUE,
	workspace_id     INTEGER NOT NULL DEFAULT 0,
	reviewer_discord TEXT    NOT NULL,
	reviewer_model   TEXT    NOT NULL,
	note             TEXT    NOT NULL DEFAULT '',
	status           TEXT    NOT NULL DEFAULT 'pending',
	created_at       INTEGER NOT NULL,
	decided_by       INTEGER REFERENCES users(id) ON DELETE SET NULL,
	decided_at       INTEGER NOT NULL DEFAULT 0,
	token_id         INTEGER REFERENCES api_tokens(id) ON DELETE SET NULL
);
CREATE INDEX IF NOT EXISTS reviewer_requests_status ON reviewer_requests (status, created_at DESC);
`

// schemaReviewerWorkspaceList allows reviewer tokens and public /contribute requests to bind
// to an explicit multi-select subset of workspace IDs (comma-separated).
const schemaReviewerWorkspaceList = `
ALTER TABLE api_tokens        ADD COLUMN workspace_ids TEXT NOT NULL DEFAULT '';
ALTER TABLE reviewer_requests ADD COLUMN workspace_ids TEXT NOT NULL DEFAULT '';
`

// schemaInferenceRequests stores public /contribute/inference donation requests (either direct
// OpenAI-compatible HTTPS endpoints with sealed API keys, or outbound autobot-connector tunnel
// tokens) pending maintainer approval, plus tunnel token hashes on approved providers.
const schemaInferenceRequests = `
CREATE TABLE inference_requests (
	id             INTEGER PRIMARY KEY,
	mode           TEXT    NOT NULL DEFAULT 'direct',
	donor_discord  TEXT    NOT NULL,
	name           TEXT    NOT NULL,
	endpoint       TEXT    NOT NULL DEFAULT '',
	key_box        BLOB,
	token_hash     TEXT    NOT NULL DEFAULT '',
	token_prefix   TEXT    NOT NULL DEFAULT '',
	models         TEXT    NOT NULL,
	max_concurrent INTEGER NOT NULL DEFAULT 2,
	workspace_ids  TEXT    NOT NULL DEFAULT '',
	note           TEXT    NOT NULL DEFAULT '',
	status         TEXT    NOT NULL DEFAULT 'pending',
	created_at     INTEGER NOT NULL,
	decided_by     INTEGER REFERENCES users(id),
	decided_at     INTEGER NOT NULL DEFAULT 0,
	provider_id    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX inference_requests_status ON inference_requests (status, created_at);
CREATE INDEX inference_requests_token ON inference_requests (token_hash) WHERE token_hash != '';
ALTER TABLE providers ADD COLUMN tunnel_token_hash TEXT NOT NULL DEFAULT '';
CREATE INDEX providers_tunnel_token ON providers (tunnel_token_hash) WHERE tunnel_token_hash != '';
CREATE TABLE hardware_requests (
	id            INTEGER PRIMARY KEY,
	workspace_id  INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	donor_discord TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	token_hash    TEXT    NOT NULL DEFAULT '',
	token_prefix  TEXT    NOT NULL DEFAULT '',
	notes         TEXT    NOT NULL DEFAULT '',
	status        TEXT    NOT NULL DEFAULT 'pending',
	created_at    INTEGER NOT NULL,
	decided_by    INTEGER REFERENCES users(id),
	decided_at    INTEGER NOT NULL DEFAULT 0,
	machine_id    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX hardware_requests_status ON hardware_requests (status, created_at);
CREATE INDEX hardware_requests_token ON hardware_requests (token_hash) WHERE token_hash != '';
`

// schemaContributeHardening adds public-credit opt-out flags on community donation requests and
// reviewer tokens, immutable tunnel generation IDs on providers (preventing SQLite rowid reuse
// from leaking prompts across deleted tunnels), and donated_origin binding on direct donated keys.
const schemaContributeHardening = `
ALTER TABLE api_tokens         ADD COLUMN credit_public  INTEGER NOT NULL DEFAULT 1;
ALTER TABLE reviewer_requests  ADD COLUMN credit_public  INTEGER NOT NULL DEFAULT 1;
ALTER TABLE inference_requests ADD COLUMN credit_public  INTEGER NOT NULL DEFAULT 1;
ALTER TABLE hardware_requests  ADD COLUMN credit_public  INTEGER NOT NULL DEFAULT 1;
ALTER TABLE hardware_requests  ADD COLUMN workspace_ids  TEXT    NOT NULL DEFAULT '';
ALTER TABLE providers          ADD COLUMN tunnel_gen     TEXT    NOT NULL DEFAULT '';
ALTER TABLE providers          ADD COLUMN donated_origin TEXT    NOT NULL DEFAULT '';
CREATE TABLE machine_loans (
	machine_id   INTEGER NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	PRIMARY KEY (machine_id, workspace_id)
);
CREATE INDEX machine_loans_ws ON machine_loans (workspace_id);
CREATE TABLE contribute_invites (
	id            INTEGER PRIMARY KEY,
	slug          TEXT    NOT NULL UNIQUE,
	label         TEXT    NOT NULL DEFAULT '',
	workspace_ids TEXT    NOT NULL,
	created_by    INTEGER NOT NULL REFERENCES users(id),
	created_at    INTEGER NOT NULL,
	revoked_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX contribute_invites_active ON contribute_invites (slug) WHERE revoked_at = 0;
`

// schemaReviewerRequestTokenHashPartialUnique replaces the table-level UNIQUE constraint on
// reviewer_requests.token_hash with a partial UNIQUE index (WHERE token_hash != '') so approving
// or rejecting multiple requests can wipe token_hash to '' without colliding on the second row.
const schemaReviewerRequestTokenHashPartialUnique = `
CREATE TABLE reviewer_requests_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	prefix           TEXT    NOT NULL,
	token_hash       TEXT    NOT NULL DEFAULT '',
	workspace_id     INTEGER NOT NULL DEFAULT 0,
	workspace_ids    TEXT    NOT NULL DEFAULT '',
	reviewer_discord TEXT    NOT NULL,
	reviewer_model   TEXT    NOT NULL,
	credit_public    INTEGER NOT NULL DEFAULT 1,
	note             TEXT    NOT NULL DEFAULT '',
	status           TEXT    NOT NULL DEFAULT 'pending',
	created_at       INTEGER NOT NULL,
	decided_by       INTEGER REFERENCES users(id) ON DELETE SET NULL,
	decided_at       INTEGER NOT NULL DEFAULT 0,
	token_id         INTEGER REFERENCES api_tokens(id) ON DELETE SET NULL
);
INSERT INTO reviewer_requests_new
	(id, prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, credit_public, note, status, created_at, decided_by, decided_at, token_id)
	SELECT id, prefix, token_hash, workspace_id, workspace_ids, reviewer_discord, reviewer_model, credit_public, note, status, created_at, decided_by, decided_at, token_id
	FROM reviewer_requests;
DROP TABLE reviewer_requests;
ALTER TABLE reviewer_requests_new RENAME TO reviewer_requests;
CREATE INDEX reviewer_requests_status ON reviewer_requests (status, created_at DESC);
CREATE UNIQUE INDEX reviewer_requests_token_hash ON reviewer_requests (token_hash) WHERE token_hash != '';
`

// schemaReviewerLeaderboardUnranked lets workspace admins mark host/operator reviewer tokens as
// unranked so they still appear at the bottom of public standings without taking podium medals.
const schemaReviewerLeaderboardUnranked = `
ALTER TABLE api_tokens ADD COLUMN leaderboard_unranked INTEGER NOT NULL DEFAULT 0;
`

// schemaRetentionIndexes keeps daily/startup retention (PruneRuns) O(log N) instead of scanning
// agent_runs repeatedly per conversation/thread while holding the single SQLite writer connection.
const schemaRetentionIndexes = `
CREATE INDEX IF NOT EXISTS agent_runs_conv ON agent_runs (conversation);
CREATE INDEX IF NOT EXISTS agent_runs_writer_conv ON agent_runs (writer_conversation);
CREATE INDEX IF NOT EXISTS agent_runs_thread ON agent_runs (thread);
CREATE INDEX IF NOT EXISTS agent_runs_running ON agent_runs (id) WHERE status = 'running';
`

// migrations[i] takes the schema from version i to i+1. Append only; never edit a released entry.
var migrations = []string{schemaV1, schemaV2, schemaV3, schemaV4, schemaV5, schemaV6, schemaV7, schemaV8, schemaV9, schemaV10, schemaV11, schemaV12, schemaV13, schemaV14, schemaV15, schemaV16, schemaV17, schemaV18, schemaPoller, schemaItems, schemaRunFiles, schemaThreads, schemaSubAgents, schemaPadSummary, schemaPresets, schemaPublished, schemaMachineNotes, schemaStopped, schemaDryCases, schemaCitationMarks, schemaApprovalQuestion, schemaRunDefaults, schemaNoTools, schemaDiscordRuns, schemaStandalonePages, schemaWorkflowPages, schemaRetryQueue, schemaWorkflowLibrary, schemaSuperReviewTokens, schemaWorkflowRunHeadSHA, schemaProviderPoolAndAttribution, schemaAPITokens, schemaMergeReadyIndexes, schemaPerfIndexes, schemaDiscordBots, schemaPRQueueState, schemaPRQueuePostTestRisk, schemaExternalReviews, schemaReviewerStatus, schemaReviewerHardeningAndContribute, schemaReviewerWorkspaceList, schemaInferenceRequests, schemaContributeHardening, schemaReviewerRequestTokenHashPartialUnique, schemaReviewerLeaderboardUnranked, schemaRetentionIndexes}

const schemaV1 = `
CREATE TABLE users (
	id            INTEGER PRIMARY KEY,
	username      TEXT    NOT NULL UNIQUE COLLATE NOCASE,
	display_name  TEXT    NOT NULL DEFAULT '',
	password_hash TEXT    NOT NULL,
	is_admin      INTEGER NOT NULL DEFAULT 0,
	disabled      INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL
);
CREATE TABLE sessions (
	token_hash TEXT    PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	csrf       TEXT    NOT NULL,
	expires_at INTEGER NOT NULL
);
-- A workspace is named after its GitHub repository: owner/repo.
CREATE TABLE workspaces (
	id         INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL UNIQUE COLLATE NOCASE,
	created_at INTEGER NOT NULL
);
CREATE TABLE workspace_members (
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	PRIMARY KEY (workspace_id, user_id)
);
-- Every charter save is a new revision; the highest rev is the current charter.
CREATE TABLE charter_revisions (
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	rev          INTEGER NOT NULL,
	body         TEXT    NOT NULL,
	author_id    INTEGER REFERENCES users(id),
	created_at   INTEGER NOT NULL,
	PRIMARY KEY (workspace_id, rev)
);
-- A workspace's history: one line per thing that happened to it.
CREATE TABLE events (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	actor_id     INTEGER REFERENCES users(id),
	summary      TEXT    NOT NULL,
	created_at   INTEGER NOT NULL
);
CREATE INDEX events_by_workspace ON events(workspace_id, id);
`

// The GitHub user Autobot acts as in a workspace, and that user's token, sealed with the key file
// so that the database alone does not reveal it.
const schemaV2 = `
CREATE TABLE workspace_github (
	workspace_id INTEGER PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
	login        TEXT    NOT NULL,
	token        BLOB    NOT NULL,
	saved_by     INTEGER REFERENCES users(id),
	saved_at     INTEGER NOT NULL
);
`

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this binary knows (%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("schema migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// now is the clock, in Unix seconds. Tests may replace it.
var now = func() int64 { return time.Now().Unix() }

func addEvent(q querier, workspaceID int64, actor *User, summary string) error {
	var actorID any
	if actor != nil {
		actorID = actor.ID
	}
	_, err := q.Exec(`INSERT INTO events (workspace_id, actor_id, summary, created_at) VALUES (?, ?, ?, ?)`,
		workspaceID, actorID, summary, now())
	return err
}

// Donated test machines and the test runs on them. A machine's agent signs in with a token that
// is shown once when the machine is added; only its hash is kept.
const schemaV3 = `
CREATE TABLE machines (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	name         TEXT    NOT NULL,
	token_hash   TEXT    NOT NULL UNIQUE,
	revoked      INTEGER NOT NULL DEFAULT 0,
	created_by   INTEGER REFERENCES users(id),
	created_at   INTEGER NOT NULL
);
CREATE TABLE test_runs (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	machine_id   INTEGER NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
	started_by   INTEGER REFERENCES users(id),
	script       TEXT    NOT NULL,            -- the bash script the job runs
	ref          TEXT    NOT NULL DEFAULT '', -- the branch, tag or commit asked for
	commit_sha   TEXT    NOT NULL DEFAULT '', -- the commit checked out, or '' for none
	gpus         INTEGER NOT NULL,
	timeout_sec  INTEGER NOT NULL,
	state        TEXT    NOT NULL,            -- queued, running, passed, failed, error
	cancel       INTEGER NOT NULL DEFAULT 0,  -- someone asked to stop it
	output       TEXT    NOT NULL DEFAULT '',
	summary      TEXT    NOT NULL DEFAULT '', -- one line on how it ended
	created_at   INTEGER NOT NULL,
	started_at   INTEGER,
	ended_at     INTEGER
);
CREATE INDEX test_runs_by_machine ON test_runs(machine_id, id);
`

// A run of a private repository gets its code through Autobot, which holds the token; any other
// run's connector downloads straight from GitHub.
const schemaV4 = `
ALTER TABLE test_runs ADD COLUMN private INTEGER NOT NULL DEFAULT 0;
`

// The LLM inference providers Autobot may call, and the models it may use from each. The API key is
// sealed with the key file like a GitHub token; auth names how Autobot signs in (only api_key so far).
const schemaV5 = `
CREATE TABLE providers (
	id         INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL UNIQUE COLLATE NOCASE,
	kind       TEXT    NOT NULL,                -- openai (any OpenAI-compatible API) or anthropic
	endpoint   TEXT    NOT NULL,
	auth       TEXT    NOT NULL DEFAULT 'api_key',
	api_key    BLOB    NOT NULL DEFAULT x'',    -- sealed; empty when there is no key
	created_by INTEGER REFERENCES users(id),
	updated_at INTEGER NOT NULL
);
CREATE TABLE provider_models (
	provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
	model_id    TEXT    NOT NULL,
	PRIMARY KEY (provider_id, model_id)
);
`

// A provider belongs to the user who pays for it, who lends it to workspaces. Names need only be
// unique per owner. API keys are the only sign-in, so the auth column goes. SQLite cannot change a
// table's constraints, so providers and provider_models are rebuilt (models first, so dropping the
// old providers table cascades nothing).
const schemaV6 = `
CREATE TABLE providers_new (
	id         INTEGER PRIMARY KEY,
	owner_id   INTEGER NOT NULL REFERENCES users(id),
	name       TEXT    NOT NULL COLLATE NOCASE,
	kind       TEXT    NOT NULL,
	endpoint   TEXT    NOT NULL,
	api_key    BLOB    NOT NULL DEFAULT x'',
	updated_at INTEGER NOT NULL,
	UNIQUE (owner_id, name)
);
INSERT INTO providers_new (id, owner_id, name, kind, endpoint, api_key, updated_at)
	SELECT id, COALESCE(created_by, (SELECT min(id) FROM users WHERE is_admin = 1)), name, kind, endpoint, api_key, updated_at
	FROM providers;
CREATE TABLE provider_models_new (
	provider_id INTEGER NOT NULL REFERENCES providers_new(id) ON DELETE CASCADE,
	model_id    TEXT    NOT NULL,
	PRIMARY KEY (provider_id, model_id)
);
INSERT INTO provider_models_new SELECT provider_id, model_id FROM provider_models;
DROP TABLE provider_models;
DROP TABLE providers;
ALTER TABLE providers_new RENAME TO providers;
ALTER TABLE provider_models_new RENAME TO provider_models;
-- The workspaces each provider is lent to.
CREATE TABLE provider_loans (
	provider_id  INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	PRIMARY KEY (provider_id, workspace_id)
);
`

// Case files: one per issue or pull request, a Markdown log of findings. Writers add to it in
// contributions: a draft its author may revise until it is finalized, when it is appended to the
// file and becomes immutable, with the lines it occupies recorded. People may edit the file
// directly; each such edit is recorded with a note of the lines it changed. The uuid is what the
// case is shared by: random, unguessable, never listed.
const schemaV7 = `
CREATE TABLE cases (
	uuid         TEXT    PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	number       INTEGER NOT NULL,
	kind         TEXT    NOT NULL,            -- pr or issue
	title        TEXT    NOT NULL,
	contents     TEXT    NOT NULL,
	version      INTEGER NOT NULL DEFAULT 1,  -- goes up with every change, for edit conflicts
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	UNIQUE (workspace_id, number)
);
CREATE TABLE case_contributions (
	id           INTEGER PRIMARY KEY,
	case_uuid    TEXT    NOT NULL REFERENCES cases(uuid) ON DELETE CASCADE,
	author       TEXT    NOT NULL,            -- a person's name, an agent's, or Autobot
	kind         TEXT    NOT NULL,            -- system, agent, human (later: compact)
	draft        TEXT    NOT NULL DEFAULT '', -- an open contribution's text, not yet in the file
	note         TEXT    NOT NULL DEFAULT '', -- a human edit: which lines it changed
	start_line   INTEGER,                     -- the lines a finalized contribution was appended as
	end_line     INTEGER,
	started_at   INTEGER NOT NULL,
	finalized_at INTEGER
);
CREATE INDEX case_contributions_by_case ON case_contributions(case_uuid, id);
`

// A machine can be taken offline for a while without removing it: it gets no new runs.
const schemaV8 = `
ALTER TABLE machines ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
`

// A workspace's workflows, one per kind (pr, issue): the canvas as JSON (nodes with their settings,
// and links), checked by package workflow before it is stored.
const schemaV9 = `
CREATE TABLE workflows (
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind         TEXT    NOT NULL,
	graph        TEXT    NOT NULL,
	version      INTEGER NOT NULL,
	updated_by   INTEGER REFERENCES users(id),
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (workspace_id, kind)
);
`

// What a provider's endpoint was found to serve besides its kind's own API: the decision routes
// /decisions and /systemone, and when it was last asked (0: never).
const schemaV10 = `
ALTER TABLE providers ADD COLUMN decisions_route INTEGER NOT NULL DEFAULT 0;
ALTER TABLE providers ADD COLUMN systemone_route INTEGER NOT NULL DEFAULT 0;
ALTER TABLE providers ADD COLUMN routes_checked  INTEGER NOT NULL DEFAULT 0;
`

// Agent runs: one run of an agent block, a test from the canvas or (later) a workflow's. The run
// keeps a small summary (plan, outcome, report, tokens); its conversation is one row per message,
// gzipped and written once, so a long run is neither rewritten every turn nor stored uncompressed.
const schemaV11 = `
CREATE TABLE agent_runs (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind         TEXT    NOT NULL,
	node_id      TEXT    NOT NULL,
	node_name    TEXT    NOT NULL,
	item         INTEGER NOT NULL DEFAULT 0,
	test         INTEGER NOT NULL DEFAULT 0,
	model        TEXT    NOT NULL,
	status       TEXT    NOT NULL,
	summary      TEXT    NOT NULL DEFAULT '{}',
	started_by   INTEGER REFERENCES users(id),
	started_at   INTEGER NOT NULL,
	finished_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX agent_runs_node ON agent_runs (workspace_id, kind, node_id, item);
CREATE TABLE agent_messages (
	run_id INTEGER NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
	seq    INTEGER NOT NULL,
	body   BLOB    NOT NULL,
	PRIMARY KEY (run_id, seq)
);
`

// A workspace's Discord channels, each a webhook. The webhook's address is its secret (anyone with
// it can post to the channel), so it is sealed like a key; its id is kept in the clear to show.
const schemaV12 = `
CREATE TABLE discord_channels (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	name         TEXT    NOT NULL,
	webhook_id   TEXT    NOT NULL,
	webhook      BLOB    NOT NULL,
	added_by     INTEGER REFERENCES users(id),
	added_at     INTEGER NOT NULL,
	UNIQUE (workspace_id, name)
);
`

// The Discord webhook channels of schemaV12 are gone: Discord is reached through a bot instead
// (Derek, 2026-11-23), which can post into a case's forum post, show buttons and read mentions.
const schemaV13 = `DROP TABLE discord_channels;`

// Workflow runs: one run of a workflow on one pull request or issue, from one event node. The run
// keeps the workflow as it was when it started (later edits do not change a run under way), and
// each step's state, port and output as it goes, so a run can be read back, and later resumed.
// A case's values are its steps' output tags: one value per name, replaced by every write.
const schemaV14 = `
CREATE TABLE workflow_runs (
	id           INTEGER PRIMARY KEY,
	workspace_id INTEGER NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind         TEXT    NOT NULL,
	event_node   TEXT    NOT NULL,
	item         INTEGER NOT NULL,
	dry_run      INTEGER NOT NULL DEFAULT 0,
	graph        TEXT    NOT NULL,
	status       TEXT    NOT NULL,
	note         TEXT    NOT NULL DEFAULT '',
	started_by   INTEGER REFERENCES users(id),
	started_at   INTEGER NOT NULL,
	finished_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX workflow_runs_item ON workflow_runs (workspace_id, kind, item);
CREATE TABLE workflow_steps (
	run_id      INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
	node_id     TEXT    NOT NULL,
	status      TEXT    NOT NULL,
	port        TEXT    NOT NULL DEFAULT '',
	output      TEXT    NOT NULL DEFAULT '',
	error       TEXT    NOT NULL DEFAULT '',
	agent_run   INTEGER NOT NULL DEFAULT 0,
	started_at  INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (run_id, node_id)
);
CREATE TABLE case_values (
	case_uuid  TEXT    NOT NULL REFERENCES cases(uuid) ON DELETE CASCADE,
	name       TEXT    NOT NULL,
	value      TEXT    NOT NULL,
	node_id    TEXT    NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (case_uuid, name)
);
`

// A session is a test run that holds its machine open for an agent: the connector starts the
// container with the code and keeps it, and Autobot sends it commands until the run is closed.
const schemaV15 = `
ALTER TABLE test_runs ADD COLUMN session INTEGER NOT NULL DEFAULT 0;
`

// Settings of the whole instance, by name, such as the hosts providers may use on the local network.
const schemaV16 = `
CREATE TABLE settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// The comment a GitHub Comment node posted on a case's item (the table is no longer used: a block
// always adds a comment); and the forum post of a case on Discord, with its first message (the summary).
const schemaV17 = `
CREATE TABLE github_comments (
	case_uuid  TEXT    NOT NULL REFERENCES cases(uuid) ON DELETE CASCADE,
	node_id    TEXT    NOT NULL,
	comment_id INTEGER NOT NULL,
	url        TEXT    NOT NULL,
	PRIMARY KEY (case_uuid, node_id)
);
CREATE TABLE discord_posts (
	case_uuid  TEXT PRIMARY KEY REFERENCES cases(uuid) ON DELETE CASCADE,
	thread_id  TEXT NOT NULL,
	summary_id TEXT NOT NULL
);
`

// Approvals: a Human Approval step's request, waiting for a person (on Discord, or on the run's
// page) or for its time limit. Its status changes once, from pending, and the first answer wins.
const schemaV18 = `
CREATE TABLE approvals (
	id         INTEGER PRIMARY KEY,
	run_id     INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
	node_id    TEXT    NOT NULL,
	request    TEXT    NOT NULL,
	status     TEXT    NOT NULL DEFAULT 'pending',
	channel    TEXT    NOT NULL DEFAULT '',
	message    TEXT    NOT NULL DEFAULT '',
	decided_by TEXT    NOT NULL DEFAULT '',
	decided_on TEXT    NOT NULL DEFAULT '',
	decided_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL,
	UNIQUE (run_id, node_id)
);
`
