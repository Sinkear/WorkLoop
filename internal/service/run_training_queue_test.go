package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/store"
)

func queueCluster(t *testing.T) (*GoalService, *RunService, *store.Store, string) {
	t.Helper()
	gs, rs, _, st := newTestCluster(t)
	dom := seedLevelDomain(t, st, "queue-domain", AcceptanceHITL)
	return gs, rs, st, dom
}

func queuedRun(t *testing.T, gs *GoalService, rs *RunService, st *store.Store,
	agentID, projectID, sourceRef, title, queuedAt string) string {
	t.Helper()
	ctx := context.Background()
	g, err := gs.Create(ctx, Goal{
		Title: title, ProjectID: projectID, AssigneeType: "agent", AssigneeID: agentID,
		Status: "active", SourceRef: sourceRef, ExecutionContext: probeContextFor(sourceRef),
	})
	if err != nil {
		t.Fatalf("create goal %s: %v", title, err)
	}
	r, err := rs.EnqueueForGoal(ctx, *g)
	if err != nil {
		t.Fatalf("enqueue %s: %v", title, err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE run SET queued_at=? WHERE id=?`, queuedAt, r.ID); err != nil {
		t.Fatalf("stamp queued_at: %v", err)
	}
	return r.ID
}

func probeContextFor(sourceRef string) string {
	if sourceRef == "" {
		return ""
	}
	if strings.HasPrefix(sourceRef, TrainingSourcePrefix) || strings.HasPrefix(sourceRef, "rsi:judge:") {
		return GoalExecutionContextProbe
	}
	return ""
}

// A probe queued BEFORE a production run must not be claimed first. Training
// is second-class by construction: it may only use slots production is not
// waiting for.
func TestTrainingRunNeverJumpsProductionQueue(t *testing.T) {
	gs, rs, st, dom := queueCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "solo")
	training := queuedRun(t, gs, rs, st, agent, dom, "rsi:training:a", "probe", "2026-12-01T00:00:00Z")
	production := queuedRun(t, gs, rs, st, agent, dom, "", "real work", "2026-12-01T00:05:00Z")

	got, err := rs.Claim(ctx, []string{agent})
	if err != nil || got == nil {
		t.Fatalf("claim: %v got=%v", err, got)
	}
	if got.RunID != production {
		t.Fatalf("production must be claimed first, got %s (training=%s production=%s)", got.RunID, training, production)
	}
}

func TestTrainingRunClaimsWhenProductionIsIdle(t *testing.T) {
	gs, rs, st, dom := queueCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "solo")
	probe := queuedRun(t, gs, rs, st, agent, dom, "rsi:training:a", "probe", "2026-12-01T00:00:00Z")

	got, err := rs.Claim(ctx, []string{agent})
	if err != nil || got == nil {
		t.Fatalf("claim: %v got=%v", err, got)
	}
	if got.RunID != probe {
		t.Fatalf("idle queue must admit the probe, got %s", got.RunID)
	}
}

// The cap is global, not per-agent: two probes on two agents still run one.
func TestTrainingConcurrencyCap(t *testing.T) {
	gs, rs, st, dom := queueCluster(t)
	ctx := context.Background()
	a1 := seedAgent(t, st, "t1")
	a2 := seedAgent(t, st, "t2")
	queuedRun(t, gs, rs, st, a1, dom, "rsi:training:a", "probe-a", "2026-12-01T00:00:00Z")
	queuedRun(t, gs, rs, st, a2, dom, "rsi:training:b", "probe-b", "2026-12-01T00:01:00Z")

	first, err := rs.Claim(ctx, []string{a1, a2})
	if err != nil || first == nil {
		t.Fatalf("first claim: %v got=%v", err, first)
	}
	second, err := rs.Claim(ctx, []string{a1, a2})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second != nil {
		t.Fatalf("cap 1 must stop the second probe, claimed %s", second.RunID)
	}
	if n := rs.trainingRunCap(ctx); n != 1 {
		t.Fatalf("default cap must be 1, got %d", n)
	}
}

// 0 is an explicit off switch — and it must not leak into production.
func TestTrainingQueueCanBeDisabled(t *testing.T) {
	gs, rs, st, dom := queueCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "solo")
	probe := queuedRun(t, gs, rs, st, agent, dom, "rsi:training:a", "probe", "2026-12-01T00:00:00Z")
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO app_settings (key,value,updated_at) VALUES ('rsi.max_training_runs','0',?)`,
		"2026-12-01T00:00:00Z"); err != nil {
		t.Fatalf("set cap: %v", err)
	}
	if got, err := rs.Claim(ctx, []string{agent}); err != nil || got != nil {
		t.Fatalf("cap 0 must refuse the probe, got %v err=%v", got, err)
	}
	prod := queuedRun(t, gs, rs, st, agent, dom, "", "real work", "2026-12-01T00:10:00Z")
	if got, err := rs.Claim(ctx, []string{agent}); err != nil || got == nil || got.RunID != prod {
		t.Fatalf("production must still run with training disabled, got %v err=%v", got, err)
	}
	_ = probe
}

// The diagnostics must name the isolation, not fall through to "unknown
// predicate" — a stalled probe with an invisible reason is the same incident
// ClaimFriction was built to prevent.
func TestFrictionExplainsTrainingIsolation(t *testing.T) {
	gs, rs, st, dom := queueCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "solo")
	queuedRun(t, gs, rs, st, agent, dom, "", "real work", "2026-12-01T00:00:00Z")
	queuedRun(t, gs, rs, st, agent, dom, "rsi:training:a", "probe", "2026-12-01T00:05:00Z")
	total, oldest, blocks, err := rs.ClaimFriction(ctx, []string{agent})
	if err != nil {
		t.Fatalf("friction: %v", err)
	}
	t.Logf("total=%d oldest=%s blocks=%+v", total, oldest, blocks)
	found := false
	for _, b := range blocks {
		if strings.HasPrefix(b.Reason, "training yields") {
			found = true
		}
	}
	if !found {
		t.Fatalf("probe's block reason must mention training isolation, got %+v", blocks)
	}
}
