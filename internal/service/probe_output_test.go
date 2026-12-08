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
		`INSERT INTO comment (id,goal_id,author_type,author_id,content,run_id,created_at)
		 VALUES (?,?,?,?,?,?,?)`, newID(), goalID, "agent", agentID, "turn result from comment", "run-1", now()); err != nil {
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
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)

	// Neither a human instruction nor a leader dispatch comment (recorded as an
	// agent identity but with an empty run_id — a trigger/context row) may be
	// mistaken for the turn's output and defeat the empty-probe guard.
	seedComment(t, st, goalID, "human", "u-human", "please redo everything", "", "2026-02-01T00:00:00Z")
	seedComment(t, st, goalID, "agent", "leader-dispatch", "dispatch: run the probe again", "", "2026-02-02T00:00:00Z")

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
	_ = agentID
}

func seedComment(t *testing.T, st *store.Store, goalID, authorType, authorID, content, runID, created string) {
	t.Helper()
	if _, err := st.DB().ExecContext(context.Background(),
		`INSERT INTO comment (id,goal_id,author_type,author_id,content,run_id,created_at)
		 VALUES (?,?,?,?,?,?,?)`,
		newID(), goalID, authorType, authorID, content, runID, created); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
}

// TestCollectProbeOutputGoalCommentIgnoresNonProductComments covers review
// item ①: a newer human instruction or a newer leader dispatch comment (an
// agent identity with an empty run_id) must not shadow the older, genuinely
// run-scoped agent product comment.
func TestCollectProbeOutputGoalCommentIgnoresNonProductComments(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)

	// The real turn product: an agent comment scoped to its run.
	seedComment(t, st, goalID, "agent", agentID, "PRODUCT: 18KB of cases", "run-prod", "2026-01-01T00:00:00Z")
	// Newer human instruction — not a turn product.
	seedComment(t, st, goalID, "human", "u-human", "please redo everything", "", "2026-02-01T00:00:00Z")
	// Newer leader dispatch comment: agent identity, but a trigger row (run_id='').
	seedComment(t, st, goalID, "agent", "leader-dispatch", "dispatch: run the probe", "", "2026-03-01T00:00:00Z")

	out, err := CollectProbeOutput(ctx, st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputGoalComment {
		t.Fatalf("source = %q, want %q", out.Source, ProbeOutputGoalComment)
	}
	if out.Text != "PRODUCT: 18KB of cases" {
		t.Fatalf("human/dispatch comment shadowed the product: got %q", out.Text)
	}
	if out.RunID != "run-prod" {
		t.Fatalf("run id = %q, want run-prod", out.RunID)
	}
}

// TestCollectProbeOutputReportNewestRunWins covers review item ②: with a
// retried goal, the current attempt's report must win over an earlier
// attempt's, and the returned RunID must point at the run that produced it.
func TestCollectProbeOutputReportNewestRunWins(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)

	oldDir := t.TempDir()
	writeReport(t, oldDir, "reports_rsi.json", `{"summary":"OLD attempt"}`)
	newDir := t.TempDir()
	writeReport(t, newDir, "reports_rsi.json", `{"summary":"NEW attempt"}`)

	seedProbeRun(t, st, goalID, agentID, "run-old", "", oldDir)
	seedProbeRun(t, st, goalID, agentID, "run-new", "", newDir)
	if _, err := st.DB().ExecContext(ctx, `UPDATE run SET created_at='2026-01-01T00:00:00Z' WHERE id='run-old'`); err != nil {
		t.Fatalf("age old run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE run SET created_at='2026-06-01T00:00:00Z' WHERE id='run-new'`); err != nil {
		t.Fatalf("age new run: %v", err)
	}

	out, err := CollectProbeOutput(ctx, st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputReportFile {
		t.Fatalf("source = %q, want %q", out.Source, ProbeOutputReportFile)
	}
	if out.Text != `{"summary":"NEW attempt"}` {
		t.Fatalf("old attempt's report won: got %q", out.Text)
	}
	if out.RunID != "run-new" {
		t.Fatalf("run id = %q, want run-new", out.RunID)
	}
}

// TestCollectProbeOutputArtifactNewestSingleTextual covers review item ③: the
// artifact source must return a single textual payload (never concatenated
// JSON) and skip a binary artifact instead of letting it shadow a text one.
func TestCollectProbeOutputArtifactNewestSingleTextual(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	goalID, agentID := seedProbeGoal(t, st, GoalExecutionContextProbe)
	seedProbeRun(t, st, goalID, agentID, "run-art", "", "")

	insertArtifact := func(name, content, encoding, mediaType, created string) {
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO run_artifact (id,run_id,goal_id,name,path,content,encoding,media_type,created_at)
			 VALUES (?,?,?,?,?,?,?,?,?)`,
			newID(), "run-art", goalID, name, "out/"+name, content, encoding, mediaType, created); err != nil {
			t.Fatalf("seed artifact %s: %v", name, err)
		}
	}
	// An older textual JSON artifact.
	insertArtifact("old.json", `{"points":[{"point_id":"old"}]}`, "utf8", "application/json", "2026-01-01T00:00:00Z")
	// A newer binary image artifact (base64 of bytes that are not valid UTF-8).
	binary := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xff, 0xfe})
	insertArtifact("image.png", binary, "base64", "image/png", "2026-05-01T00:00:00Z")
	// The newest textual artifact: this is the one that must be returned alone.
	insertArtifact("new.json", `{"points":[{"point_id":"new"}]}`, "utf8", "application/json", "2026-09-01T00:00:00Z")

	out, err := CollectProbeOutput(ctx, st, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Source != ProbeOutputRunArtifact {
		t.Fatalf("source = %q, want %q", out.Source, ProbeOutputRunArtifact)
	}
	if out.Text != `{"points":[{"point_id":"new"}]}` {
		t.Fatalf("expected the single newest textual artifact, got %q", out.Text)
	}
}
