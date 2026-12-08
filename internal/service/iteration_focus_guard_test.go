package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

func seedSquadWorkflow(t *testing.T, st *store.Store, name string) (squadID, leaderID, blueprintID, versionID string, squadSvc *SquadService) {
	t.Helper()
	leader := seedAgent(t, st, name+"-leader")
	svc := NewSquadService(st, events.NewBus())
	sq, err := svc.Create(context.Background(), Squad{Name: name, LeaderID: leader})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}
	content := strings.ReplaceAll(bpJSON(name, "finish the task"), "agent:WORKER", "agent:"+leader)
	bs := NewBlueprintService(st, events.NewBus())
	bp, err := bs.CreateForSquad(context.Background(), sq.ID, name, "", content, "human", "")
	if err != nil {
		t.Fatalf("seed workflow: %v", err)
	}
	_, versions, err := bs.Get(context.Background(), bp.ID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("seed workflow versions: %v", err)
	}
	v, err := bs.Publish(context.Background(), versions[0].ID, "init")
	if err != nil {
		t.Fatalf("publish workflow: %v", err)
	}
	return sq.ID, leader, bp.ID, v.ID, svc
}

func TestTrainFocusDefaultsAfterSquadDefaultWorkflowResolution(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedDomain(t, st)
	squadID, leaderID, blueprintID, _, squadSvc := seedSquadWorkflow(t, st, "focus-default")
	if _, err := squadSvc.Update(ctx, squadID, Squad{
		Name: "focus-default", LeaderID: leaderID, DefaultWorkflowID: blueprintID,
	}); err != nil {
		t.Fatalf("set default workflow: %v", err)
	}

	// ExecutionMode is omitted: the squad default resolves later in Create and
	// must flip the goal to train — focus defaulting has to run after that.
	g, err := gs.Create(ctx, Goal{
		Title: "loop round", ProjectID: dom, AssigneeType: "squad", AssigneeID: squadID,
		Status: "backlog", Category: AcceptanceHITL,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if g.ExecutionMode != "train" {
		t.Fatalf("squad default workflow must create a train goal, got %q", g.ExecutionMode)
	}
	if g.IterationFocus != IterationFocusBalanced {
		t.Fatalf("train focus must default to balanced, got %q", g.IterationFocus)
	}
}

func TestIterationFocusValidation(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedDomain(t, st)
	agent := seedAgent(t, st, "focus-agent")

	if _, err := gs.Create(ctx, Goal{
		Title: "bad focus", ProjectID: dom, AssigneeType: "agent", AssigneeID: agent,
		Status: "backlog", ExecutionMode: "train", IterationFocus: "fastest",
	}); err == nil || !strings.Contains(err.Error(), "iteration_focus") {
		t.Fatalf("invalid focus must be rejected, got %v", err)
	}
	if _, err := gs.Create(ctx, Goal{
		Title: "infer focus", ProjectID: dom, AssigneeType: "agent", AssigneeID: agent,
		Status: "backlog", ExecutionMode: "infer", IterationFocus: IterationFocusSpeed,
	}); err == nil || !strings.Contains(err.Error(), "only applies to train") {
		t.Fatalf("infer goal must reject focus, got %v", err)
	}
}

func TestIterationFocusReordersFindingsWithoutChangingScores(t *testing.T) {
	findings := []RsiFinding{
		{Category: "human_wait", Score: 90},
		{Category: "retry_amplification", Score: 80},
		{Category: "serial_chain", Score: 70},
	}
	sortFindingsByIterationFocus(findings, IterationFocusSpeed)
	if findings[0].Category != "serial_chain" || findings[1].Category != "human_wait" {
		t.Fatalf("speed focus order = %v, want serial_chain then human_wait", findings)
	}
	if findings[0].Score != 70 || findings[1].Score != 90 || findings[2].Score != 80 {
		t.Fatalf("focus sorting must not rewrite scores: %v", findings)
	}

	balanced := []RsiFinding{
		{Category: "human_wait", Score: 60},
		{Category: "serial_chain", Score: 90},
	}
	sortFindingsByIterationFocus(balanced, IterationFocusBalanced)
	if balanced[0].Category != "human_wait" {
		t.Fatalf("balanced focus must leave the input order untouched: %v", balanced)
	}
}

func TestCurrentIterationFocusUsesLatestLoopTaskForTheWorkflow(t *testing.T) {
	es, _, st, su, v := patchCluster(t, AcceptanceHITL)
	ctx := context.Background()
	for _, row := range []struct {
		id    string
		focus string
		at    string
	}{
		{id: "loop-old", focus: IterationFocusTool, at: "2026-12-04T01:00:00Z"},
		{id: "loop-new", focus: IterationFocusSpeed, at: "2026-12-04T02:00:00Z"},
	} {
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO goal (id,title,description,project_id,assignee_type,assignee_id,status,category,created_at,execution_mode,iteration_focus,blueprint_version_id)
			 VALUES (?,?,?,?,'agent','worker','backlog','hitl',?,'train',?,?)`,
			row.id, row.id, "loop direction", su.ProjectID, row.at, row.focus, v.ID); err != nil {
			t.Fatalf("seed loop goal: %v", err)
		}
	}
	if got := es.currentIterationFocus(ctx, su); got != IterationFocusSpeed {
		t.Fatalf("current iteration direction = %q, want %q", got, IterationFocusSpeed)
	}
}

func TestLoopCreateRequiresFrozenSquadEvalSuite(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedDomain(t, st)
	squadID, _, blueprintID, versionID, _ := seedSquadWorkflow(t, st, "loop-guard")
	base := Goal{
		Title: "loop round", ProjectID: dom, AssigneeType: "squad", AssigneeID: squadID,
		Status: "backlog", Category: AcceptanceHITL, ExecutionMode: "train",
		BlueprintVersionID: versionID, RequireEvalSuite: true,
	}
	if _, err := gs.Create(ctx, base); err == nil || !strings.Contains(err.Error(), "还没有评测集") {
		t.Fatalf("missing suite must block the Loop task, got %v", err)
	}

	insertSuite := func(status string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO eval_suite (id,project_id,squad_id,blueprint_id,blueprint_version_id,version,source,status,case_count,content_hash,created_at,frozen_at)
			 VALUES (?,?,?,?,?,1,'conversation',?,0,'',?,'')`,
			"suite-"+status, dom, squadID, blueprintID, versionID, status, nowRFC3339()); err != nil {
			t.Fatalf("seed eval suite: %v", err)
		}
	}
	insertSuite(SuiteDraft)
	if _, err := gs.Create(ctx, base); err == nil || !strings.Contains(err.Error(), "草稿") {
		t.Fatalf("draft suite must ask for freezing first, got %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE eval_suite SET status='frozen' WHERE id='suite-draft'`); err != nil {
		t.Fatal(err)
	}
	g, err := gs.Create(ctx, base)
	if err != nil {
		t.Fatalf("frozen suite must allow the Loop task: %v", err)
	}
	if g.IterationFocus != IterationFocusBalanced {
		t.Fatalf("Loop task focus default = %q", g.IterationFocus)
	}
}
