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
