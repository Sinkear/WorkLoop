package service

import (
	"context"
	"strings"
	"testing"
)

// ---------------------------------------------------------------- replay

func TestReplayExecutorReturnsRecordedArtifact(t *testing.T) {
	es, _, st, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	cases, err := es.ListCases(ctx, frozen.ID)
	if err != nil || len(cases) == 0 {
		t.Fatalf("cases: %v len=%d", err, len(cases))
	}
	c := cases[0]
	judge := `[{"point_id":"` + c.Points[0].ID + `","verdict":"pass","evidence":["file:1"]}]`
	if _, err := es.RecordRun(ctx, EvalRun{
		SuiteID: frozen.ID, CaseID: c.ID, BlueprintVersionID: v.ID,
		Phase: PhaseFull, Status: RunPass, ResultJSON: "artifact body", JudgeJSON: judge,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	ex := NewReplayExecutor(st, PhaseFull)
	out, err := ex.RunCase(ctx, CaseInput{SuiteID: frozen.ID, CaseID: c.ID, BlueprintVersionID: v.ID})
	if err != nil || out.Artifact != "artifact body" {
		t.Fatalf("replay: %v artifact=%q", err, out.Artifact)
	}
	if out.CostUSD != 0 {
		t.Fatalf("replay must not claim cost, got %v", out.CostUSD)
	}
	j := NewStoredJudge(st, PhaseFull)
	got, err := j.JudgeCase(ctx, CaseInput{SuiteID: frozen.ID, CaseID: c.ID, BlueprintVersionID: v.ID}, "artifact body", c.Points)
	if err != nil || len(got) != 1 || got[0].Verdict != VerdictPass {
		t.Fatalf("stored judge: %v %+v", err, got)
	}
}

func TestReplayExecutorRefusesToInventEvidence(t *testing.T) {
	es, _, st, frozen, _ := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	cases, _ := es.ListCases(ctx, frozen.ID)
	if _, err := NewReplayExecutor(st, PhaseFull).RunCase(ctx,
		CaseInput{SuiteID: frozen.ID, CaseID: cases[0].ID, BlueprintVersionID: "bpv-missing"}); err == nil ||
		!strings.Contains(err.Error(), "cannot invent evidence") {
		t.Fatalf("a replay with no recorded run must fail loudly, got %v", err)
	}
}

func TestRejudgeSuiteReportsVerdictDriftWithoutWriting(t *testing.T) {
	es, _, _, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	cases, _ := es.ListCases(ctx, frozen.ID)
	c := cases[0]
	if _, err := es.RecordRun(ctx, EvalRun{
		SuiteID: frozen.ID, CaseID: c.ID, BlueprintVersionID: v.ID,
		Phase: PhaseFull, Status: RunPass, ResultJSON: "artifact body",
		JudgeJSON: `[{"point_id":"` + c.Points[0].ID + `","verdict":"pass","evidence":["x"]}]`,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	before := countRuns(t, es, frozen.ID, PhaseFull)
	// New judge disagrees with the recorded pass.
	drift, checked, err := es.RejudgeSuite(ctx, frozen.ID, v.ID, failAllJudge{})
	if err != nil {
		t.Fatalf("rejudge: %v", err)
	}
	if checked == 0 || len(drift) == 0 {
		t.Fatalf("expected drift, checked=%d drift=%v", checked, drift)
	}
	if d := drift[0]; d.Recorded != VerdictPass || d.Rejudged != VerdictFail {
		t.Fatalf("drift must record both sides: %+v", d)
	}
	if after := countRuns(t, es, frozen.ID, PhaseFull); after != before {
		t.Fatalf("rejudge must not write run rows: before=%d after=%d", before, after)
	}
}

// ---------------------------------------------------------------- live

type fakeRunner struct {
	reqs []WorkflowRequest
	out  WorkflowOutcome
	err  error
}

func (f *fakeRunner) RunWorkflow(_ context.Context, req WorkflowRequest) (WorkflowOutcome, error) {
	f.reqs = append(f.reqs, req)
	return f.out, f.err
}

func TestLiveExecutorPassesTaskWithoutRubric(t *testing.T) {
	fr := &fakeRunner{out: WorkflowOutcome{Artifact: "built ok", CostUSD: 0.25}}
	ex := NewLiveExecutor(fr, "dom-1", 2.0)
	out, err := ex.RunCase(WithIterationFocus(context.Background(), IterationFocusTool), CaseInput{
		CaseID: "c-1", BlueprintVersionID: "bpv-2", Prompt: "fix build",
		Attachments: []string{"file:12"}, DomainTags: []string{"go"},
	})
	if err != nil || out.Artifact != "built ok" {
		t.Fatalf("live: %v %+v", err, out)
	}
	if len(fr.reqs) != 1 {
		t.Fatalf("runner called %d times", len(fr.reqs))
	}
	r := fr.reqs[0]
	if !r.Training || r.BudgetUSD != 2.0 || r.BlueprintVersionID != "bpv-2" || r.Prompt != "fix build" {
		t.Fatalf("request must carry the task, budget and training marker: %+v", r)
	}
	if r.IterationFocus != IterationFocusTool {
		t.Fatalf("request must carry the current round direction, got %q", r.IterationFocus)
	}
	if len(r.Attachments) != 1 {
		t.Fatalf("attachments must reach the runner: %+v", r)
	}
}

func TestLiveExecutorRefusesUnboundedAndOverBudgetRuns(t *testing.T) {
	fr := &fakeRunner{out: WorkflowOutcome{Artifact: "x"}}
	if _, err := NewLiveExecutor(fr, "dom-1", 0).RunCase(context.Background(), CaseInput{CaseID: "c"}); err == nil ||
		!strings.Contains(err.Error(), "budget cap") {
		t.Fatalf("zero budget must be refused, got %v", err)
	}
	ex := NewLiveExecutor(&fakeRunner{out: WorkflowOutcome{Artifact: "x", CostUSD: 9}}, "dom-1", 1)
	if _, err := ex.RunCase(context.Background(), CaseInput{CaseID: "c"}); err == nil ||
		!strings.Contains(err.Error(), "budget breach") {
		t.Fatalf("overspend must be an error, got %v", err)
	}
	empty := NewLiveExecutor(&fakeRunner{out: WorkflowOutcome{}}, "dom-1", 1)
	if _, err := empty.RunCase(context.Background(), CaseInput{CaseID: "c"}); err == nil ||
		!strings.Contains(err.Error(), "empty artifact") {
		t.Fatalf("empty artifact must be an error, got %v", err)
	}
}

func TestGoalRunnerCollectsRunSummaries(t *testing.T) {
	_, _, _, st := newTestCluster(t)
	r := &GoalWorkflowRunner{Store: st}
	ctx := context.Background()
	agent := seedAgent(t, st, "w")
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id, goal_id, agent_id, status, result_summary, created_at, finished_at, queued_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		"run-1", "g-1", agent, "completed", "first part", "2026-12-01T00:00:00Z", "2026-12-01T00:01:00Z", "2026-12-01T00:00:00Z"); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id, goal_id, agent_id, status, result_summary, created_at, finished_at, queued_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		"run-2", "g-1", agent, "completed", "second part", "2026-12-01T00:02:00Z", "2026-12-01T00:03:00Z", "2026-12-01T00:02:00Z"); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	artifact, runID, _, err := r.collect(ctx, "g-1")
	if err != nil || artifact != "first part\n\nsecond part" || runID != "run-2" {
		t.Fatalf("collect: %v artifact=%q runID=%q", err, artifact, runID)
	}
	if _, _, _, err := r.collect(ctx, "g-none"); err != nil {
		t.Fatalf("empty goal should yield empty artifact, got %v", err)
	}
}

type failAllJudge struct{}

func (failAllJudge) JudgeCase(_ context.Context, _ CaseInput, _ string, points []EvalPoint) ([]PointVerdict, error) {
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictFail, Evidence: []string{"no"}})
	}
	return out, nil
}

