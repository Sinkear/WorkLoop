package service

import (
	"context"
	"strings"
	"testing"
	"time"
)

// guardCheckingGoals enforces the real goal-creation guard while keeping the
// lifecycle scripted: Create delegates to the real GoalService (so a bad owner
// is rejected exactly as in production), the rest terminates immediately.
type guardCheckingGoals struct {
	gs      *GoalService
	created Goal
}

func (g *guardCheckingGoals) Create(ctx context.Context, goal Goal) (*Goal, error) {
	out, err := g.gs.Create(ctx, goal)
	if err != nil {
		return nil, err
	}
	g.created = *out
	return out, nil
}

func (g *guardCheckingGoals) Activate(_ context.Context, id string) (*Goal, error) {
	return &Goal{ID: id, Status: "active"}, nil
}

func (g *guardCheckingGoals) Get(_ context.Context, id string) (*Goal, error) {
	return &Goal{ID: id, Status: "done"}, nil
}

func (g *guardCheckingGoals) Cancel(_ context.Context, id string) (*Goal, error) {
	return &Goal{ID: id, Status: "cancelled"}, nil
}

// A probe over a squad-owned workflow must create a goal owned by that squad,
// or the workflow-ownership guard rejects the pin.
func TestGoalWorkflowRunnerUsesSuiteSquadAsProbeOwner(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedLevelDomain(t, st, "probe-squad-domain", AcceptanceHITL)
	squadID, _, _, versionID, _ := seedSquadWorkflow(t, st, "probe-squad")

	goals := &guardCheckingGoals{gs: gs}
	r := &GoalWorkflowRunner{Goals: goals, Store: st, Timeout: time.Second, PollEvery: time.Millisecond}
	if _, err := r.RunWorkflow(ctx, WorkflowRequest{
		ProjectID: dom, BlueprintVersionID: versionID, SquadID: squadID,
		Title: "probe", Prompt: "work", BudgetUSD: 1,
	}); err != nil {
		t.Fatalf("squad-owned probe must create its goal: %v", err)
	}
	if goals.created.AssigneeType != "squad" || goals.created.AssigneeID != squadID {
		t.Fatalf("probe owner = %q/%q, want squad/%q", goals.created.AssigneeType, goals.created.AssigneeID, squadID)
	}
}

// A legacy blueprint with no owning squad keeps the deployment-level identity.
func TestGoalWorkflowRunnerFallsBackToConfiguredIdentity(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedLevelDomain(t, st, "legacy-probe-domain", AcceptanceHITL)
	worker := seedAgent(t, st, "legacy-probe-worker")

	goals := &guardCheckingGoals{gs: gs}
	r := &GoalWorkflowRunner{Goals: goals, Store: st, Timeout: time.Second, PollEvery: time.Millisecond,
		AssigneeType: "agent", AssigneeID: worker}
	if _, err := r.RunWorkflow(ctx, WorkflowRequest{ProjectID: dom, Title: "probe", Prompt: "work", BudgetUSD: 1}); err != nil {
		t.Fatalf("legacy probe: %v", err)
	}
	if goals.created.AssigneeType != "agent" || goals.created.AssigneeID != worker {
		t.Fatalf("legacy probe owner = %q/%q, want agent/%q", goals.created.AssigneeType, goals.created.AssigneeID, worker)
	}

	rMissing := &GoalWorkflowRunner{Goals: goals, Store: st, Timeout: time.Second, PollEvery: time.Millisecond}
	if _, err := rMissing.RunWorkflow(ctx, WorkflowRequest{ProjectID: dom, Title: "probe", Prompt: "work", BudgetUSD: 1}); err == nil ||
		!strings.Contains(err.Error(), "no training assignee") {
		t.Fatalf("legacy probe without an identity must fail loudly, got %v", err)
	}
}

// Both probe construction points must carry the suite's squad into CaseInput so
// the runner can derive the goal owner from it.
func TestEvalInputsCarrySuiteSquad(t *testing.T) {
	ctx := context.Background()

	// ValidateCase (two-sided reference implementation).
	es, dom := evalCluster(t)
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatalf("create suite: %v", err)
	}
	if _, err := es.st.DB().ExecContext(ctx,
		`UPDATE eval_suite SET squad_id=? WHERE id=?`, "sq-input", su.ID); err != nil {
		t.Fatalf("bind squad: %v", err)
	}
	c, err := es.AddCase(ctx, su.ID, sampleCase("build", true))
	if err != nil {
		t.Fatalf("add case: %v", err)
	}
	vex := &fakeExecutor{}
	if _, _, err := es.ValidateCase(ctx, c.ID, vex, vex); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(vex.seen) == 0 || vex.seen[0].SquadID != "sq-input" {
		t.Fatalf("ValidateCase must carry the suite squad, got %+v", vex.seen)
	}

	// evalAndRecord (round arm).
	es2, su2, cases2, candidate := trainingCluster(t, 5, 1)
	su2.SquadID = "sq-round"
	rex := &scriptedExecutor{}
	if _, _, err := es2.evalAndRecord(ctx, su2, cases2[0], candidate, PhaseSmoke, &EvalRound{RoundNo: 1}, rex, rex); err != nil {
		t.Fatalf("evalAndRecord: %v", err)
	}
	if len(rex.ran) == 0 || rex.ran[0].SquadID != "sq-round" {
		t.Fatalf("evalAndRecord must carry the suite squad, got %+v", rex.ran)
	}
}

// The ownership guard must not be relaxed: an agent-owned goal still cannot pin
// a squad-owned workflow version.
func TestProbeOwnerGuardStillRejectsAgentOwnedSquadWorkflow(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	dom := seedLevelDomain(t, st, "guard-domain", AcceptanceHITL)
	_, _, _, versionID, _ := seedSquadWorkflow(t, st, "guard-squad")
	worker := seedAgent(t, st, "guard-agent")
	if _, err := gs.Create(ctx, Goal{
		Title: "agent owned probe", ProjectID: dom, BlueprintVersionID: versionID,
		AssigneeType: "agent", AssigneeID: worker, ExecutionContext: GoalExecutionContextProbe,
	}); err == nil || !strings.Contains(err.Error(), "different squad") {
		t.Fatalf("agent-owned goal must still be rejected for a squad workflow, got %v", err)
	}
}

// The round direction reaches the goal description only; it must not be written
// into Goal.IterationFocus (infer-mode goals reject that field).
func TestProbeRoundDirectionStaysInDescription(t *testing.T) {
	goals := &fakeGoalRunnerGoals{statuses: []string{"done", "done"}}
	r := &GoalWorkflowRunner{Goals: goals, Store: newTestStore(t), AssigneeType: "agent", AssigneeID: "worker",
		Timeout: time.Minute, PollEvery: time.Millisecond}
	if _, err := r.RunWorkflow(context.Background(), WorkflowRequest{
		Title: "probe", Prompt: "work", BudgetUSD: 1, IterationFocus: IterationFocusSpeed,
	}); err != nil {
		t.Fatalf("probe with a round direction: %v", err)
	}
	if goals.created.IterationFocus != "" {
		t.Fatalf("round direction must not land in Goal.IterationFocus, got %q", goals.created.IterationFocus)
	}
	if !strings.Contains(goals.created.Description, "当前迭代轮次方向") {
		t.Fatalf("round direction must travel in the description, got %q", goals.created.Description)
	}
}
