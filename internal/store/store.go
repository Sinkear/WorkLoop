// Package store is the SQLite persistence layer.
//
// Single-file SQLite (WAL mode) at $WORKLOOP_HOME/workloop.db by default
// (~/.workloop/workloop.db when WORKLOOP_HOME is unset).
// Schema is applied on Open via schema.sql (CREATE TABLE IF NOT EXISTS) —
// no migration tool for now.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sinkear/workloop/internal/paths"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Store wraps the SQLite handle.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the SQLite database at path and applies
// the schema. If path is empty, defaults to $WORKLOOP_HOME/workloop.db.
func Open(path string) (*Store, error) {
	if path == "" {
		path = paths.DB()
	}
	if path != ":memory:" {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}

	// DSN pragmas apply to every pooled connection. foreign_keys,
	// journal_mode, and busy_timeout are per-connection in SQLite, so setting
	// them in schema.sql only affects the one connection that runs it — pooled
	// connections would silently get foreign_keys=0 and busy_timeout=0. The
	// DSN form modernc.org/sqlite supports is ?_pragma=name(value).
	// busy_timeout=5000: when two writes collide (rare under WAL), block up to
	// 5s for the lock instead of returning SQLITE_BUSY immediately — without
	// this, concurrent task handlers persisting messages get (5) SQLITE_BUSY.
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Single writer + many readers is fine for SQLite WAL; one connection
	// for writes keeps the model simple. Pool a few for concurrent reads.
	db.SetMaxOpenConns(8)
	if path == ":memory:" {
		// An in-memory database is PER-CONNECTION in SQLite — a pool would
		// fragment the schema across connections ("no such table" on queries
		// that land on a different connection than the one that ran the
		// schema). Tests only: pin a single connection.
		db.SetMaxOpenConns(1)
	}

	// Historical DBs named every project foreign key domain_id. Rename them
	// BEFORE schema.sql runs: the fresh schema creates indexes on project_id,
	// and an old table still carrying domain_id would make those fail.
	if err := migrateLegacyProjectColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate legacy project columns: %w", err)
	}
	// A short-lived dev schema had BOTH columns on project_asset_version
	// (domain_id NOT NULL + UNIQUE(domain_id,version), plus project_id).
	// Copying alone leaves the old NOT NULL/unique constraints active, so
	// every new promotion would fail. Rebuild that one table when mixed.
	if err := rebuildMixedProjectAssetVersion(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("rebuild mixed project_asset_version: %w", err)
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	// agent.runtime_id used to be a NOT NULL FK to runtime(id). Built-in
	// agents are seeded before any runtime exists, so the runtime became
	// optional ('' = not configured yet) and the four global roles gained a
	// builtin_role marker. The old table cannot be altered in place (SQLite
	// cannot drop a column constraint), so rebuild it once on legacy DBs.
	if err := migrateAgentRuntimeOptional(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate agent runtime optional: %w", err)
	}

	// blueprints gained an owning squad in Phase B. The old table has an
	// inline UNIQUE(name), which SQLite cannot drop with ALTER TABLE; rebuild
	// it before the generic ADD COLUMN loop (the loop also cannot express a
	// table rebuild). Fresh DBs already have the column and skip this.
	if err := migrateBlueprintOwnership(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate blueprint ownership: %w", err)
	}

	// project_squad is the collaboration relation (squad works for project),
	// separate from connection (repo webhook binding). Existing connections
	// and the legacy domain assignee columns are seeded once; INSERT OR IGNORE
	// keeps this idempotent and preserves an explicit membership's timestamp.
	if err := backfillProjectSquads(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("backfill project squads: %w", err)
	}

	// Migrations: ALTER TABLE ADD COLUMN has no IF NOT EXISTS in SQLite, so a
	// repeated Open on an existing DB errors on "duplicate column." Each
	// migration is best-effort — ignore the duplicate error, execute the rest.
	// The goal_id column and its index are in the migration (not schema.sql)
	// because CREATE TABLE IF NOT EXISTS does not alter an existing table —
	// an index on the missing column would fail on the old DB before the
	// ALTER runs.
	for _, mig := range []string{
		`ALTER TABLE team_import ADD COLUMN goal_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_team_import_goal ON team_import(goal_id)`,
		// M4-B PR pull (GitCode PR → goal): the PR handler reuses the issue
		// tracking's repo/provider — only the assignee side is new.
		`ALTER TABLE domain ADD COLUMN pull_assignee TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE domain ADD COLUMN pull_assignee_type TEXT NOT NULL DEFAULT 'agent'`,
		// Repo-level webhook secret ('' = fall back to the platform secret).
		// The webhook_delivery table comes from schema.sql; only its indexes
		// need migrating here for DBs created before the table existed.
		`ALTER TABLE domain ADD COLUMN webhook_secret TEXT NOT NULL DEFAULT ''`,
		// Project-level acceptance mode ('' = unset → goals default to hitl).
		// Repo webhook/poll goals inherit it when set.
		`ALTER TABLE domain ADD COLUMN acceptance_level TEXT NOT NULL DEFAULT ''`,
		// Scratch projects can carry a pinned materials source (a benchmark/
		// case repo). JSON: {git_url, ref, path}. Repo domains keep ''.
		`ALTER TABLE domain ADD COLUMN materials TEXT NOT NULL DEFAULT ''`,
		// Artifact snapshots are catalogued at the project (domain) level so a
		// project can browse every goal's deliverables. The column is named
		// project_id: UI vocabulary wins at this boundary. Fresh DBs get it
		// from schema.sql; older DBs are renamed by migrateLegacyProjectColumns.
		`ALTER TABLE run_artifact ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_run_artifact_project ON run_artifact(project_id, created_at)`,
		// Promoted project assets are project-scoped too (same rename rule).
		`ALTER TABLE project_asset_version ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_project_asset_version_project ON project_asset_version(project_id, version)`,
		`CREATE INDEX IF NOT EXISTS idx_webhook_delivery_domain ON webhook_delivery(project_id, received_at)`,
		`CREATE INDEX IF NOT EXISTS idx_webhook_delivery_repo ON webhook_delivery(repo, received_at)`,
		// Per-connection webhook routing: one delivery row can now name the
		// connection it was routed to ('' = legacy /webhooks/{provider} path).
		// The column lives in the migration (not schema.sql) for the same
		// reason as goal_id above: an index on a missing column would fail on
		// an old DB before the ALTER runs.
		`ALTER TABLE webhook_delivery ADD COLUMN connection_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_webhook_delivery_connection ON webhook_delivery(connection_id, received_at)`,
		// Per-connection goal dedupe: the same external issue/PR may be
		// ingested by several repo connections (each with its own squad and
		// webhook secret), so a source ref is no longer globally unique —
		// uniqueness is (source_ref, connection_id). connection_id lives in
		// the migration because the index references it and schema.sql runs
		// before the ALTER on an old DB.
		`ALTER TABLE goal ADD COLUMN connection_id TEXT NOT NULL DEFAULT ''`,

		// RSI (self-improvement): per-goal execution mode + capture knobs.
		// Columns live in the migration for the same reason as
		// connection_id — an old DB gains them before any index/query runs.
		`ALTER TABLE goal ADD COLUMN execution_mode TEXT NOT NULL DEFAULT 'infer'`,
		`ALTER TABLE goal ADD COLUMN content_capture TEXT NOT NULL DEFAULT 'redacted'`,
		`ALTER TABLE goal ADD COLUMN budget_usd REAL NOT NULL DEFAULT 2`,
		`ALTER TABLE goal ADD COLUMN sample_rate REAL NOT NULL DEFAULT 1`,
		// Internal-only execution authority: '' = ordinary goal, probe = a
		// platform-created probe/judge/proposer goal, train = the outer Loop
		// execution goal. It is never decoded from a public goal payload.
		`ALTER TABLE goal ADD COLUMN execution_context TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_goal_execution_context ON goal(execution_context, status)`,
		// Old probe rows used these source refs to stay off the human board
		// before execution_context existed. Backfill the same rows so the
		// isolation survives the migration.
		`UPDATE goal SET execution_context='probe'
		   WHERE COALESCE(execution_context,'')=''
		     AND (source_ref LIKE 'rsi:training:%'
		       OR source_ref = 'rsi:training'
		       OR source_ref LIKE 'rsi:judge:%')`,
		// Current Loop round direction (2026-12-04): where this round leans.
		`ALTER TABLE goal ADD COLUMN iteration_focus TEXT NOT NULL DEFAULT ''`,
		// Per-run usage capture (Loop 工作台 cost page): the ACP usage_update
		// snapshot lands on the run row. Largest observed context wins (the
		// fill grows within a session); cost is overwritten with the latest
		// cumulative total, so the page reads the final spend.
		`ALTER TABLE run ADD COLUMN context_used INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN context_size INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN cost_usd REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN cost_currency TEXT NOT NULL DEFAULT ''`,
		// Handoff snapshot (A-alternative + B, 决策 6-6 延伸): the machine's
		// repo-relative dirty/changed list captured when a writable run is cut
		// or fails before commit. '' = old rows / no capture.
		`ALTER TABLE run ADD COLUMN worktree_snapshot TEXT NOT NULL DEFAULT ''`,
		// Token accounting for the Loop 工作台 cost page (2026-12): exact
		// end-turn counters when the agent reports PromptResponse.usage, plus
		// an accumulated context-occupancy estimate for agents that only
		// emit usage_update.used. See schema.sql for the semantics.
		`ALTER TABLE run ADD COLUMN tokens_in INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN tokens_out INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN tokens_total INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE run ADD COLUMN tokens_est INTEGER NOT NULL DEFAULT 0`,
		// Workflow ownership (Phase B, WEB-IA-REDESIGN.md D1/D5): a squad's
		// default workflow id. '' = none → tasks auto-decompose. New column
		// only; the blueprint table rebuild above lives outside this loop.
		`ALTER TABLE squad ADD COLUMN default_workflow_id TEXT NOT NULL DEFAULT ''`,
		// W-RSI (2026-11-08): workflow-level observation replaces span-level
		// trace. Sub-goal gains declared dependencies; rsi_report freezes the
		// orchestration graph; trace_span is retired outright.
		`ALTER TABLE sub_goal ADD COLUMN depends_on TEXT NOT NULL DEFAULT '[]'`,
		// Gating liveness + anchor (2026-11-14): a gated sub-goal's dispatch
		// comment id is persisted at creation so the run released LATER by
		// wakeDependentsTx can still carry the causal anchor as its
		// trigger_comment_id (without the column the wake path had to pass "",
		// and the report comment lost its dispatch parent). Old rows read ''.
		`ALTER TABLE sub_goal ADD COLUMN dispatch_comment_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rsi_report ADD COLUMN workflow_json TEXT NOT NULL DEFAULT '{}'`,
		// training_session: span counters retire with trace_span; workflow
		// summary columns take their place. Old trace_count/cost_usd columns
		// stay in existing DBs as dead weight (SQLite has no DROP COLUMN in
		// the SQLite versions we target).
		`ALTER TABLE training_session ADD COLUMN node_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE training_session ADD COLUMN critical_path_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE training_session ADD COLUMN parallel_speedup REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE training_session ADD COLUMN finding_count INTEGER NOT NULL DEFAULT 0`,
		// Agent-led RSI: every triggered analysis gets an analysis run before
		// the session can become ready. Old rows keep '' (rules-only/legacy).
		`ALTER TABLE training_session ADD COLUMN analysis_state TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE training_session ADD COLUMN analysis_run_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE training_session ADD COLUMN analysis_decision TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rsi_finding ADD COLUMN source TEXT NOT NULL DEFAULT 'rule'`,
		// Eval suites (RSI-SCOPE-2026-12 P1): columns on the two RSI ledgers.
		// The tables live in schema.sql; an old DB keeps its rows and gains
		// these columns with empty defaults.
		`ALTER TABLE eval_suite ADD COLUMN blueprint_version_id TEXT NOT NULL DEFAULT ''`,
		// Phase E follow-up: suites follow the squad that owns the pinned
		// workflow. The column + index live in the migration so an old DB gains
		// the column before the index is created.
		`ALTER TABLE eval_suite ADD COLUMN squad_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_eval_suite_squad ON eval_suite(squad_id, created_at)`,
		`ALTER TABLE training_session ADD COLUMN eval_suite_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE training_session ADD COLUMN round_no INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE training_session ADD COLUMN patch_status TEXT NOT NULL DEFAULT 'none'`,
		`ALTER TABLE rsi_round ADD COLUMN suite_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE rsi_round ADD COLUMN quality_delta_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE rsi_round ADD COLUMN convergence_state TEXT NOT NULL DEFAULT 'none'`,
		`ALTER TABLE rsi_round ADD COLUMN rejected_novel_count INTEGER NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_eval_run_version ON eval_run(blueprint_version_id)`,
		`ALTER TABLE eval_run ADD COLUMN round_no INTEGER NOT NULL DEFAULT 0`,
		`DROP INDEX IF EXISTS uq_eval_run_point`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_eval_run_point_round ON eval_run(suite_id, case_id, blueprint_version_id, phase, repeat_idx, round_no)`,
		`DROP TABLE IF EXISTS trace_span`,
		// Insight panel (2026-11-08): the optimization-round ledger replaces
		// the never-written v1 snapshot table — trend data derives from rounds.
		`DROP TABLE IF EXISTS rsi_metric_snapshot`,
		`CREATE TABLE IF NOT EXISTS rsi_round (
		    id               TEXT PRIMARY KEY,
		    session_id       TEXT NOT NULL REFERENCES training_session(id),
		    goal_id          TEXT NOT NULL,
		    round_no         INTEGER NOT NULL,
		    trigger          TEXT NOT NULL DEFAULT 'terminal',
		    metrics_json     TEXT NOT NULL DEFAULT '{}',
		    baseline_json    TEXT NOT NULL DEFAULT '{}',
		    delta_json       TEXT NOT NULL DEFAULT '{}',
		    finding_count    INTEGER NOT NULL DEFAULT 0,
		    critical_count   INTEGER NOT NULL DEFAULT 0,
		    top_category     TEXT NOT NULL DEFAULT '',
		    top_title        TEXT NOT NULL DEFAULT '',
		    findings_json    TEXT NOT NULL DEFAULT '[]',
		    summary          TEXT NOT NULL DEFAULT '',
		    narrative        TEXT NOT NULL DEFAULT '',
		    created_at       TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_rsi_round_session ON rsi_round(session_id, round_no)`,
		`CREATE INDEX IF NOT EXISTS idx_rsi_round_goal ON rsi_round(goal_id, created_at)`,

		// HITL/HOOTL task category: a goal created by a human/agent defaults
		// to hitl (the existing human-checkpoint flow); hootl goals finish
		// directly on completion without entering review.
		`ALTER TABLE goal ADD COLUMN category TEXT NOT NULL DEFAULT 'hitl'`,
		// A schedule clones its category onto every fired goal.
		`ALTER TABLE schedule ADD COLUMN category TEXT NOT NULL DEFAULT 'hitl'`,
		// Remote skill source (git repo binding). Tokens are stored like the
		// domain.git_credentials column (single-user daemon, local SQLite).
		`ALTER TABLE skill ADD COLUMN repo_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN repo_provider TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN repo_branch TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN repo_path TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN repo_token TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN last_synced_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN last_sync_action TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN last_remote_sha TEXT NOT NULL DEFAULT ''`,
		// Content fingerprint of the last-synced file set: compare uses it to
		// tell which side moved since the last sync (the diff shape cannot).
		`ALTER TABLE skill ADD COLUMN last_sync_digest TEXT NOT NULL DEFAULT ''`,
		// Hook params (flat {string:string}). schema.sql carries the columns
		// for fresh DBs; these ALTERs retrofit DBs whose hook tables were
		// created before params existed. hook_binding.params is the
		// binding-level override; hook.params holds the defaults.
		`ALTER TABLE hook ADD COLUMN params TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE hook_binding ADD COLUMN params TEXT NOT NULL DEFAULT '{}'`,
		`DROP INDEX IF EXISTS uq_goal_source_ref`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_goal_source_ref_conn ON goal(source_ref, connection_id) WHERE source_ref != ''`,

		// Blueprint Phase A (docs/BLUEPRINT-PROPOSAL.md §5): serialized
		// orchestration authority. goal.blueprint_version_id pins the spec
		// version a goal runs ('' = infer mode, unchanged semantics); the
		// three tables mirror schema.sql for old DBs (double-idempotent:
		// schema.sql CREATE IF NOT EXISTS + this list).
		`ALTER TABLE goal ADD COLUMN blueprint_version_id TEXT NOT NULL DEFAULT ''`,
		// Phase B (proposal §11.5): the squad whose roster this work item's
		// runs are briefed with ('' = fall back to the goal's own squad).
		`ALTER TABLE sub_goal ADD COLUMN team_squad_id TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS blueprint (
		    id              TEXT PRIMARY KEY,
		    name            TEXT NOT NULL UNIQUE,
		    description     TEXT NOT NULL DEFAULT '',
		    created_by_type TEXT NOT NULL DEFAULT 'human',
		    created_by_id   TEXT NOT NULL DEFAULT '',
		    created_at      TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS blueprint_version (
		    id           TEXT PRIMARY KEY,
		    blueprint_id TEXT NOT NULL REFERENCES blueprint(id) ON DELETE CASCADE,
		    version      INTEGER NOT NULL,
		    content      TEXT NOT NULL,
		    content_hash TEXT NOT NULL,
		    status       TEXT NOT NULL DEFAULT 'draft',
		    changelog    TEXT NOT NULL DEFAULT '',
		    created_at   TEXT NOT NULL,
		    UNIQUE(blueprint_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS blueprint_node (
		    id              TEXT PRIMARY KEY,
		    goal_id         TEXT NOT NULL REFERENCES goal(id) ON DELETE CASCADE,
		    node_key        TEXT NOT NULL,
		    parent_key      TEXT NOT NULL DEFAULT '',
		    node_type       TEXT NOT NULL,
		    sub_goal_id     TEXT NOT NULL DEFAULT '',
		    state           TEXT NOT NULL DEFAULT 'pending',
		    resolved_config TEXT NOT NULL DEFAULT '',
		    created_at      TEXT NOT NULL,
		    UNIQUE(goal_id, node_key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_blueprint_node_goal ON blueprint_node(goal_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_blueprint_node_sub_goal ON blueprint_node(sub_goal_id)`,
		// Sweep indexes (2026-12-03): the verify-integrity sweep and the
		// gate-timeout sweep both filter on a state the ordinary goal/sub-goal
		// indexes do not cover, so each pass was a full table SCAN. Partial
		// indexes keep the write cost to the rows the sweeps actually read.
		`CREATE INDEX IF NOT EXISTS idx_blueprint_node_held_gate ON blueprint_node(node_type, state) WHERE node_type='gate' AND state='running'`,
		`CREATE INDEX IF NOT EXISTS idx_sub_goal_verifying ON sub_goal(status) WHERE status='verifying'`,

		// Phase B-2.1 (proposal §11.8): per-squad role vocabulary registry.
		// Mirrors schema.sql for old DBs; zero rows = free-text roles kept
		// (template apply / team import / legacy squads unchanged).
		`CREATE TABLE IF NOT EXISTS squad_role (
		    id          TEXT PRIMARY KEY,
		    squad_id    TEXT NOT NULL REFERENCES squad(id) ON DELETE CASCADE,
		    name        TEXT NOT NULL,
		    description TEXT NOT NULL DEFAULT '',
		    created_at  TEXT NOT NULL,
		    UNIQUE(squad_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_squad_role_squad ON squad_role(squad_id, name)`,

		// Models-refresh connectivity health (probe_status). The catalog probe
		// alone cannot tell that the provider endpoint is down; the daemon now
		// persists the outcome of a minimal prompt so the UI can flag it.
		`ALTER TABLE runtime ADD COLUMN probe_status TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runtime ADD COLUMN probe_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runtime ADD COLUMN probe_at TEXT NOT NULL DEFAULT ''`,

		// Phase C (proposal §12): blueprint patch proposals + infer shape
		// signatures. Mirrors schema.sql for old DBs.
		`CREATE TABLE IF NOT EXISTS blueprint_proposal (
		    id                 TEXT PRIMARY KEY,
		    blueprint_id       TEXT NOT NULL REFERENCES blueprint(id) ON DELETE CASCADE,
		    base_version_id    TEXT NOT NULL REFERENCES blueprint_version(id),
		    title              TEXT NOT NULL,
		    hypothesis         TEXT NOT NULL DEFAULT '',
		    expected_metric    TEXT NOT NULL DEFAULT '',
		    expected_direction TEXT NOT NULL DEFAULT '',
		    patches_json       TEXT NOT NULL DEFAULT '[]',
		    finding_id         TEXT NOT NULL DEFAULT '',
		    status             TEXT NOT NULL DEFAULT 'pending',
		    applied_version_id TEXT NOT NULL DEFAULT '',
		    decided_at         TEXT NOT NULL DEFAULT '',
		    decided_by_type    TEXT NOT NULL DEFAULT '',
		    decided_by_id      TEXT NOT NULL DEFAULT '',
		    created_by_type    TEXT NOT NULL DEFAULT 'human',
		    created_by_id      TEXT NOT NULL DEFAULT '',
		    created_at         TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_blueprint_proposal_bp ON blueprint_proposal(blueprint_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_blueprint_proposal_status ON blueprint_proposal(status, created_at)`,
		`CREATE TABLE IF NOT EXISTS infer_shape (
		    id         TEXT PRIMARY KEY,
		    goal_id    TEXT NOT NULL,
		    project_id  TEXT NOT NULL DEFAULT '',
		    squad_id   TEXT NOT NULL DEFAULT '',
		    signature  TEXT NOT NULL,
		    skeleton   TEXT NOT NULL DEFAULT '',
		    node_count INTEGER NOT NULL DEFAULT 0,
		    drafted    INTEGER NOT NULL DEFAULT 0,
		    created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_infer_shape_domain ON infer_shape(project_id, created_at)`,
		`ALTER TABLE infer_shape ADD COLUMN skeleton TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE infer_shape ADD COLUMN drafted INTEGER NOT NULL DEFAULT 0`,

		// Platform built-in skills (2026-11-20): title is the human-facing
		// display name from SKILL.md frontmatter; builtin=1 marks a skill
		// shipped inside the daemon binary (re-seeded every boot, attached to
		// the steward, delete-refused). Both columns live in schema.sql for
		// fresh DBs; these ALTERs retrofit existing ones.
		`ALTER TABLE skill ADD COLUMN title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skill ADD COLUMN builtin INTEGER NOT NULL DEFAULT 0`,

		// Runtime model detection (2026-11-21): the CLI's model list and its
		// last successful detection time. Both columns live in schema.sql for
		// fresh DBs; these ALTERs retrofit existing ones.
		`ALTER TABLE runtime ADD COLUMN models TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE runtime ADD COLUMN models_at TEXT NOT NULL DEFAULT ''`,

		// Machine-round timing (2026-11-24, issue #13 / D2): the machine gate
		// runs inside the daemon on the owner run's window, so a机器 round had
		// no separable verification time and verify_overhead was a hard 0.
		// verify_ms is the pre-wired timing slot (phase 2 fills it; 0 = not
		// timed) and machine_run_id names the run the gate judged — the empty
		// verifier_run_id stays the machine-round schema marker, unchanged.
		// Both columns live in schema.sql for fresh DBs and here for old ones.
		`ALTER TABLE verification_result ADD COLUMN verify_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE verification_result ADD COLUMN machine_run_id TEXT NOT NULL DEFAULT ''`,

		// Phase C (WEB-IA-REDESIGN §8.9 / D3): a schedule is a goal template, so
		// it gains the workflow pin + analysis axis the fired goal needs. The
		// pin is written at SAVE time (never resolved at fire time) so a weekly
		// run keeps a comparable topology. Defaults keep every existing row on
		// the old behavior: no workflow, analysis off.
		`ALTER TABLE schedule ADD COLUMN blueprint_version_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE schedule ADD COLUMN execution_mode TEXT NOT NULL DEFAULT 'infer'`,
		`ALTER TABLE schedule ADD COLUMN content_capture TEXT NOT NULL DEFAULT 'redacted'`,
		`ALTER TABLE schedule ADD COLUMN sample_rate REAL NOT NULL DEFAULT 1`,
		`ALTER TABLE schedule ADD COLUMN budget_usd REAL NOT NULL DEFAULT 2`,

		// Phase C (§8.8): attribution snapshots on the review so it stays
		// attached to its workflow/squad after the goal or version is gone.
		// Old sessions stay '' (history bucket — not backfilled); the read
		// paths fall back to the goal's pin so a legacy review still renders.
		`ALTER TABLE training_session ADD COLUMN squad_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE training_session ADD COLUMN blueprint_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE training_session ADD COLUMN blueprint_version_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_training_session_owner ON training_session(squad_id, blueprint_id, started_at)`,
	} {
		if _, err := db.Exec(mig); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migration %q: %w", mig, err)
		}
	}

	if err := backfillEvalSuiteSquads(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("backfill eval suite squads: %w", err)
	}

	return &Store{db: db}, nil
}