func TestPatchCapReadsSetting(t *testing.T) {
	es, _, st, _, _ := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	if n := es.maxPatchesPerRound(ctx); n != 2 {
		t.Fatalf("unset must default to 2, got %d", n)
	}
	set := func(v string) {
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO app_settings (key,value,updated_at) VALUES ('rsi.max_patches_per_round',?,?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			v, "2026-12-01T00:00:00Z"); err != nil {
			t.Fatalf("set: %v", err)
		}
	}
	set("1")
	if n := es.maxPatchesPerRound(ctx); n != 1 {
		t.Fatalf("want 1, got %d", n)
	}
	set("9")
	if n := es.maxPatchesPerRound(ctx); n != 2 {
		t.Fatalf("out-of-range must fall back to 2, got %d", n)
	}
	set("nonsense")
	if n := es.maxPatchesPerRound(ctx); n != 2 {
		t.Fatalf("garbage must fall back to 2, got %d", n)
	}
}

func TestTrainingProvenanceMarkerIsPrefixedAndUnique(t *testing.T) {
	a := trainingSourceRef(WorkflowRequest{BlueprintVersionID: "bpv-1"})
	b := trainingSourceRef(WorkflowRequest{BlueprintVersionID: "bpv-1"})
	if !IsTrainingSourceRef(a) || !IsTrainingSourceRef(b) {
		t.Fatalf("marker must match the training prefix: %q", a)
	}
	if a == b {
		t.Fatalf("goal.source_ref is UNIQUE with connection_id; two probes of one version must not collide: %q", a)
	}
	if IsTrainingSourceRef("") || IsTrainingSourceRef("github:o/r#1") {
		t.Fatalf("production provenance must never look like a probe")
	}
}

