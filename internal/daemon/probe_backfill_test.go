package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBackfillCompletedRunSummaryFromReport covers the write-side half of
// Issue #11: a completed goal/probe run whose executor reported no summary is
// backfilled from the workdir report so run.result_summary is never blank for
// a turn that actually produced output.
func TestBackfillCompletedRunSummaryFromReport(t *testing.T) {
	d, st := newIntakeDaemon(t)
	ctx := context.Background()
	var dom string
	if err := st.DB().QueryRowContext(ctx, `SELECT id FROM domain WHERE name='d1'`).Scan(&dom); err != nil {
		t.Fatalf("read domain: %v", err)
	}
	goalID := "goal-backfill"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_context)
		 VALUES (?,?,?,?,?,?,?,?)`,
		goalID, "probe", dom, "agent", "a1", "done", nowStamp(), "probe"); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	dir := t.TempDir()
	report := `{"summary":"eight cases","cases":[{"title":"c1"}]}`
	if err := os.WriteFile(filepath.Join(dir, "reports_rsi_propose_cases.json"), []byte(report), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	runID := "run-backfill"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,status,result_summary,workdir,queued_at,created_at,finished_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		runID, goalID, "a1", "completed", "", dir, nowStamp(), nowStamp(), nowStamp()); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	if got := d.backfillRunSummary(ctx, runID, ""); got != report {
		t.Fatalf("backfilled summary = %q, want report body", got)
	}
	if got := d.backfillRunSummary(ctx, runID, "explicit summary"); got != "explicit summary" {
		t.Fatalf("an explicit summary must not be overwritten, got %q", got)
	}

	// A genuinely empty turn keeps its empty summary rather than inventing one.
	emptyGoal := "goal-empty"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_context)
		 VALUES (?,?,?,?,?,?,?,?)`,
		emptyGoal, "probe empty", dom, "agent", "a1", "done", nowStamp(), "probe"); err != nil {
		t.Fatalf("seed empty goal: %v", err)
	}
	emptyRun := "run-empty"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,status,result_summary,queued_at,created_at,finished_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		emptyRun, emptyGoal, "a1", "completed", "", nowStamp(), nowStamp(), nowStamp()); err != nil {
		t.Fatalf("seed empty run: %v", err)
	}
	if got := d.backfillRunSummary(ctx, emptyRun, ""); got != "" {
		t.Fatalf("empty turn must stay empty, got %q", got)
	}
}

func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// TestBackfillSkipsOrdinaryCompletedRun covers review item ④: the backfill must
// stay inside the probe/eval slice. An ordinary completed run keeps the
// 决策 4-4 revised semantics (no platform-extracted result_summary), so even a
// perfectly good workdir report must not be promoted into run.result_summary.
func TestBackfillSkipsOrdinaryCompletedRun(t *testing.T) {
	d, st := newIntakeDaemon(t)
	ctx := context.Background()
	var dom string
	if err := st.DB().QueryRowContext(ctx, `SELECT id FROM domain WHERE name='d1'`).Scan(&dom); err != nil {
		t.Fatalf("read domain: %v", err)
	}
	goalID := "goal-ordinary"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_context)
		 VALUES (?,?,?,?,?,?,?,?)`,
		goalID, "ordinary work", dom, "agent", "a1", "done", nowStamp(), "hootl"); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	dir := t.TempDir()
	report := `{"summary":"ordinary deliverable"}`
	if err := os.WriteFile(filepath.Join(dir, "reports_work.json"), []byte(report), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	runID := "run-ordinary"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,status,result_summary,workdir,queued_at,created_at,finished_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		runID, goalID, "a1", "completed", "", dir, nowStamp(), nowStamp(), nowStamp()); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if got := d.backfillRunSummary(ctx, runID, ""); got != "" {
		t.Fatalf("ordinary run must not be backfilled, got %q", got)
	}
}

// TestBackfillProbeUsesOwnRun covers review item ④'s duplicate-text case: a
// multi-attempt probe run resolves its OWN report, never a sibling attempt's.
func TestBackfillProbeUsesOwnRun(t *testing.T) {
	d, st := newIntakeDaemon(t)
	ctx := context.Background()
	var dom string
	if err := st.DB().QueryRowContext(ctx, `SELECT id FROM domain WHERE name='d1'`).Scan(&dom); err != nil {
		t.Fatalf("read domain: %v", err)
	}
	goalID := "goal-multi-attempt"
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_context)
		 VALUES (?,?,?,?,?,?,?,?)`,
		goalID, "probe", dom, "agent", "a1", "done", nowStamp(), "probe"); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	oldDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(oldDir, "reports_probe.json"), []byte(`{"attempt":"OLD"}`), 0o600); err != nil {
		t.Fatalf("write old report: %v", err)
	}
	newDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(newDir, "reports_probe.json"), []byte(`{"attempt":"NEW"}`), 0o600); err != nil {
		t.Fatalf("write new report: %v", err)
	}
	insertRun := func(runID, workdir, created string) {
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO run (id,goal_id,agent_id,status,result_summary,workdir,queued_at,created_at,finished_at)
			 VALUES (?,?,?,?,?,?,?,?,?)`,
			runID, goalID, "a1", "completed", "", workdir, created, created, created); err != nil {
			t.Fatalf("seed run %s: %v", runID, err)
		}
	}
	insertRun("run-old", oldDir, "2026-01-01T00:00:00Z")
	insertRun("run-new", newDir, "2026-06-01T00:00:00Z")

	// Backfilling the newer attempt must return only its own report, not the
	// two attempts concatenated.
	if got := d.backfillRunSummary(ctx, "run-new", ""); got != `{"attempt":"NEW"}` {
		t.Fatalf("multi-attempt backfill spliced attempts: got %q", got)
	}
	if got := d.backfillRunSummary(ctx, "run-old", ""); got != `{"attempt":"OLD"}` {
		t.Fatalf("backfilling the older attempt read the wrong run: got %q", got)
	}
}