// backfillProjectSquads seeds project_squad from the two older ways a squad
// could be associated with a project: a repo connection and the legacy
// domain.issue_assignee / pull_assignee columns. It never removes rows, so an
// explicit "加入项目" survives later connection edits.
func backfillProjectSquads(db *sql.DB) error {
	stmts := []string{
		`INSERT OR IGNORE INTO project_squad (project_id, squad_id, created_at)
		 SELECT project_id, squad_id, created_at FROM connection WHERE squad_id != '' AND project_id != ''`,
		`INSERT OR IGNORE INTO project_squad (project_id, squad_id, created_at)
		 SELECT id, issue_assignee, created_at FROM domain
		 WHERE issue_assignee != '' AND issue_assignee_type = 'squad'`,
		`INSERT OR IGNORE INTO project_squad (project_id, squad_id, created_at)
		 SELECT id, pull_assignee, created_at FROM domain
		 WHERE pull_assignee != '' AND pull_assignee_type = 'squad'`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// backfillEvalSuiteSquads binds pre-existing suites to the squad that owns
// their pinned workflow. Empty legacy workflows keep squad_id=” and remain
// readable, but new suites are created from a squad-owned workflow.
// legacyProjectTables are the tables whose project foreign key was named
// domain_id before the vocabulary cleanup.
var legacyProjectTables = []string{
	"goal", "schedule", "run", "connection", "project_squad", "infer_shape",
	"webhook_delivery", "eval_suite", "eval_constraint", "run_artifact",
	"project_asset_version",
}

// migrateLegacyProjectColumns renames domain_id -> project_id on old DBs. A
// fresh DB has no tables yet (no-op) and schema.sql creates project_id. If an
// intermediate dev DB has BOTH columns, values are copied and the old column
// is left untouched (harmless, unused) instead of depending on DROP COLUMN.
func migrateLegacyProjectColumns(db *sql.DB) error {
	for _, table := range legacyProjectTables {
		cols, err := tableColumns(db, table)
		if err != nil {
			return err
		}
		if !cols["domain_id"] {
			continue
		}
		if !cols["project_id"] {
			if _, err := db.Exec(`ALTER TABLE ` + table + ` RENAME COLUMN domain_id TO project_id`); err != nil {
				return fmt.Errorf("%s rename: %w", table, err)
			}
			continue
		}
		if _, err := db.Exec(`UPDATE ` + table + ` SET project_id=domain_id WHERE project_id=''`); err != nil {
			return fmt.Errorf("%s copy: %w", table, err)
		}
	}
	return nil
}

// tableColumns returns the column names of one table (empty for a missing
// table; PRAGMA simply yields no rows).
func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// rebuildMixedProjectAssetVersion removes the old domain_id column and its
// UNIQUE constraint from a mixed project_asset_version table by rebuilding it.
// Rows are copied in one transaction; the old value wins only where the new
// column is still empty.
func rebuildMixedProjectAssetVersion(db *sql.DB) error {
	cols, err := tableColumns(db, "project_asset_version")
	if err != nil {
		return err
	}
	if !cols["domain_id"] || !cols["project_id"] {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, _ = tx.Exec(`DROP TABLE IF EXISTS project_asset_version_new`)
	if _, err := tx.Exec(`CREATE TABLE project_asset_version_new (
		id          TEXT PRIMARY KEY,
		project_id  TEXT NOT NULL,
		version     INTEGER NOT NULL,
		artifact_id TEXT NOT NULL DEFAULT '',
		path        TEXT NOT NULL DEFAULT '',
		note        TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL,
		UNIQUE(project_id, version)
	)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO project_asset_version_new
		(id, project_id, version, artifact_id, path, note, created_at)
		SELECT id, COALESCE(NULLIF(project_id,''), domain_id), version, artifact_id, path, note, created_at
		  FROM project_asset_version`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE project_asset_version`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE project_asset_version_new RENAME TO project_asset_version`); err != nil {
		return err
	}
	return tx.Commit()
}

func backfillEvalSuiteSquads(db *sql.DB) error {
	_, err := db.Exec(`
		UPDATE eval_suite
		   SET squad_id = COALESCE((SELECT b.squad_id FROM blueprint b WHERE b.id = eval_suite.blueprint_id), '')
		 WHERE squad_id = ''`)
	return err
}

// migrateAgentRuntimeOptional rebuilds the agent table once, adding
// builtin_role and making runtime_id optional (an empty string means "not
// configured yet"; the old NOT NULL REFERENCES runtime(id) rejected it).
// Foreign keys are disabled on the dedicated connection (PRAGMA is
// per-connection), and the child tables (run/squad/agent_pin) keep referencing
// agent(id) after the rename. The partial unique index lives here rather than
// in schema.sql: an old DB has no builtin_role column until the rebuild, so
// schema.sql's CREATE INDEX would fail before this runs.
func migrateAgentRuntimeOptional(db *sql.DB) error {
	ctx := context.Background()
	var hasCol int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('agent') WHERE name='builtin_role'`).Scan(&hasCol); err != nil {
		return fmt.Errorf("inspect agent columns: %w", err)
	}
	if hasCol == 0 {
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
			return fmt.Errorf("disable foreign keys: %w", err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmts := []string{
			`CREATE TABLE agent_new (
				id              TEXT PRIMARY KEY,
				name            TEXT NOT NULL UNIQUE,
				type            TEXT NOT NULL DEFAULT 'standard',
				builtin_role    TEXT NOT NULL DEFAULT '',
				description     TEXT NOT NULL DEFAULT '',
				runtime_id      TEXT NOT NULL DEFAULT '',
				system_prompt   TEXT NOT NULL DEFAULT '',
				model           TEXT NOT NULL DEFAULT '',
				env             TEXT NOT NULL DEFAULT '{}',
				mcp_servers     TEXT NOT NULL DEFAULT '[]',
				skills          TEXT NOT NULL DEFAULT '[]',
				max_concurrent  INTEGER NOT NULL DEFAULT 1,
				created_at      TEXT NOT NULL
			)`,
			`INSERT INTO agent_new
				(id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at)
			 SELECT id,name,type,'',description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at
			   FROM agent`,
			`DROP TABLE agent`,
			`ALTER TABLE agent_new RENAME TO agent`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_builtin_role ON agent(builtin_role) WHERE builtin_role != ''`,
		}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("rebuild agent: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
			return fmt.Errorf("restore foreign keys: %w", err)
		}
		return nil
	}
	if _, err := db.ExecContext(ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_builtin_role ON agent(builtin_role) WHERE builtin_role != ''`); err != nil {
		return fmt.Errorf("create builtin role index: %w", err)
	}
	return nil
}

// migrateBlueprintOwnership rebuilds the blueprint table once, adding
// squad_id and replacing UNIQUE(name) with UNIQUE(squad_id,name). SQLite has
// no DROP CONSTRAINT, so the table is recreated and copied. Foreign keys are
// disabled on the dedicated connection (PRAGMA is per-connection), and the
// child tables (blueprint_version/proposal) keep referencing blueprint(id)
// after the rename. ” is the frozen legacy bucket — no backfill is attempted.
func migrateBlueprintOwnership(db *sql.DB) error {
	ctx := context.Background()
	var hasCol int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('blueprint') WHERE name='squad_id'`).Scan(&hasCol); err != nil {
		return fmt.Errorf("inspect blueprint columns: %w", err)
	}
	if hasCol > 0 {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return fmt.Errorf("disable foreign keys: %w", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmts := []string{
		`CREATE TABLE blueprint_new (
			id              TEXT PRIMARY KEY,
			name            TEXT NOT NULL,
			description     TEXT NOT NULL DEFAULT '',
			squad_id        TEXT NOT NULL DEFAULT '',
			created_by_type TEXT NOT NULL DEFAULT 'human',
			created_by_id   TEXT NOT NULL DEFAULT '',
			created_at      TEXT NOT NULL,
			UNIQUE(squad_id, name)
		)`,
		`INSERT INTO blueprint_new (id,name,description,squad_id,created_by_type,created_by_id,created_at)
		 SELECT id,name,description,'',created_by_type,created_by_id,created_at FROM blueprint`,
		`DROP TABLE blueprint`,
		`ALTER TABLE blueprint_new RENAME TO blueprint`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("rebuild blueprint: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		return fmt.Errorf("restore foreign keys: %w", err)
	}
	return nil
}

// DB exposes the underlying handle for handlers/services that run queries.
func (s *Store) DB() *sql.DB { return s.db }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping verifies the connection is alive.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
