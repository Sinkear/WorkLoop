package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestOpenBackfillsLegacyProbeExecutionContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE goal (
		id TEXT PRIMARY KEY,
		title TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'backlog',
		assignee_type TEXT NOT NULL DEFAULT 'agent',
		assignee_id TEXT NOT NULL DEFAULT '',
		connection_id TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		source_ref TEXT NOT NULL DEFAULT '',
		execution_context TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatalf("create old table: %v", err)
	}
	rows := []struct {
		id      string
		ref     string
		context string
	}{
		{"legacy-training", "rsi:training", ""},
		{"legacy-training-invocation", "rsi:training:bpv:abc", ""},
		{"legacy-judge", "rsi:judge:bpv:abc", ""},
		{"already-probe", "rsi:training:bpv:def", "probe"},
		{"ordinary", "", ""},
	}
	for _, row := range rows {
		if _, err := raw.Exec(`INSERT INTO goal (id,title,created_at,source_ref,execution_context) VALUES (?,?,?,?,?)`,
			row.id, row.id, "2026-12-01T00:00:00Z", row.ref, row.context); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM goal WHERE execution_context='probe'`).Scan(&count); err != nil {
		t.Fatalf("count probes: %v", err)
	}
	if count != 4 {
		t.Fatalf("probe rows = %d, want 3 legacy rows plus the preserved probe", count)
	}
	var ordinaryContext string
	if err := st.DB().QueryRow(`SELECT execution_context FROM goal WHERE id='ordinary'`).Scan(&ordinaryContext); err != nil {
		t.Fatalf("read ordinary goal: %v", err)
	}
	if ordinaryContext != "" {
		t.Fatalf("ordinary execution_context = %q, want empty", ordinaryContext)
	}
}
