package service

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
)

// scriptedExecutor answers pass/fail per (workflow version, case) so a round
// can be staged without a real runner. Degraded arms always fail: that is what
// the two-sided validation needs to see.
type scriptedExecutor struct {
	passByVersion map[string]map[string]bool // versionID → caseID → passes
	costByVersion map[string]float64
	ran           []CaseInput
	judged        []CaseInput
}

func (s *scriptedExecutor) RunCase(_ context.Context, in CaseInput) (CaseOutput, error) {
	s.ran = append(s.ran, in)
	return CaseOutput{
		Artifact: "art:" + in.BlueprintVersionID + "/" + in.CaseID,
		CostUSD:  0.25,
	}, nil
}

func (s *scriptedExecutor) JudgeCase(_ context.Context, in CaseInput, _ string, points []EvalPoint) ([]PointVerdict, error) {
	s.judged = append(s.judged, in)
	pass := true
	if in.Degraded {
		pass = false
	} else if table, ok := s.passByVersion[in.BlueprintVersionID]; ok {
		if v, found := table[in.CaseID]; found {
			pass = v
		}
	}
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		out = append(out, PointVerdict{PointID: p.ID, Verdict: verdictOf(pass), Evidence: []string{"art"}})
	}
	return out, nil
}

// trainingCluster builds a frozen suite with n validated cases (the first
// smokeCount flagged smoke).
func trainingCluster(t *testing.T, n, smokeCount int) (*EvalService, *EvalSuite, []EvalCase, string) {
	t.Helper()
	es, dom := evalCluster(t)
	ctx := context.Background()
	base, err := es.blueprints.GetVersion(ctx, "base")
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	candDraft, err := es.blueprints.NewDraft(ctx, base.BlueprintID, "test candidate")
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	su, err := es.CreateSuite(ctx, EvalSuite{DomainID: dom, BlueprintVersionID: "base"})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	ex := &scriptedExecutor{}
	var cases []EvalCase
	for i := 0; i < n; i++ {
		c := sampleCase("case-"+string(rune('a'+i)), true)
		c.Smoke = i < smokeCount
		added, err := es.AddCase(ctx, su.ID, c)
		if err != nil {
			t.Fatalf("case: %v", err)
		}
		if _, fails, err := es.ValidateCase(ctx, added.ID, ex, ex); err != nil || len(fails) > 0 {
			t.Fatalf("validate: %v %v", err, fails)
		}
		cases = append(cases, *added)
	}
	frozen, err := es.FreezeSuite(ctx, su.ID)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	full, err := es.ListCases(ctx, frozen.ID)
	if err != nil {
		t.Fatalf("cases: %v", err)
	}
	return es, frozen, full, candDraft.ID
}

func countRuns(t *testing.T, es *EvalService, suiteID, phase string) int {
	t.Helper()
	var n int
	if err := es.st.DB().QueryRow(`SELECT COUNT(*) FROM eval_run WHERE suite_id=? AND phase=?`, suiteID, phase).Scan(&n); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	return n
}

func TestRoundSmokeFailureWritesNoFullRows(t *testing.T) {
	es, su, cases, candidate := trainingCluster(t, 7, 2)
	ctx := context.Background()
	_ = cases
	cand := map[string]bool{}
	for _, c := range cases {
		cand[c.ID] = false // every smoke probe fails
	}
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": {}, candidate: cand}}
	round, res, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: candidate,
		Config: RoundConfig{SmokeCases: 2}, Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("run round: %v", err)
	}
	if res.Accepted {
		t.Fatalf("a smoke failure must not be admitted")
	}
	if round.PatchStatus != "rejected" || round.SmokePassed != 0 {
		t.Fatalf("round = %s passed=%d, want rejected/0", round.PatchStatus, round.SmokePassed)
	}
	if n := countRuns(t, es, su.ID, PhaseFull); n != 0 {
		t.Fatalf("A8: smoke failure produced %d full row(s), want 0", n)
	}
	if n := countRuns(t, es, su.ID, PhaseSmoke); n != 2 {
		t.Fatalf("smoke rows = %d, want 2", n)
	}
}

func TestRoundAdmitsSignificantPairedWin(t *testing.T) {
	es, su, cases, candidate := trainingCluster(t, 7, 2) // 5 non-smoke cases = min_pairs
	ctx := context.Background()
	base := map[string]bool{}
	cand := map[string]bool{}
	for _, c := range cases {
		base[c.ID] = false
		cand[c.ID] = true
	}
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": base, candidate: cand}, costByVersion: map[string]float64{"base": 1, candidate: 1}}
	round, res, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: candidate,
		Config: RoundConfig{SmokeCases: 2}, Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("run round: %v", err)
	}
	if !res.Accepted {
		t.Fatalf("5-0 paired win must be admitted, reasons=%v", res.Reasons)
	}
	if round.PatchStatus != "admitted" || round.PairsWins != 5 || round.PairsLosses != 0 {
		t.Fatalf("round = %s wins=%d losses=%d", round.PatchStatus, round.PairsWins, round.PairsLosses)
	}
	if countRuns(t, es, su.ID, PhaseFull) != 10 {
		t.Fatalf("full rows = %d, want 10 (2 arms × 5 cases)", countRuns(t, es, su.ID, PhaseFull))
	}
}

