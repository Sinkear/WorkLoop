package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
)

func TestAdmitCountsUnknownPointOnce(t *testing.T) {
	verdict := PointVerdict{PointID: "p1", Verdict: VerdictUnknown}
	got := Admit(AdmissionInput{Mandatory: []PointVerdict{verdict}, Verdicts: []PointVerdict{verdict}})
	if got.UnknownCount != 1 || !got.Escalate {
		t.Fatalf("mandatory unknown in both lists = %d, want 1; got %+v", got.UnknownCount, got)
	}
	got = Admit(AdmissionInput{Verdicts: []PointVerdict{{PointID: "optional", Verdict: VerdictUnknown}}})
	if got.UnknownCount != 1 || !got.Escalate {
		t.Fatalf("non-mandatory unknown = %d, want 1; got %+v", got.UnknownCount, got)
	}
	duplicate := []PointVerdict{{PointID: "p1", Verdict: VerdictUnknown}, {PointID: "p1", Verdict: VerdictUnknown}}
	got = Admit(AdmissionInput{Verdicts: duplicate, Mandatory: duplicate})
	if got.UnknownCount != 1 {
		t.Fatalf("duplicate unknown IDs = %d, want 1", got.UnknownCount)
	}
}

func TestRecordRunRetryRoundsAreDistinct(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	cases := addValidatedCases(t, es, su.ID, 5)
	c := cases[0]
	if _, err := es.FreezeSuite(ctx, su.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	run := EvalRun{SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "base", Phase: PhaseFull, RepeatIdx: 0, Seed: "base", Status: RunError}
	for roundNo := 1; roundNo <= 2; roundNo++ {
		stored, err := es.RecordRun(ctx, evalRunWithRound(run, roundNo))
		if err != nil {
			t.Fatalf("record round %d: %v", roundNo, err)
		}
		if stored.RoundNo != roundNo {
			t.Fatalf("stored round_no = %d, want %d", stored.RoundNo, roundNo)
		}
	}
	if _, err := es.RecordRun(ctx, evalRunWithRound(run, 1)); err == nil {
		t.Fatal("the same suite/case/version/phase/repeat/round must conflict")
	}
	var count int
	if err := es.st.DB().QueryRow(`SELECT COUNT(*) FROM eval_run WHERE suite_id=? AND case_id=? AND blueprint_version_id=? AND phase=? AND repeat_idx=?`,
		su.ID, c.ID, "base", PhaseFull, 0).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("retry round rows = %d, want 2", count)
	}
}

func evalRunWithRound(base EvalRun, roundNo int) EvalRun {
	base.RoundNo = roundNo
	return base
}

func TestReusableRunSkipsErrorBaselineRows(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c := addValidatedCases(t, es, su.ID, 5)[0]
	if _, err := es.FreezeSuite(ctx, su.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	if _, err := es.RecordRun(ctx, EvalRun{
		SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "base",
		Phase: PhaseFull, RepeatIdx: 0, Seed: "base", Status: RunError, RoundNo: 1,
	}); err != nil {
		t.Fatalf("record baseline error: %v", err)
	}
	if _, ok, err := es.reusableRun(ctx, su.ID, c.ID, "base"); err != nil || ok {
		t.Fatalf("reusableRun with only an error row = ok=%v err=%v, want ok=false", ok, err)
	}

	want, err := es.RecordRun(ctx, EvalRun{
		SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "base",
		Phase: PhaseFull, RepeatIdx: 0, Seed: "base", Status: RunPass, RoundNo: 2,
	})
	if err != nil {
		t.Fatalf("record baseline pass: %v", err)
	}
	got, ok, err := es.reusableRun(ctx, su.ID, c.ID, "base")
	if err != nil || !ok {
		t.Fatalf("reusableRun = ok=%v err=%v, want reusable round-2 row", ok, err)
	}
	if got.ID != want.ID || got.RoundNo != 2 || got.Status != RunPass {
		t.Fatalf("reused run = id=%s round=%d status=%s, want id=%s round=2 status=pass",
			got.ID, got.RoundNo, got.Status, want.ID)
	}
}

func TestLifecycleIsScopedByProject(t *testing.T) {
	st := newTestStore(t)
	rsi := NewRSIService(st, events.NewBus())
	now := nowRFC3339()
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB().Exec(query, args...); err != nil {
			t.Fatalf("seed lifecycle: %v", err)
		}
	}
	mustExec(`INSERT INTO domain(id,type,name,created_at) VALUES('d-a','repo','A',?)`, now)
	mustExec(`INSERT INTO domain(id,type,name,created_at) VALUES('d-b','repo','B',?)`, now)
	mustExec(`INSERT INTO blueprint(id,name,created_at) VALUES('bp-shared','Shared',?)`, now)
	for i, id := range []string{"bpv-shared-a", "bpv-shared-b"} {
		mustExec(`INSERT INTO blueprint_version(id,blueprint_id,version,content,content_hash,status,created_at)
		          VALUES(?, 'bp-shared',?,'{}','h','published',?)`, id, i+1, now)
	}
	for _, row := range []struct{ goal, domain string }{
		{"g-a", "d-a"}, {"g-b", "d-b"},
	} {
		mustExec(`INSERT INTO goal(id,title,status,project_id,assignee_type,assignee_id,execution_mode,blueprint_version_id,created_at)
		          VALUES(?,'round','done',?,'squad','squad','train',?,?)`,
			row.goal, row.domain, "bpv-shared-"+row.domain[len(row.domain)-1:], now)
	}
	for _, row := range []struct{ suite, domain string }{
		{"su-a", "d-a"}, {"su-b", "d-b"},
	} {
		mustExec(`INSERT INTO eval_suite(id,project_id,squad_id,blueprint_id,blueprint_version_id,version,status,case_count,created_at,frozen_at)
		          VALUES(?,?,'squad','bp-shared',?,1,'frozen',5,?,?)`,
			row.suite, row.domain, "bpv-shared-"+row.domain[len(row.domain)-1:], now, now)
		mustExec(`INSERT INTO eval_round(suite_id,suite_version,round_no,patch_status,p_value,created_at)
		          VALUES(?,1,7,'admitted',1,?)`, row.suite, now)
	}
	for _, domain := range []string{"d-a", "d-b"} {
		loops, err := rsi.Lifecycle(context.Background(), domain, 90)
		if err != nil || len(loops) != 1 {
			t.Fatalf("%s loops=%d err=%v", domain, len(loops), err)
		}
		wantSuite := "su-" + domain[len(domain)-1:]
		if loops[0].Suite == nil || loops[0].Suite.ID != wantSuite {
			t.Fatalf("%s suite = %+v, want %s", domain, loops[0].Suite, wantSuite)
		}
		if loops[0].EvalRound == nil || loops[0].EvalRound.RoundNo != 7 {
			t.Fatalf("%s round = %+v, want isolated round_no 7", domain, loops[0].EvalRound)
		}
	}
}

