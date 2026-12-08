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
