package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestOpenMigratesLegacyGoalExecutionContextAndIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw := openRawLegacyDB(t, path)
	if _, err := raw.Exec(`CREATE TABLE goal (
		id TEXT PRIMARY KEY,
		title TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'backlog',
		assignee_type TEXT NOT NULL DEFAULT 'agent',
		assignee_id TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		source_ref TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatalf("create old goal table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO goal (id,title,created_at,source_ref) VALUES
		('legacy-training', 'training', '2026-12-01T00:00:00Z', 'rsi:training:bpv:abc')`); err != nil {
		t.Fatalf("insert legacy goal: %v", err)
	}
	closeRawLegacyDB(t, raw)

	store := openMigratedStore(t, path)
	defer store.Close()

	var executionContext string
	if err := store.DB().QueryRow(`SELECT execution_context FROM goal WHERE id=?`, "legacy-training").
		Scan(&executionContext); err != nil {
		t.Fatalf("read migrated goal: %v", err)
	}
	if executionContext != "probe" {
		t.Fatalf("execution_context = %q, want probe", executionContext)
	}
	assertIndexExists(t, store, "idx_goal_execution_context")
}

func TestOpenMigratesLegacyEvalRunRoundAndIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw := openRawLegacyDB(t, path)
	if _, err := raw.Exec(`CREATE TABLE eval_run (
		id TEXT PRIMARY KEY,
		suite_id TEXT NOT NULL,
		case_id TEXT NOT NULL,
		blueprint_version_id TEXT NOT NULL,
		phase TEXT NOT NULL,
		repeat_idx INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create old eval_run table: %v", err)
	}
	if _, err := raw.Exec(`CREATE UNIQUE INDEX uq_eval_run_point ON eval_run
		(suite_id, case_id, blueprint_version_id, phase, repeat_idx)`); err != nil {
		t.Fatalf("create old unique index: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO eval_run
		(id, suite_id, case_id, blueprint_version_id, phase, repeat_idx, status, created_at)
		VALUES ('run-old', 'suite', 'case', 'version', 'full', 0, 'pass', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert legacy eval run: %v", err)
	}
	closeRawLegacyDB(t, raw)

	store := openMigratedStore(t, path)
	defer store.Close()

	var roundNo int
	if err := store.DB().QueryRow(`SELECT round_no FROM eval_run WHERE id=?`, "run-old").Scan(&roundNo); err != nil {
		t.Fatalf("read migrated eval run: %v", err)
	}
	if roundNo != 0 {
		t.Fatalf("round_no = %d, want 0", roundNo)
	}
	assertIndexExists(t, store, "uq_eval_run_point_round")
}

// TestBlueprintOwnershipMigrationRebuildsLegacyTable covers the one-time
// Phase B rebuild: an existing DB has blueprint with UNIQUE(name) and no
// squad_id. Open must keep every row/version, add the legacy ” bucket, and
// replace the global unique constraint with UNIQUE(squad_id,name).
func TestBlueprintOwnershipMigrationRebuildsLegacyTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE blueprint (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			created_by_type TEXT NOT NULL DEFAULT 'human',
			created_by_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE blueprint_version (
			id TEXT PRIMARY KEY,
			blueprint_id TEXT NOT NULL REFERENCES blueprint(id) ON DELETE CASCADE,
			version INTEGER NOT NULL,
			content TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			status TEXT NOT NULL,
			changelog TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO blueprint (id,name,description,created_by_type,created_by_id,created_at)
		 VALUES ('bp1','legacy-flow','old','human','', '2026-01-01T00:00:00Z')`,
		`INSERT INTO blueprint_version (id,blueprint_id,version,content,content_hash,status,changelog,created_at)
		 VALUES ('v1','bp1',1,'{}','h','published','', '2026-01-01T00:00:00Z')`,
	}
	for _, stmt := range stmts {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seed legacy db: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer s.Close()

	var squadID string
	if err := s.db.QueryRow(`SELECT squad_id FROM blueprint WHERE id='bp1'`).Scan(&squadID); err != nil {
		t.Fatalf("select squad_id: %v", err)
	}
	if squadID != "" {
		t.Fatalf("legacy row must land in '' bucket, got %q", squadID)
	}
	var versions int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM blueprint_version WHERE blueprint_id='bp1'`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 1 {
		t.Fatalf("version lost in rebuild: %d", versions)
	}
	// Same name is now allowed in different squads, still rejected in the same.
	if _, err := s.db.Exec(`INSERT INTO blueprint (id,name,squad_id,created_at) VALUES ('bp2','legacy-flow','sq1','2026-01-02T00:00:00Z')`); err != nil {
		t.Fatalf("same name in another squad must be allowed: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO blueprint (id,name,squad_id,created_at) VALUES ('bp3','legacy-flow','sq1','2026-01-03T00:00:00Z')`); err == nil {
		t.Fatal("same name in the same squad must still be rejected")
	}
}

func openRawLegacyDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	return raw
}

func closeRawLegacyDB(t *testing.T, raw *sql.DB) {
	t.Helper()
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw database: %v", err)
	}
}

func openMigratedStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open old-shape database: %v", err)
	}
	return store
}

func assertIndexExists(t *testing.T, store *Store, name string) {
	t.Helper()
	var count int
	if err := store.DB().QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&count); err != nil {
		t.Fatalf("look up index %s: %v", name, err)
	}
	if count != 1 {
		t.Fatalf("index %s exists = %v, want true", name, count == 1)
	}
}