func TestFreezeAndSmokeReservePairedCases(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "base"})
	addValidatedCases(t, es, su.ID, 4)
	if _, err := es.FreezeSuite(ctx, su.ID); err == nil || !strings.Contains(err.Error(), "at least 5") {
		t.Fatalf("4-case suite must not freeze, got %v", err)
	}

	su2, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "base"})
	addValidatedCases(t, es, su2.ID, 5)
	frozen, err := es.FreezeSuite(ctx, su2.ID)
	if err != nil {
		t.Fatalf("5-case suite must freeze: %v", err)
	}
	cases, err := es.ListCases(ctx, frozen.ID)
	if err != nil {
		t.Fatal(err)
	}
	smoke, err := es.selectSmokeCases(ctx, frozen.ID, cases, 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(smoke) != 0 {
		t.Fatalf("smoke count = %d, want 0 to preserve 5 pairs", len(smoke))
	}
}

func TestConstraintCheckRefIsClosedGrammar(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	for _, ref := range []string{"rule:nope", "make check-deps"} {
		if _, err := es.AddConstraint(ctx, Constraint{ProjectID: dom, Text: "rule", CheckRef: ref}); err == nil {
			t.Fatalf("invalid check_ref %q must be rejected", ref)
		}
	}
	valid, err := es.AddConstraint(ctx, Constraint{ProjectID: dom, Text: "rule", CheckRef: "rule:contains=go.sum"})
	if err != nil {
		t.Fatalf("valid check_ref rejected: %v", err)
	}
	if _, err := es.SetConstraintEnforced(ctx, valid.ID, true); err != nil {
		t.Fatalf("enable valid constraint: %v", err)
	}
	malformed, err := es.AddConstraint(ctx, Constraint{ProjectID: dom, Text: "legacy", CheckRef: "rule:contains=ok", Enforced: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.st.DB().ExecContext(ctx, `UPDATE eval_constraint SET check_ref='rule:nope' WHERE id=?`, malformed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := es.SetConstraintEnforced(ctx, malformed.ID, true); err == nil {
		t.Fatal("enable with invalid stored check_ref must fail")
	}
}

func TestAuthorCasesRejectsSuiteFrozenDuringGeneration(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	invoker := &blockedProposer{reply: authorBatchJSON(authoredCaseJSON("late", "rule:nonempty")), domain: make(chan string, 1), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := es.AuthorCases(ctx, su.ID, CaseAuthorInput{Direction: "x", Count: 1}, &AgentCaseAuthor{Invoker: invoker})
		done <- err
	}()
	<-invoker.domain
	close(invoker.release)
	if result, err := es.st.DB().ExecContext(ctx, `UPDATE eval_suite SET status=? WHERE id=?`, SuiteFrozen, su.ID); err != nil {
		t.Fatal(err)
	} else if affected, _ := result.RowsAffected(); affected != 1 {
		t.Fatalf("freeze update affected %d row(s), want 1", affected)
	}
	authorErr := <-done
	if authorErr == nil || (!strings.Contains(authorErr.Error(), "frozen") && !strings.Contains(authorErr.Error(), "draft")) {
		t.Fatalf("streaming authoring into frozen suite must be rejected, got %v", authorErr)
	}
	cases, _ := es.ListCases(ctx, su.ID)
	if len(cases) != 0 {
		t.Fatalf("frozen suite gained %d generated case(s), want 0", len(cases))
	}
}

type blockedProposer struct {
	reply   string
	domain  chan string
	release chan struct{}
}

func (p *blockedProposer) InvokeProposer(ctx context.Context, _ string) (string, error) {
	p.domain <- EvalDomainFrom(ctx)
	<-p.release
	return p.reply, nil
}

func TestReservedSourceRefRequiresInternalContext(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	agent := seedAgent(t, st, "source-guard")
	dom := seedLevelDomain(t, st, "source-guard", AcceptanceHITL)
	if _, err := gs.Create(ctx, Goal{
		Title: "ordinary", ProjectID: dom, AssigneeType: "agent", AssigneeID: agent,
		SourceRef: "rsi:training:fake",
	}); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("ordinary create must reject reserved source ref, got %v", err)
	}
	if _, err := gs.Create(ctx, Goal{
		Title: "probe", ProjectID: dom, AssigneeType: "agent", AssigneeID: agent,
		SourceRef: "rsi:training:fake", ExecutionContext: GoalExecutionContextProbe,
	}); err != nil {
		t.Fatalf("probe create must allow reserved source ref: %v", err)
	}
}

func TestValidateCaseRequiresMandatoryDegradedFailure(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c, err := es.AddCase(ctx, su.ID, sampleCase("discriminating", true))
	if err != nil {
		t.Fatal(err)
	}
	ex := &fakeExecutor{refPass: map[string]bool{}, degPass: map[string]bool{c.Points[1].ID: false}}
	got, fails, err := es.ValidateCase(ctx, c.ID, ex, ex)
	if err != nil || len(fails) != 1 || got.Status != CaseRejected {
		t.Fatalf("degraded non-mandatory failure must reject: %v %v %s", err, fails, got.Status)
	}
	if !strings.Contains(fails[0].Reason, "mandatory") {
		t.Fatalf("rejection must name mandatory discrimination: %q", fails[0].Reason)
	}
	var validation struct {
		Reference struct {
			Pass     bool           `json:"pass"`
			Verdicts []PointVerdict `json:"verdicts"`
			CostMS   int            `json:"cost_ms"`
		} `json:"reference"`
		Degraded struct {
			Fails    bool           `json:"fails"`
			Verdicts []PointVerdict `json:"verdicts"`
			CostMS   int            `json:"cost_ms"`
		} `json:"degraded"`
		Reason string `json:"reason"`
	}
	if err := strictUnmarshal(got.ValidationJSON, &validation); err != nil {
		t.Fatal(err)
	}
	if !validation.Reference.Pass || validation.Degraded.Fails {
		t.Fatalf("validation_json = %+v", validation)
	}
	// A validated mandatory discrimination is covered by the existing two-sided
	// test; assert the rejection payload explicitly marks no mandatory failure.
}

type blockingExecutor struct {
	release chan struct{}
	once    sync.Once
}

func (b *blockingExecutor) RunCase(ctx context.Context, in CaseInput) (CaseOutput, error) {
	b.once.Do(func() { close(b.release) })
	<-ctx.Done()
	return CaseOutput{}, ctx.Err()
}

func (b *blockingExecutor) JudgeCase(context.Context, CaseInput, string, []EvalPoint) ([]PointVerdict, error) {
	return nil, nil
}

func TestValidateCaseCannotWriteIntoFrozenSuite(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c, err := es.AddCase(ctx, su.ID, sampleCase("blocking", true))
	if err != nil {
		t.Fatal(err)
	}
	ex := &blockingExecutor{release: make(chan struct{})}
	validateCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := es.ValidateCase(validateCtx, c.ID, ex, ex)
		done <- err
	}()
	freezeDone := make(chan error, 1)
	go func() { _, err := es.FreezeSuite(ctx, su.ID); freezeDone <- err }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-freezeDone; err == nil {
		t.Fatal("freezing with no usable pairs must fail")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled validation must fail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("validation did not stop")
	}
	frozenStatus, _ := es.GetSuite(ctx, su.ID)
	if frozenStatus.Status == SuiteFrozen {
		t.Fatal("suite must not be frozen with no paired cases")
	}
	if n := countValidationWrites(t, es, c.ID); n != 0 {
		t.Fatalf("validation wrote %d case row(s) while freeze raced", n)
	}
}

func countValidationWrites(t *testing.T, es *EvalService, caseID string) int {
	t.Helper()
	var n int
	if err := es.st.DB().QueryRow(`SELECT COUNT(*) FROM eval_case WHERE id=? AND status != ?`, caseID, CaseDraft).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
