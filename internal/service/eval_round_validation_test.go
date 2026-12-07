package service

import (
	"context"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

func TestRunRoundRejectsForeignCandidateBeforeCreatingRound(t *testing.T) {
	es, su, _, candidate := trainingCluster(t, 5, 1)
	ctx := context.Background()
	seedPinnedVersion(t, es.st, "foreign-version")
	ex := &scriptedExecutor{
		passByVersion: map[string]map[string]bool{"base": {}, "other": {}, candidate: {}},
		costByVersion: map[string]float64{"base": 1, "other": 1, candidate: 1},
	}
	_, _, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: "foreign-version",
		Executor: ex, Judge: ex,
	})
	if err == nil {
		t.Fatal("RunRound must reject a candidate from another workflow")
	}
	var rounds int
	if err := es.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM eval_round WHERE suite_id=?`, su.ID).Scan(&rounds); err != nil {
		t.Fatal(err)
	}
	if rounds != 0 {
		t.Fatalf("a rejected candidate must not create a round, got %d", rounds)
	}
	var runs int
	if err := es.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM eval_run WHERE suite_id=?`, su.ID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("a rejected candidate must not execute, got %d run(s)", runs)
	}
}

func TestRunRoundRejectsMissingCandidate(t *testing.T) {
	es, su, _, _ := trainingCluster(t, 5, 1)
	ex := &scriptedExecutor{
		passByVersion: map[string]map[string]bool{"base": {}, "other": {}},
		costByVersion: map[string]float64{"base": 1, "other": 1},
	}
	if _, _, err := es.RunRound(context.Background(), RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: "does-not-exist",
		Executor: ex, Judge: ex,
	}); err == nil {
		t.Fatal("RunRound must reject a missing candidate version")
	}
}

func TestJudgeAndProposerGoalsShareProbeContext(t *testing.T) {
	st := newTestStore(t)
	gs := NewGoalService(st, events.NewBus())
	if _, err := gs.st.DB().Exec(`INSERT INTO goal (id,title,status,created_at,execution_context) VALUES ('g-judge','judge','active',?,'probe')`, now()); err != nil {
		t.Fatal(err)
	}
	if !IsProbeExecutionContext(GoalExecutionContextProbe) {
		t.Fatal("probe context predicate must recognize judges and proposers")
	}
}
