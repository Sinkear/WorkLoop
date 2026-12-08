package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
)

type fakeRunnerForCost struct{}

func (fakeRunnerForCost) RunWorkflow(_ context.Context, _ WorkflowRequest) (WorkflowOutcome, error) {
	return WorkflowOutcome{Artifact: "x"}, nil
}

type fakeGoalRunnerGoals struct {
	mu            sync.Mutex
	created       Goal
	activated     []string
	statuses      []string
	statusIndex   int
	cancelled     []string
	cancelErr     error
	cancelContext context.Context
}

func (f *fakeGoalRunnerGoals) Create(_ context.Context, g Goal) (*Goal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g.ID = "runner-created-probe"
	g.Status = "backlog"
	f.created = g
	return &g, nil
}

func (f *fakeGoalRunnerGoals) Activate(_ context.Context, id string) (*Goal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.created.ID {
		return nil, fmt.Errorf("activate unknown goal %s", id)
	}
	f.activated = append(f.activated, id)
	f.statuses = append(f.statuses, "active")
	f.statusIndex++
	return &Goal{ID: id, Status: "active"}, nil
}

func (f *fakeGoalRunnerGoals) Get(_ context.Context, id string) (*Goal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.created.ID || len(f.statuses) == 0 {
		return nil, fmt.Errorf("unknown goal %s", id)
	}
	if f.statusIndex >= len(f.statuses) {
		f.statusIndex = len(f.statuses) - 1
	}
	return &Goal{ID: id, Status: f.statuses[f.statusIndex]}, nil
}

func (f *fakeGoalRunnerGoals) Cancel(ctx context.Context, id string) (*Goal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	f.cancelled = append(f.cancelled, id)
	f.cancelContext = ctx
	return &Goal{ID: id, Status: "cancelled"}, nil
}

func (f *fakeGoalRunnerGoals) cancelledIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancelled...)
}