func TestRoundRefusesInsufficientPairs(t *testing.T) {
	es, su, _, candidate := trainingCluster(t, 3, 1) // only 2 non-smoke cases
	ctx := context.Background()
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": {}, "cand": {}}}
	round, res, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: candidate,
		Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("run round: %v", err)
	}
	if res.Accepted || round.PatchStatus != "rejected" {
		t.Fatalf("round must be rejected for <5 pairs, got %s", round.PatchStatus)
	}
	if !strings.Contains(strings.Join(res.Reasons, " "), "at least 5") {
		t.Fatalf("reason must name the pair minimum: %v", res.Reasons)
	}
	if n := countRuns(t, es, su.ID, PhaseFull); n != 0 {
		t.Fatalf("insufficient pairs produced %d full row(s)", n)
	}
}

// A7: the rubric must be structurally unable to reach the executor. This is a
// type-level assertion, not a runtime scan: if someone adds Points back to
// CaseInput, this test fails before any trace can leak.
func TestExecutorInputCarriesNoRubric(t *testing.T) {
	typ := reflect.TypeOf(CaseInput{})
	forbidden := map[string]bool{"points": true, "rubric": true, "verdicts": true, "checks": true}
	for i := 0; i < typ.NumField(); i++ {
		name := strings.ToLower(typ.Field(i).Name)
		if forbidden[name] {
			t.Fatalf("CaseInput must not carry %q — the runner would see its own answer key", name)
		}
	}
	es, su, _, candidate := trainingCluster(t, 7, 2)
	ctx := context.Background()
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": {}, "cand": {}}}
	if _, _, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: candidate,
		Executor: ex, Judge: ex,
	}); err != nil {
		t.Fatalf("run round: %v", err)
	}
	for _, in := range ex.ran {
		if !strings.HasPrefix(in.Prompt, "修复") {
			t.Fatalf("runner input lost the prompt: %q", in.Prompt)
		}
	}
	if len(ex.judged) == 0 || len(ex.judged) != len(ex.ran) {
		t.Fatalf("judge must see every run: ran=%d judged=%d", len(ex.ran), len(ex.judged))
	}
}

func TestRoundBlockedByUnenforcedConstraint(t *testing.T) {
	es, su, _, candidate := trainingCluster(t, 7, 2)
	ctx := context.Background()
	dom := su.DomainID
	if _, err := es.AddConstraint(ctx, Constraint{DomainID: dom, Text: "must not touch tests", Source: "system"}); err != nil {
		t.Fatalf("constraint: %v", err)
	}
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": {}, "cand": {}}}
	_, _, err := es.RunRound(ctx, RoundInput{
		SuiteID: su.ID, BaselineVersionID: "base", CandidateVersionID: candidate,
		Executor: ex, Judge: ex,
	})
	var blocked *TrainingBlockedError
	if !asTrainingBlocked(err, &blocked) {
		t.Fatalf("round must be refused by the training gate, got %v", err)
	}
	var n int
	if err := es.st.DB().QueryRow(`SELECT COUNT(*) FROM eval_round WHERE suite_id=?`, su.ID).Scan(&n); err != nil && err != sql.ErrNoRows {
		t.Fatalf("count rounds: %v", err)
	}
	if n != 0 {
		t.Fatalf("blocked training must not create a round row, got %d", n)
	}
}

func asTrainingBlocked(err error, target **TrainingBlockedError) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*TrainingBlockedError); ok {
		*target = e
		return true
	}
	return false
}

func TestRoundConfigCannotBeNegotiatedBelowTheFloor(t *testing.T) {
	// A caller-supplied config used to be taken at face value: min_pairs=1 turns
	// one win into "significant", and a huge tolerance turns any slowdown into a
	// pass. The floor is the design's, not a suggestion.
	got := RoundConfig{SmokeCases: 99, MinPairs: 1, EfficiencyTol: 100}.resolved()
	if got.SmokeCases != 10 || got.MinPairs != 5 || got.EfficiencyTol != 1 {
		t.Fatalf("config must clamp to the design floors: %+v", got)
	}
	if def := (RoundConfig{}).resolved(); def.SmokeCases != 3 || def.MinPairs != 5 || def.EfficiencyTol != 0.2 {
		t.Fatalf("defaults: %+v", def)
	}
}

func TestRoundRejectsAForeignBaseline(t *testing.T) {
	es, su, _, candidate := trainingCluster(t, 5, 1)
	ex := &scriptedExecutor{passByVersion: map[string]map[string]bool{"base": {}, "other": {}, candidate: {}}}
	_, _, err := es.RunRound(context.Background(), RoundInput{
		SuiteID: su.ID, BaselineVersionID: "other", CandidateVersionID: candidate,
		Executor: ex, Judge: ex,
	})
	if err == nil || !strings.Contains(err.Error(), "case set pins") {
		t.Fatalf("a baseline other than the pinned version must be refused, got %v", err)
	}
	if n := countRuns(t, es, su.ID, PhaseFull); n != 0 {
		t.Fatalf("a refused round must not spend runs, got %d", n)
	}
}
