package service

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
)

// seedLoopFixture builds one two-round training lineage plus a third task with
// no runtime usage. The rows are inserted directly because these read models
// only join existing tables — the test is about the SQL shape staying aligned
// with the schema (a missing column here used to surface as a 500 in the UI).
func seedLoopFixture(t *testing.T) (*RSIService, *RunService) {
	t.Helper()
	st := newTestStore(t)
	now := time.Now().UTC()
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.DB().Exec(q, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	mustExec(`INSERT INTO domain(id,type,name,created_at) VALUES('d1','repo','演示项目',?)`, ts(9*24*time.Hour))
	mustExec(`INSERT INTO blueprint(id,name,created_at) VALUES('bp1','发布工作流',?)`, ts(8*24*time.Hour))
	mustExec(`INSERT INTO blueprint_version(id,blueprint_id,version,content,content_hash,status,created_at)
	          VALUES('bpv1','bp1',1,'{}','h1','published',?)`, ts(8*24*time.Hour))
	mustExec(`INSERT INTO blueprint_version(id,blueprint_id,version,content,content_hash,status,created_at)
	          VALUES('bpv2','bp1',2,'{}','h2','draft',?)`, ts(24*time.Hour))
	mustExec(`INSERT INTO goal(id,title,status,project_id,execution_mode,blueprint_version_id,created_at)
	          VALUES('g1','第一轮','done','d1','train','bpv1',?)`, ts(7*24*time.Hour))
	mustExec(`INSERT INTO goal(id,title,status,project_id,execution_mode,blueprint_version_id,created_at)
	          VALUES('g2','第二轮','backlog','d1','train','bpv2',?)`, ts(24*time.Hour))
	mustExec(`INSERT INTO goal(id,title,status,project_id,execution_mode,created_at)
	          VALUES('g3','没有 usage 的任务','done','d1','infer',?)`, ts(2*24*time.Hour))
	mustExec(`INSERT INTO training_session(id,goal_id,blueprint_id,blueprint_version_id,status,node_count,
	          critical_path_ms,parallel_speedup,finding_count,started_at)
	          VALUES('s1','g1','bp1','bpv1','ready',7,754000,2.4,3,?)`, ts(7*24*time.Hour))
	mustExec(`INSERT INTO training_session(id,goal_id,blueprint_id,blueprint_version_id,status,started_at)
	          VALUES('s2','g2','bp1','bpv2','waiting',?)`, ts(24*time.Hour))
	mustExec(`INSERT INTO eval_suite(id,project_id,blueprint_id,blueprint_version_id,version,status,case_count,created_at,frozen_at)
	          VALUES('su1','d1','bp1','bpv1',1,'frozen',6,?,?)`, ts(6*24*time.Hour), ts(6*24*time.Hour))
	mustExec(`INSERT INTO eval_suite(id,project_id,blueprint_id,blueprint_version_id,version,status,case_count,created_at)
	          VALUES('su2','d1','bp1','bpv2',2,'draft',8,?)`, ts(24*time.Hour))
	mustExec(`INSERT INTO eval_round(suite_id,suite_version,round_no,patch_status,smoke_cases,smoke_passed,pairs_wins,pairs_losses,p_value,created_at)
	          VALUES('su1',1,1,'admitted',6,6,5,1,0.03,?)`, ts(6*24*time.Hour))
	mustExec(`INSERT INTO blueprint_proposal(id,blueprint_id,base_version_id,title,status,created_at)
	          VALUES('p1','bp1','bpv1','把评审节点前移','pending',?)`, ts(2*24*time.Hour))
	mustExec(`INSERT INTO runtime(id,name,created_at) VALUES('rt1','test-runtime',?)`, ts(9*24*time.Hour))
	mustExec(`INSERT INTO agent(id,name,runtime_id,created_at) VALUES('a1','test-agent','rt1',?)`, ts(9*24*time.Hour))
	mustExec(`INSERT INTO run(id,goal_id,agent_id,status,session_id,context_used,context_size,cost_usd,cost_currency,tokens_est,
	          queued_at,started_at,finished_at,created_at)
	          VALUES('r1','g1','a1','done','sess-a',120000,200000,1.234,'USD',150000,?,?,?,?)`,
		ts(7*24*time.Hour+3*time.Hour), ts(7*24*time.Hour+2*time.Hour), ts(7*24*time.Hour+time.Hour), ts(7*24*time.Hour))
	mustExec(`INSERT INTO run(id,goal_id,agent_id,status,session_id,context_used,context_size,cost_usd,cost_currency,
	          tokens_in,tokens_out,tokens_total,queued_at,started_at,finished_at,created_at)
	          VALUES('r2','g1','a1','done','sess-b',40000,128000,0.31,'USD',10000,2000,12000,?,?,?,?)`,
		ts(7*24*time.Hour+3*time.Hour), ts(7*24*time.Hour+2*time.Hour+30*time.Minute), ts(7*24*time.Hour+2*time.Hour), ts(7*24*time.Hour))
	mustExec(`INSERT INTO sub_goal(id,goal_id,title,assignee_id,status,created_at)
	          VALUES('sg1','g2','节点一','a1','verified',?)`, ts(23*time.Hour))
	mustExec(`INSERT INTO sub_goal(id,goal_id,title,assignee_id,status,created_at)
	          VALUES('sg2','g2','节点二','a1','verified',?)`, ts(22*time.Hour))
	mustExec(`INSERT INTO sub_goal(id,goal_id,title,assignee_id,status,created_at)
	          VALUES('sg3','g2','节点三','a1','running',?)`, ts(21*time.Hour))
	mustExec(`INSERT INTO run(id,goal_id,agent_id,status,session_id,queued_at,created_at)
	          VALUES('r3','g2','a1','running','sess-c',?,?)`, ts(21*time.Hour), ts(21*time.Hour))

	return NewRSIService(st, events.NewBus()), NewRunService(st, events.NewBus())
}

func TestLifecycleTwoRounds(t *testing.T) {
	rsi, _ := seedLoopFixture(t)
	loops, err := rsi.Lifecycle(context.Background(), "d1", 90)
	if err != nil {
		t.Fatalf("lifecycle: %v", err)
	}
	if len(loops) != 2 {
		t.Fatalf("want 2 training loops (g3 is not train), got %d", len(loops))
	}
	byGoal := map[string]TrainingLoop{}
	for _, l := range loops {
		byGoal[l.GoalID] = l
	}
	first, second := byGoal["g1"], byGoal["g2"]
	if first.RoundNo != 1 || second.RoundNo != 2 {
		t.Fatalf("round numbers: g1=%d g2=%d", first.RoundNo, second.RoundNo)
	}
	if first.NextGoal == nil || first.NextGoal.ID != "g2" {
		t.Fatalf("g1 should point at the next round, got %+v", first.NextGoal)
	}
	if first.Suite == nil || first.Suite.ID != "su1" || first.EvalRound == nil || first.EvalRound.PatchStatus != "admitted" {
		t.Fatalf("g1 suite/eval round wrong: %+v %+v", first.Suite, first.EvalRound)
	}
	if first.Proposal != nil {
		t.Fatalf("the pending proposal belongs to the NEXT round, not g1: %+v", first.Proposal)
	}
	if second.Suite == nil || second.Suite.ID != "su2" {
		t.Fatalf("g2 suite = %+v", second.Suite)
	}
	if second.Proposal == nil || second.Proposal.Status != "pending" {
		t.Fatalf("g2 should show the pending proposal: %+v", second.Proposal)
	}
	if second.BlueprintName != "发布工作流" || second.BlueprintVersion != 2 {
		t.Fatalf("blueprint attribution: %q v%d", second.BlueprintName, second.BlueprintVersion)
	}
	if second.SubGoalTotal != 3 || second.SubGoalDone != 2 {
		t.Fatalf("sub-goal progress: %d/%d, want 2/3", second.SubGoalDone, second.SubGoalTotal)
	}
	if second.ActiveRuns != 1 {
		t.Fatalf("active runs = %d, want 1", second.ActiveRuns)
	}
}

func TestTaskUsageRollup(t *testing.T) {
	_, runs := seedLoopFixture(t)
	tasks, err := runs.TaskUsage(context.Background(), 90)
	if err != nil {
		t.Fatalf("task usage: %v", err)
	}
	byGoal := map[string]TaskUsage{}
	for _, u := range tasks {
		byGoal[u.GoalID] = u
	}
	g1, ok := byGoal["g1"]
	if !ok {
		t.Fatalf("g1 missing from usage rollup: %+v", tasks)
	}
	// Context comes from the fullest session, not column-wise maxima.
	if g1.ContextUsed != 120000 || g1.ContextSize != 200000 || math.Abs(g1.ContextPct-0.6) > 0.0001 {
		t.Fatalf("context = %d/%d %.3f", g1.ContextUsed, g1.ContextSize, g1.ContextPct)
	}
	if !g1.HasUsage {
		t.Fatal("g1 should be marked as having usage")
	}
	// Token total: r1 is estimated from accumulated context occupancy
	// (150k), r2 has exact end-turn counters (12k). Sum = 162k, and the
	// task is flagged estimated because one run fell back.
	if g1.TokensUsed != 162000 || g1.TokensIn != 10000 || g1.TokensOut != 2000 {
		t.Fatalf("tokens = used %d in %d out %d, want 162000/10000/2000", g1.TokensUsed, g1.TokensIn, g1.TokensOut)
	}
	if !g1.TokensEstimated {
		t.Fatal("g1 mixes an estimated run; tokens_estimated must be true")
	}
	// SUM(julianday(...) * 86400000) is a REAL in SQLite; scanning it directly
	// into DurationMS(int64) used to fail with "converting driver.Value type
	// float64 ... to a int64". The query now rounds+casts, and this fixture has
	// real started/finished values so the regression stays covered.
	if math.Abs(float64(g1.DurationMS)-1.5*float64(time.Hour/time.Millisecond)) > 1 {
		t.Fatalf("duration = %dms, want 1.5h", g1.DurationMS)
	}
	if g3 := byGoal["g3"]; g3.HasUsage || g3.TokensUsed != 0 {
		t.Fatalf("g3 must be 未采集, not zero usage: %+v", g3)
	}
	if _, ok := byGoal["g2"]; ok {
		t.Fatal("backlog tasks stay out of the cost page")
	}
}
