package service

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// seedProbeGoal creates a domain + agent + goal and returns the goal id and
// the agent id (runs carry a NOT NULL agent_id).
func seedProbeGoal(t *testing.T, st *store.Store, execContext string) (goalID, agentID string) {
	t.Helper()
	ctx := context.Background()
	agentID = seedAgent(t, st, "probe-worker-"+newID()[:8])
	dom := seedLevelDomain(t, st, "probe-domain-"+newID()[:8], AcceptanceHOOTL)
	goalID = newID()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_context)
		 VALUES (?,?,?,?,?,?,?,?)`,
		goalID, "probe goal", dom, "agent", agentID, "done", now(), execContext); err != nil {
		t.Fatalf("seed probe goal: %v", err)
	}
	return goalID, agentID
}

func seedProbeRun(t *testing.T, st *store.Store, goalID, agentID, runID, summary, workdir string) {
	t.Helper()
	if _, err := st.DB().ExecContext(context.Background(),
		`INSERT INTO run (id,goal_id,agent_id,status,result_summary,workdir,queued_at,created_at,finished_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		runID, goalID, agentID, "completed", summary, workdir, now(), now(), now()); err != nil {
		t.Fatalf("seed probe run: %v", err)
	}
}

func writeReport(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

// TestCollectProbeOutputFallsBackToReportFile covers the live Issue #11 shape:
// the run is completed with an EMPTY result_summary, but the agent's 18KB
// report exists in the workdir.
func TestCollectProbeOutputFallsBackToReportFile(t *testing.T) {
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)
	dir := t.TempDir()
	report := `{"summary":"coverage strategy","cases":[{"title":"c1"}]}`
	writeReport(t, dir, "reports_rsi_propose_cases.json", report)
	seedProbeRun(t, st, goalID, agentID, "run-1", "", dir)

	out, err := CollectProbeOutput(context.Background(), st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputReportFile {
		t.Fatalf("source = %q, want %q", out.Source, ProbeOutputReportFile)
	}
	if out.Text != report {
		t.Fatalf("report content lost: %q", out.Text)
	}
	if out.RunID != "run-1" {
		t.Fatalf("run id = %q, want run-1", out.RunID)
	}
}

func TestCollectProbeOutputPriorityAndDegradation(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)

	// result_summary outranks a workdir report.
	dir := t.TempDir()
	writeReport(t, dir, "reports_old.json", `{"summary":"from file"}`)
	seedProbeRun(t, st, goalID, agentID, "run-1", "from db", dir)
	out, err := CollectProbeOutput(ctx, st, goalID)
	if err != nil || out.Source != ProbeOutputResultSummary || out.Text != "from db" {
		t.Fatalf("db summary must win: %+v err=%v", out, err)
	}

	// A corrupt report is skipped, not trusted; the goal comment is the next
	// source. (run-2 has no summary, its dir holds invalid JSON.)
	st.DB().ExecContext(ctx, `UPDATE run SET result_summary='' WHERE id='run-1'`)
	if err := os.Remove(filepath.Join(dir, "reports_old.json")); err != nil {
		t.Fatalf("remove stale report: %v", err)
	}
	writeReport(t, dir, "reports_bad.json", `not json`)
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,content,created_at)
		 VALUES (?,?,?,?,?,?)`, newID(), goalID, "agent", agentID, "turn result from comment", now()); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	out, err = CollectProbeOutput(ctx, st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputGoalComment || out.Text != "turn result from comment" {
		t.Fatalf("comment fallback lost: %+v", out)
	}
}

func TestCollectProbeOutputReadsRunArtifact(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)
	seedProbeRun(t, st, goalID, agentID, "run-art", "", "")
	payload := `{"points":[{"point_id":"p1"}]}`
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run_artifact (id,run_id,goal_id,name,path,content,encoding,created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		newID(), "run-art", goalID, "judge.json", "out/judge.json",
		base64.StdEncoding.EncodeToString([]byte(payload)), "base64", now()); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	out, err := CollectProbeOutput(ctx, st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputRunArtifact || strings.TrimSpace(out.Text) != payload {
		t.Fatalf("base64 artifact not decoded: %+v", out)
	}
}

// TestRecordInferShapeSkipsEmptyProbe: a probe that completed with no
// retrievable output must not enter the isomorphic infer-shape metric.
func TestRecordInferShapeSkipsEmptyProbe(t *testing.T) {
	_, _, _, st := newTestCluster(t)
	rsi := NewRSIService(st, events.NewBus())
	ctx := context.Background()
	goalID, _ := seedProbeGoal(t, st, GoalExecutionContextProbe)

	if err := rsi.RecordInferShape(ctx, goalID); err != nil {
		t.Fatalf("empty probe must be skipped without error: %v", err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM infer_shape WHERE goal_id=?`, goalID).Scan(&n); err != nil {
		t.Fatalf("count shapes: %v", err)
	}
	if n != 0 {
		t.Fatalf("empty probe recorded %d infer shapes, want 0", n)
	}
}
