package service

import (
	"context"
	"strings"
	"testing"
)

// TestMarkWorktreeSnapshot: valid JSON lands on the run row; malformed JSON
// and an oversized payload are rejected before the UPDATE (they never poison
// the handoff prompt). Mirrors the transport cap.
func TestMarkWorktreeSnapshot(t *testing.T) {
	t.Parallel()
	_, rs, _, st := newTestCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "SnapshotAgent")
	mustInsertRun(t, st, "run-snap", "goal-snap", agent, "worker", "cancelled", "2026-08-17T10:00:00Z", "")

	valid := `{"run_id":"run-snap","agent_id":"` + agent + `","branch":"feat-x","head_sha":"abc","dirty_files":["M a.go"],"changed_files":[{"path":"a.go","added":2,"deleted":1}],"truncated":false,"error":"","captured_at":"2026-08-17T10:00:00Z"}`
	if err := rs.MarkWorktreeSnapshot(ctx, "run-snap", valid); err != nil {
		t.Fatalf("MarkWorktreeSnapshot(valid): %v", err)
	}
	var stored string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT worktree_snapshot FROM run WHERE id='run-snap'`).Scan(&stored); err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if stored != valid {
		t.Fatalf("persisted snapshot differs:\n got %q\nwant %q", stored, valid)
	}

	if err := rs.MarkWorktreeSnapshot(ctx, "run-snap", `{"broken":`); err == nil {
		t.Fatal("invalid JSON must be rejected")
	}
	oversized := `{"run_id":"` + strings.Repeat("x", 64<<10) + `"}`
	if err := rs.MarkWorktreeSnapshot(ctx, "run-snap", oversized); err == nil {
		t.Fatal("a payload over 64 KiB must be rejected")
	}
	if err := st.DB().QueryRowContext(ctx,
		`SELECT worktree_snapshot FROM run WHERE id='run-snap'`).Scan(&stored); err != nil {
		t.Fatalf("reload snapshot: %v", err)
	}
	if stored != valid {
		t.Fatalf("rejected payloads must not overwrite the stored snapshot, got %q", stored)
	}
}
