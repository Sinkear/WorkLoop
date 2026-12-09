package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// Issue #13: verification_result gained verify_ms / machine_run_id through the
// best-effort ALTER TABLE list, because CREATE TABLE IF NOT EXISTS cannot change
// a table that already exists. An old DB must gain both columns on Open, and a
// SECOND Open must not fail on the duplicate columns (SQLite has no
// ADD COLUMN IF NOT EXISTS) — the daemon opens the same file on every boot.
func TestOpenMigratesVerificationResultIdempotently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	// A pre-#13 database: verification_result without the two new columns.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE verification_result (
	    id              TEXT PRIMARY KEY,
	    goal_id         TEXT NOT NULL,
	    sub_goal_id     TEXT NOT NULL,
	    verifier_run_id TEXT NOT NULL DEFAULT '',
	    status          TEXT NOT NULL,
	    summary         TEXT NOT NULL DEFAULT '',
	    evidence        TEXT NOT NULL DEFAULT '',
	    created_at      TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create old table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO verification_result (id,goal_id,sub_goal_id,verifier_run_id,status,created_at)
	 VALUES ('vr-old','g','sg','','passed','2026-11-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert old row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	for i := 0; i < 2; i++ { // second Open must survive the duplicate columns
		st, err := Open(path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		cols := map[string]bool{}
		rows, err := st.DB().Query(`PRAGMA table_info(verification_result)`)
		if err != nil {
			st.Close()
			t.Fatalf("pragma: %v", err)
		}
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				rows.Close()
				st.Close()
				t.Fatalf("scan pragma: %v", err)
			}
			cols[name] = true
		}
		rows.Close()
		for _, want := range []string{"verify_ms", "machine_run_id"} {
			if !cols[want] {
				st.Close()
				t.Fatalf("Open #%d: column %q missing after migration (%v)", i+1, want, cols)
			}
		}
		// An old row keeps the documented "not timed / no machine run" defaults.
		var verifyMS int64
		var machineRun string
		if err := st.DB().QueryRow(`SELECT verify_ms,machine_run_id FROM verification_result WHERE id='vr-old'`).
			Scan(&verifyMS, &machineRun); err != nil {
			st.Close()
			t.Fatalf("read old row: %v", err)
		}
		if verifyMS != 0 || machineRun != "" {
			st.Close()
			t.Fatalf("old row defaults = (%d,%q), want (0,\"\")", verifyMS, machineRun)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close #%d: %v", i+1, err)
		}
	}
}

// A pre-builtin-role database has agent.runtime_id NOT NULL REFERENCES
// runtime(id). Open must rebuild that table: runtime_id becomes optional,
// builtin_role is added, and the partial unique index is created. A second
// Open is a no-op. The old row is preserved.
func TestOpenMigratesAgentRuntimeOptional(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-agent.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE agent (
	    id              TEXT PRIMARY KEY,
	    name            TEXT NOT NULL UNIQUE,
	    type            TEXT NOT NULL DEFAULT 'standard',
	    description     TEXT NOT NULL DEFAULT '',
	    runtime_id      TEXT NOT NULL REFERENCES runtime(id),
	    system_prompt   TEXT NOT NULL DEFAULT '',
	    model           TEXT NOT NULL DEFAULT '',
	    env             TEXT NOT NULL DEFAULT '{}',
	    mcp_servers     TEXT NOT NULL DEFAULT '[]',
	    skills          TEXT NOT NULL DEFAULT '[]',
	    max_concurrent  INTEGER NOT NULL DEFAULT 1,
	    created_at      TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create old agent table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO agent (id,name,type,runtime_id,created_at)
	 VALUES ('ag-old','Old Steward','steward','rt-old','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert old agent: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	for i := 0; i < 2; i++ {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		var builtinRole string
		if err := st.DB().QueryRow(`SELECT builtin_role FROM agent WHERE id='ag-old'`).
			Scan(&builtinRole); err != nil {
			st.Close()
			t.Fatalf("Open #%d: read old row: %v", i+1, err)
		}
		if builtinRole != "" {
			st.Close()
			t.Fatalf("Open #%d: old builtin_role = %q, want empty (seed backfills later)", i+1, builtinRole)
		}
		// The FK is gone: an empty runtime id is a valid "not configured yet".
		if _, err := st.DB().Exec(
			`INSERT OR REPLACE INTO agent (id,name,runtime_id,created_at) VALUES ('ag-empty','Empty Runtime','','2026-01-02T00:00:00Z')`); err != nil {
			st.Close()
			t.Fatalf("Open #%d: insert empty runtime: %v", i+1, err)
		}
		var idx int
		if err := st.DB().QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_agent_builtin_role'`).
			Scan(&idx); err != nil {
			st.Close()
			t.Fatalf("Open #%d: check index: %v", i+1, err)
		}
		if idx != 1 {
			st.Close()
			t.Fatalf("Open #%d: builtin role index count = %d, want 1", i+1, idx)
		}
		if _, err := st.DB().Exec(
			`INSERT OR REPLACE INTO agent (id,name,builtin_role,created_at) VALUES ('ag-exec','Executor','executor','2026-01-02T00:00:00Z')`); err != nil {
			st.Close()
			t.Fatalf("Open #%d: insert builtin role: %v", i+1, err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO agent (id,name,builtin_role,created_at) VALUES ('ag-exec-2','Executor 2','executor','2026-01-02T00:00:00Z')`); err == nil {
			st.Close()
			t.Fatalf("Open #%d: duplicate builtin_role must violate the unique index", i+1)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close #%d: %v", i+1, err)
		}
	}
}