// The project used to live only in the executor's field, which is empty in the
// production wiring (the daemon builds one executor for all suites). These two
// tests pin the per-call contract that fixed it.
func TestLiveExecutorUsesStampedProjectOverField(t *testing.T) {
	fr := &fakeRunner{out: WorkflowOutcome{Artifact: "ok"}}
	ex := NewLiveExecutor(fr, "dom-field", 1.0)
	ctx := WithEvalDomain(context.Background(), "dom-stamped")
	if _, err := ex.RunCase(ctx, CaseInput{CaseID: "c-1", BlueprintVersionID: "bpv-1", Prompt: "p"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fr.reqs[0].ProjectID; got != "dom-stamped" {
		t.Fatalf("stamped project must win over the field, got %q", got)
	}
}

// The suite's squad must reach the runner so the probe goal can be owned by it.
func TestLiveExecutorCarriesSuiteSquad(t *testing.T) {
	fr := &fakeRunner{out: WorkflowOutcome{Artifact: "ok"}}
	ex := NewLiveExecutor(fr, "dom-1", 1.0)
	if _, err := ex.RunCase(WithEvalDomain(context.Background(), "dom-1"), CaseInput{
		CaseID: "c-1", BlueprintVersionID: "bpv-1", SquadID: "sq-1", Prompt: "p",
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fr.reqs[0].SquadID; got != "sq-1" {
		t.Fatalf("request must carry the suite squad, got %q", got)
	}
}

func TestLiveExecutorRefusesToRunWithoutProject(t *testing.T) {
	fr := &fakeRunner{out: WorkflowOutcome{Artifact: "ok"}}
	ex := NewLiveExecutor(fr, "", 1.0)
	_, err := ex.RunCase(context.Background(), CaseInput{CaseID: "c-1", BlueprintVersionID: "bpv-1", Prompt: "p"})
	if err == nil || !strings.Contains(err.Error(), "no project") {
		t.Fatalf("a run without a project must be refused before dispatch, got %v", err)
	}
	if len(fr.reqs) != 0 {
		t.Fatalf("runner must not be called without a project")
	}
}
