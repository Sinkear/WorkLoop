package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// TestMigrateLegacyProjectColumns pins the domain_id → project_id rename:
// an old DB keeps its data, a mixed dev DB copies it, and a missing table is
// a no-op.
func TestMigrateLegacyProjectColumns(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	stmts := []string{
		`CREATE TABLE goal (id TEXT PRIMARY KEY, domain_id TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO goal (id, domain_id) VALUES ('g1','p-old')`,
		// Mixed intermediate shape: both columns, old one populated.
		`CREATE TABLE project_asset_version (id TEXT PRIMARY KEY, domain_id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO project_asset_version (id, domain_id) VALUES ('a1','p-mixed')`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := migrateLegacyProjectColumns(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var projectID string
	if err := db.QueryRow(`SELECT project_id FROM goal WHERE id='g1'`).Scan(&projectID); err != nil || projectID != "p-old" {
		t.Fatalf("renamed goal lost data: %q %v", projectID, err)
	}
	cols, err := tableColumns(db, "goal")
	if err != nil {
		t.Fatal(err)
	}
	if cols["domain_id"] || !cols["project_id"] {
		t.Fatalf("goal columns after rename: %+v", cols)
	}
	if err := db.QueryRow(`SELECT project_id FROM project_asset_version WHERE id='a1'`).Scan(&projectID); err != nil || projectID != "p-mixed" {
		t.Fatalf("mixed-shape copy failed: %q %v", projectID, err)
	}
	// Idempotent on the second run.
	if err := migrateLegacyProjectColumns(db); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

// TestOpenRebuildsMixedProjectAssetVersion covers the 4708→181ea77 mixed
// shape: the old domain_id column is NOT NULL with UNIQUE(domain_id,version);
// after Open, inserts must use project_id and succeed.
func TestOpenRebuildsMixedProjectAssetVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE project_asset_version (
			id TEXT PRIMARY KEY,
			domain_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			artifact_id TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(domain_id, version)
		)`,
		`ALTER TABLE project_asset_version ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`,
		`INSERT INTO project_asset_version (id,domain_id,project_id,version,path,created_at)
		 VALUES ('a1','p1','',1,'x.md','t')`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	raw.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open mixed DB: %v", err)
	}
	defer st.Close()
	cols, err := tableColumns(st.DB(), "project_asset_version")
	if err != nil {
		t.Fatal(err)
	}
	if cols["domain_id"] || !cols["project_id"] {
		t.Fatalf("mixed table was not rebuilt: %+v", cols)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO project_asset_version (id,project_id,version,artifact_id,path,note,created_at)
		 VALUES ('a2','p1',2,'art','y.md','n','t')`); err != nil {
		t.Fatalf("insert after rebuild: %v", err)
	}
	var got string
	if err := st.DB().QueryRow(`SELECT project_id FROM project_asset_version WHERE id='a1'`).Scan(&got); err != nil || got != "p1" {
		t.Fatalf("copied row lost project_id: %q %v", got, err)
	}
}