func TestGoalWorkflowRunnerCollectsCostAndProbeContext(t *testing.T) {
	_, _, _, st := newTestCluster(t)
	r := &GoalWorkflowRunner{Store: st}
	ctx := context.Background()
	worker := seedAgent(t, st, "cost-worker")
	dom := seedLevelDomain(t, st, "cost-domain", AcceptanceHITL)
	goalID := newID()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,blueprint_version_id,source_ref,execution_context)
		 VALUES (?,?,?,?,?,?,?,?,?,?)`, goalID, "cost probe", dom, "agent", worker, "active", now(), "bpv-1", "rsi:training:test", GoalExecutionContextProbe); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	var got string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(execution_context,'') FROM goal WHERE id=?`, goalID).Scan(&got); err != nil {
		t.Fatal(err)
	} else if got != GoalExecutionContextProbe {
		t.Fatalf("execution_context = %q, want probe", got)
	}
	seedRuns := []struct {
		id      string
		session string
		cost    float64
		summary string
	}{
		{"r1", "s1", 1.25, "first"},
		{"r2", "s1", 1.50, "second"},
		{"r3", "s2", 0.25, "third"},
		{"r4", "", 0.75, ""},
	}
	for _, sr := range seedRuns {
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO run (id,goal_id,agent_id,status,session_id,cost_usd,result_summary,queued_at,created_at)
			 VALUES (?,?,?,?,?,?,?,?,?)`, sr.id, goalID, worker, "completed", sr.session, sr.cost, sr.summary, now(), now()); err != nil {
			t.Fatalf("seed run %s: %v", sr.id, err)
		}
	}
	artifact, runID, cost, err := r.collect(ctx, goalID)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if cost != 2.5 {
		t.Fatalf("cost = %v, want 2.5 (latest per session)", cost)
	}
	if runID != "r3" || !strings.Contains(artifact, "third") {
		t.Fatalf("artifact/run id lost: %q %q", artifact, runID)
	}
}

func TestGoalWorkflowRunnerTimeoutCancelsProbeGoal(t *testing.T) {
	_, _, _, st := newTestCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "timeout-worker")
	dom := seedLevelDomain(t, st, "timeout-domain", AcceptanceHITL)
	bs := NewBlueprintService(st, events.NewBus())
	_ = seedPublishedContent(t, bs, "timeout-probe", strings.ReplaceAll(bpJSON("timeout probe", "finish"), "agent:WORKER", "agent:"+worker))
	gs := NewGoalService(st, events.NewBus())
	r := &GoalWorkflowRunner{Goals: gs, Store: st, Timeout: 30 * time.Millisecond, PollEvery: 10 * time.Millisecond, AssigneeType: "agent", AssigneeID: worker}
	_, err := r.RunWorkflow(ctx, WorkflowRequest{
		ProjectID: dom, BlueprintVersionID: seedPublishedContent(t, bs, "timeout-probe-2", strings.ReplaceAll(bpJSON("timeout probe", "finish"), "agent:WORKER", "agent:"+worker)).ID, Title: "timeout probe", Prompt: "work",
		BudgetUSD: 1,
	})
	if err == nil {
		t.Fatal("timeout must return an error")
	}
	t.Logf("timeout error: %v", err)
	var goalID string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id FROM goal WHERE execution_context=? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		GoalExecutionContextProbe).Scan(&goalID); err != nil {
		t.Fatalf("find runner-created probe goal: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		g, gerr := gs.Get(ctx, goalID)
		if gerr != nil {
			t.Fatalf("get goal: %v", gerr)
		}
		if g.Status == "cancelled" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe goal must be cancelled on timeout, status=%q", g.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGoalWorkflowRunnerReviewCancelsProbeGoal(t *testing.T) {
	goals := &fakeGoalRunnerGoals{statuses: []string{"active", "review"}}
	r := &GoalWorkflowRunner{Goals: goals, Store: newTestStore(t), AssigneeType: "agent", AssigneeID: "worker", Timeout: time.Minute, PollEvery: time.Minute}
	_, err := r.RunWorkflow(context.Background(), WorkflowRequest{Title: "probe", Prompt: "work", BudgetUSD: 1})
	if err == nil || !strings.Contains(err.Error(), "human review gate") {
		t.Fatalf("review branch must return an error, got %v", err)
	}
	cancelled := goals.cancelledIDs()
	if len(cancelled) != 1 || cancelled[0] != goals.created.ID {
		t.Fatalf("review branch must abandon the created probe, cancelled=%v created=%q", cancelled, goals.created.ID)
	}
	if goals.created.ExecutionContext != GoalExecutionContextProbe {
		t.Fatalf("created probe execution_context = %q, want %q", goals.created.ExecutionContext, GoalExecutionContextProbe)
	}
}

func TestGoalWorkflowRunnerContextCancelAbandonsProbeGoal(t *testing.T) {
	goals := &fakeGoalRunnerGoals{statuses: []string{"active"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &GoalWorkflowRunner{Goals: goals, Store: newTestStore(t), AssigneeType: "agent", AssigneeID: "worker", Timeout: time.Minute, PollEvery: time.Minute}
	cancel()
	_, err := r.RunWorkflow(ctx, WorkflowRequest{Title: "probe", Prompt: "work", BudgetUSD: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("request cancel must propagate, got %v", err)
	}
	cancelled := goals.cancelledIDs()
	if len(cancelled) != 1 || cancelled[0] != goals.created.ID {
		t.Fatalf("context cancel must abandon the created probe, cancelled=%v created=%q", cancelled, goals.created.ID)
	}
	goals.mu.Lock()
	abandonContext := goals.cancelContext
	goals.mu.Unlock()
	if abandonContext == nil || abandonContext.Err() == nil {
		t.Fatalf("abandonment must use a fresh context, got %v", abandonContext)
	}
}

func TestLifecycleExcludesProbeAndIncludesTrainGoal(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	rsi := NewRSIService(st, events.NewBus())
	ctx := context.Background()
	worker := seedAgent(t, st, "lifecycle-worker")
	domain := seedLevelDomain(t, st, "lifecycle-domain", AcceptanceHOOTL)

	probe, err := gs.Create(ctx, Goal{
		Title: "probe goal", ProjectID: domain, AssigneeType: "agent", AssigneeID: worker,
		SourceRef: "rsi:training:lifecycle", ExecutionContext: GoalExecutionContextProbe,
	})
	if err != nil {
		t.Fatalf("create probe: %v", err)
	}
	if _, err := gs.Activate(ctx, probe.ID); err != nil {
		t.Fatalf("activate probe: %v", err)
	}
	train, err := gs.Create(ctx, Goal{
		Title: "train goal", ProjectID: domain, AssigneeType: "agent", AssigneeID: worker,
		ExecutionMode: "train", ExecutionContext: GoalExecutionContextTrain,
	})
	if err != nil {
		t.Fatalf("create train: %v", err)
	}
	if _, err := gs.Activate(ctx, train.ID); err != nil {
		t.Fatalf("activate train: %v", err)
	}

	loops, err := rsi.Lifecycle(ctx, domain, 1)
	if err != nil {
		t.Fatalf("lifecycle: %v", err)
	}
	if len(loops) != 1 {
		t.Fatalf("Lifecycle returned %d rows, want only the train goal: %+v", len(loops), loops)
	}
	if loops[0].GoalID != train.ID || loops[0].ExecutionMode != "train" {
		t.Fatalf("Lifecycle row = %+v, want train goal %q", loops[0], train.ID)
	}
}
