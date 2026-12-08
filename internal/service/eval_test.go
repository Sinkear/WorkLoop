package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// fakeExecutor is the two-sided validation's test double: it answers
// per-point verdicts from a table keyed by Degraded.
type fakeExecutor struct {
	refPass map[string]bool // point id → passes
	degPass map[string]bool
	seen    []CaseInput
	err     error
}

func (f *fakeExecutor) RunCase(ctx context.Context, in CaseInput) (CaseOutput, error) {
	f.seen = append(f.seen, in)
	if f.err != nil {
		return CaseOutput{}, f.err
	}
	return CaseOutput{Artifact: "artifact:" + in.CaseID, CostMS: 5}, nil
}

func (f *fakeExecutor) JudgeCase(ctx context.Context, in CaseInput, artifact string, points []EvalPoint) ([]PointVerdict, error) {
	table := f.refPass
	if in.Degraded {
		table = f.degPass
	}
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		v := VerdictPass
		if pass, ok := table[p.ID]; ok && !pass {
			v = VerdictFail
		}
		out = append(out, PointVerdict{PointID: p.ID, Verdict: v, Evidence: []string{artifact}})
	}
	return out, nil
}

func evalCluster(t *testing.T) (*EvalService, string) {
	t.Helper()
	st := newTestStore(t)
	es := NewEvalService(st, events.NewBus())
	dom := seedLevelDomain(t, st, "p-eval", AcceptanceHITL)
	for _, id := range []string{"bv-test", "bpv-1", "base"} {
		seedPinnedVersion(t, st, id)
	}
	return es, dom
}

// seedPinnedVersion plants a published blueprint version with a fixed id, so a
// test can pin a suite without building and publishing a real workflow.
func seedPinnedVersion(t *testing.T, st *store.Store, versionID string) {
	t.Helper()
	now := nowRFC3339()
	if _, err := st.DB().Exec(
		`INSERT OR IGNORE INTO blueprint (id,name,created_at) VALUES (?,?,?)`,
		"bp-"+versionID, "bp-"+versionID, now); err != nil {
		t.Fatalf("seed blueprint: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT OR IGNORE INTO blueprint_version (id,blueprint_id,version,content,content_hash,status,created_at)
		 VALUES (?,?,1,'{"nodes":[],"edges":[]}','seed','published',?)`,
		versionID, "bp-"+versionID, now); err != nil {
		t.Fatalf("seed blueprint version: %v", err)
	}
}

func sampleCase(title string, mandatoryFunctional bool) EvalCase {
	return EvalCase{
		Title:  title,
		Prompt: "修复 build 失败并保持现有测试通过",
		Smoke:  true,
		Points: []EvalPoint{
			{Kind: PointFunctional, Text: "build 通过", Mandatory: mandatoryFunctional, CheckKind: CheckBoth, CheckRef: "rule:nonempty", EvidenceHint: "CI log: build"},
			{Kind: PointConstraint, Text: "未修改测试文件", CheckKind: CheckJudge, EvidenceHint: "git diff --stat"},
		},
	}
}

func addValidatedCases(t *testing.T, es *EvalService, suiteID string, count int) []EvalCase {
	t.Helper()
	var cases []EvalCase
	for i := 0; i < count; i++ {
		added, err := es.AddCase(context.Background(), suiteID, sampleCase(
			fmt.Sprintf("case-%d", i), true))
		if err != nil {
			t.Fatalf("add case: %v", err)
		}
		ex := &fakeExecutor{refPass: map[string]bool{}, degPass: map[string]bool{added.Points[0].ID: false}}
		if _, fails, err := es.ValidateCase(context.Background(), added.ID, ex, ex); err != nil || len(fails) > 0 {
			t.Fatalf("validate: %v %v", err, fails)
		}
		cases = append(cases, *added)
	}
	return cases
}

func TestCreateSuiteVersions(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	a, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, Source: "conversation", BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatalf("create v1: %v", err)
	}
	if a.Version != 1 || a.Status != SuiteDraft {
		t.Fatalf("first suite = v%d %s, want v1 draft", a.Version, a.Status)
	}
	b, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, Source: "history", BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatalf("create v2: %v", err)
	}
	if b.Version != 2 {
		t.Fatalf("second suite version = %d, want 2", b.Version)
	}
	if _, err := es.CreateSuite(ctx, EvalSuite{ProjectID: "nope", BlueprintVersionID: "bv-test"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("missing domain must be ErrValidation, got %v", err)
	}
	if _, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom}); !errors.Is(err, ErrValidation) {
		t.Fatalf("suite without a pinned workflow version must be refused, got %v", err)
	}
}

func TestListSuitesAllDomains(t *testing.T) {
	es, firstDomain := evalCluster(t)
	secondDomain := seedLevelDomain(t, es.st, "p-eval-2", AcceptanceHITL)
	ctx := context.Background()
	if _, err := es.CreateSuite(ctx, EvalSuite{ProjectID: firstDomain, BlueprintVersionID: "bv-test"}); err != nil {
		t.Fatalf("create first suite: %v", err)
	}
	if _, err := es.CreateSuite(ctx, EvalSuite{ProjectID: secondDomain, BlueprintVersionID: "bv-test"}); err != nil {
		t.Fatalf("create second suite: %v", err)
	}

	all, err := es.ListSuites(ctx, "", "")
	if err != nil {
		t.Fatalf("list all suites: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all suites = %d, want 2", len(all))
	}

	one, err := es.ListSuites(ctx, firstDomain, "")
	if err != nil {
		t.Fatalf("list project suites: %v", err)
	}
	if len(one) != 1 || one[0].ProjectID != firstDomain {
		t.Fatalf("project suites = %+v", one)
	}
}

func TestCreateSuiteBindsOwningSquad(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, es.st, "suite-leader")
	squadID := "sq-eval"
	if _, err := es.st.DB().Exec(
		`INSERT INTO squad (id,name,leader_id,created_at) VALUES (?,?,?,?)`,
		squadID, "suite-squad", leader, nowRFC3339()); err != nil {
		t.Fatalf("seed squad: %v", err)
	}
	// evalCluster's bv-test belongs to bp-bv-test; make that workflow
	// squad-owned so the suite can inherit both squad and project.
	if _, err := es.st.DB().Exec(`UPDATE blueprint SET squad_id=? WHERE id='bp-bv-test'`, squadID); err != nil {
		t.Fatalf("bind blueprint: %v", err)
	}
	if _, err := es.st.DB().Exec(
		`INSERT INTO project_squad (project_id,squad_id,created_at) VALUES (?,?,?)`,
		dom, squadID, nowRFC3339()); err != nil {
		t.Fatalf("seed project squad: %v", err)
	}

	su, err := es.CreateSuite(ctx, EvalSuite{
		// domain omitted on purpose: one squad project resolves it.
		BlueprintVersionID: "bv-test",
		SquadID:            squadID,
	})
	if err != nil {
		t.Fatalf("create suite: %v", err)
	}
	if su.SquadID != squadID || su.ProjectID != dom {
		t.Fatalf("suite binding = squad %q domain %q, want %q / %q", su.SquadID, su.ProjectID, squadID, dom)
	}

	bySquad, err := es.ListSuites(ctx, "", squadID)
	if err != nil {
		t.Fatalf("list by squad: %v", err)
	}
	if len(bySquad) != 1 || bySquad[0].ID != su.ID {
		t.Fatalf("squad suites = %+v", bySquad)
	}
	if _, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test", SquadID: "sq-other"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("a suite must not claim a workflow owned by another squad, got %v", err)
	}
}

func TestValidateCaseTwoSided(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c, err := es.AddCase(ctx, su.ID, sampleCase("build", true))
	if err != nil {
		t.Fatalf("add case: %v", err)
	}
	// Reference passes both points, degraded fails the functional one.
	ex := &fakeExecutor{} // both arms pass → no discrimination
	got, fails, err := es.ValidateCase(ctx, c.ID, ex, ex)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(fails) == 0 {
		t.Fatalf("degraded arm passing must reject the case")
	}
	if got.Status != CaseRejected {
		t.Fatalf("status = %s, want rejected", got.Status)
	}

	// Now a discriminating executor: degraded fails the first point only.
	start := c.Points[0].ID
	ex2 := &fakeExecutor{refPass: map[string]bool{}, degPass: map[string]bool{start: false}}
	got2, fails2, err := es.ValidateCase(ctx, c.ID, ex2, ex2)
	if err != nil {
		t.Fatalf("validate discriminating: %v", err)
	}
	if len(fails2) != 0 || got2.Status != CaseValidated {
		t.Fatalf("discriminating rubric must validate, got %s %v", got2.Status, fails2)
	}
}

func TestFrozenSuiteIsImmutable(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c := addValidatedCases(t, es, su.ID, 5)[0]
	if _, err := es.FreezeSuite(ctx, su.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	frozen, _ := es.GetSuite(ctx, su.ID)
	if frozen.Status != SuiteFrozen || frozen.CaseCount != 5 || len(frozen.ContentHash) != 64 {
		t.Fatalf("frozen suite = %+v", frozen)
	}
	if _, err := es.AddCase(ctx, su.ID, sampleCase("another", true)); !errors.Is(err, ErrValidation) {
		t.Fatalf("add to frozen must be refused, got %v", err)
	}
	revalidate := &fakeExecutor{refPass: map[string]bool{}, degPass: map[string]bool{c.Points[0].ID: false}}
	if _, _, err := es.ValidateCase(ctx, c.ID, revalidate, revalidate); !errors.Is(err, ErrValidation) {
		t.Fatalf("re-validate inside frozen must be refused, got %v", err)
	}
	if _, err := es.RecordRun(ctx, EvalRun{SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "bv", Phase: PhaseFull, Status: RunPass}); err != nil {
		t.Fatalf("record run on frozen: %v", err)
	}
}

func TestFreezeRequiresValidatedMandatory(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	// case exists but is still draft → nothing validated yet
	es.AddCase(ctx, su.ID, sampleCase("build", true))
	if _, err := es.FreezeSuite(ctx, su.ID); !errors.Is(err, ErrValidation) {
		t.Fatalf("freezing without validated cases must fail, got %v", err)
	}
}

func TestRecordRunRejectsDraftAndDuplicates(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, _ := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	c := addValidatedCases(t, es, su.ID, 5)[0]
	if _, err := es.RecordRun(ctx, EvalRun{SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "bv", Phase: PhaseFull, Status: RunPass}); !errors.Is(err, ErrValidation) {
		t.Fatalf("run on draft suite must be refused, got %v", err)
	}
	es.FreezeSuite(ctx, su.ID)
	first := EvalRun{SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: "bv", Phase: PhaseFull, Status: RunPass}
	if _, err := es.RecordRun(ctx, first); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if _, err := es.RecordRun(ctx, first); err == nil {
		t.Fatalf("duplicate (suite,case,version,phase,repeat) must be refused")
	}
}

func TestTrainingGateBlocksUnenforcedConstraints(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	if blocked, err := es.TrainingGate(ctx, dom); err != nil || len(blocked) != 0 {
		t.Fatalf("empty project must pass, got %v %v", blocked, err)
	}
	c, err := es.AddConstraint(ctx, Constraint{ProjectID: dom, Text: "不得引入新依赖", CheckRef: "rule:contains=go.sum"})
	if err != nil {
		t.Fatalf("add constraint: %v", err)
	}
	blocked, err := es.TrainingGate(ctx, dom)
	if err != nil || len(blocked) != 1 {
		t.Fatalf("unenforced constraint must block, got %v %v", blocked, err)
	}
	var blockedErr error = &TrainingBlockedError{Constraints: blocked}
	if !strings.Contains(blockedErr.Error(), "不得引入新依赖") {
		t.Fatalf("refusal must name the blocking constraint: %v", blockedErr)
	}
	if _, err := es.SetConstraintEnforced(ctx, c.ID, true); err != nil {
		t.Fatalf("enforce: %v", err)
	}
	if blocked, _ := es.TrainingGate(ctx, dom); len(blocked) != 0 {
		t.Fatalf("enforced constraint must not block")
	}
}

func TestAdmitIsConjunctionWithoutScores(t *testing.T) {
	ok := Admit(AdmissionInput{
		RuleChecks:   []RuleCheck{{Name: "v1-v6", Pass: true}},
		Verdicts:     []PointVerdict{{PointID: "p1", Verdict: VerdictPass}},
		Mandatory:    []PointVerdict{{PointID: "p1"}},
		RegressionOK: true, EfficiencyOK: true, Significant: true,
	})
	if !ok.Accepted || ok.Escalate {
		t.Fatalf("clean input must be accepted: %+v", ok)
	}
	// A huge efficiency win cannot buy a failed mandatory point.
	bad := Admit(AdmissionInput{
		Mandatory:    []PointVerdict{{PointID: "p1", Verdict: VerdictFail}},
		EfficiencyOK: true, RegressionOK: true, Significant: true,
	})
	if bad.Accepted {
		t.Fatalf("failed mandatory point must reject")
	}
	// Unknown is fail-closed and escalates.
	un := Admit(AdmissionInput{Mandatory: []PointVerdict{{PointID: "p1", Verdict: VerdictUnknown}}, RegressionOK: true, EfficiencyOK: true, Significant: true})
	if un.Accepted || !un.Escalate || un.UnknownCount == 0 {
		t.Fatalf("unknown must reject + escalate: %+v", un)
	}
	// Unenforced constraints refuse training at admission too.
	c := Admit(AdmissionInput{Mandatory: []PointVerdict{{PointID: "p1", Verdict: VerdictPass}}, RegressionOK: true, EfficiencyOK: true, Significant: true, Unenforced: []string{"c1"}})
	if c.Accepted || !c.Escalate {
		t.Fatalf("unenforced constraint must refuse: %+v", c)
	}

	// A11: no score-ish field may exist on the admission input, and no
	// aggregate may be produced by the result.
	forbidden := []string{"score", "weight", "total", "points", "grade"}
	rt := reflect.TypeOf(AdmissionInput{})
	for i := 0; i < rt.NumField(); i++ {
		name := strings.ToLower(rt.Field(i).Name)
		for _, f := range forbidden {
			if strings.Contains(name, f) {
				t.Fatalf("AdmissionInput.%s looks like a composite score field", rt.Field(i).Name)
			}
		}
	}
}

func TestEfficiencyGateAndPairing(t *testing.T) {
	if !EfficiencyGate(100, 119, 0.2) {
		t.Fatalf("119 vs 100 with 20%% tolerance must pass")
	}
	if EfficiencyGate(100, 121, 0.2) {
		t.Fatalf("121 vs 100 must fail")
	}
	if EfficiencyGate(0, 1, 0.2) {
		t.Fatal("unknown baseline usage must fail closed, not silently pass")
	}
	if sig, p := PairedSignTest(5, 0, 5); !sig {
		t.Fatalf("5-0 at minPairs=5 must be significant (p=%f)", p)
	}
	if sig, _ := PairedSignTest(3, 2, 5); sig {
		t.Fatalf("3-2 cannot be significant")
	}
	if sig, _ := PairedSignTest(4, 0, 5); sig {
		t.Fatalf("4 pairs at minPairs=5 must not claim significance")
	}
}

func TestJudgeOutputSchema(t *testing.T) {
	good := `{"points":[{"point_id":"p1","verdict":"pass","evidence":["file:12"]}]}`
	if _, err := ParseJudgeOutput(good); err != nil {
		t.Fatalf("good judge output rejected: %v", err)
	}
	for _, bad := range []string{
		`{"points":[]}`,
		`{"points":[{"point_id":"p1","verdict":"maybe","evidence":["x"]}]}`,
		`{"points":[{"point_id":"p1","verdict":"pass"}]}`,
		`{"points":[{"point_id":"p1","verdict":"pass","evidence":["x"]}],"score":0.9}`,
		`not json`,
	} {
		if _, err := ParseJudgeOutput(bad); err == nil {
			t.Fatalf("invalid judge payload accepted: %s", bad)
		}
	}
}

func TestMergeVerdictsRuleWinsOverJudge(t *testing.T) {
	pts := []EvalPoint{
		{ID: "r1", Kind: PointFunctional, CheckKind: CheckRule, CheckRef: "rule:nonempty"},
		{ID: "b1", Kind: PointConstraint, CheckKind: CheckBoth, CheckRef: "rule:nonempty"},
		{ID: "j1", Kind: PointEfficiency, CheckKind: CheckJudge},
	}
	merged := MergeVerdicts(pts,
		map[string]bool{"r1": false, "b1": true},
		[]PointVerdict{{PointID: "r1", Verdict: VerdictPass, Evidence: []string{"judge"}},
			{PointID: "b1", Verdict: VerdictPass, Evidence: []string{"judge"}},
			{PointID: "j1", Verdict: VerdictFail, Evidence: []string{"judge"}}})
	got := map[string]string{}
	for _, v := range merged {
		got[v.PointID] = v.Verdict
	}
	if got["r1"] != VerdictFail {
		t.Fatalf("rule failure must win: %v", got)
	}
	if got["b1"] != VerdictPass {
		t.Fatalf("both+rule pass+judge pass = pass: %v", got)
	}
	if got["j1"] != VerdictFail {
		t.Fatalf("judge-only verdict must be used: %v", got)
	}
	// Missing verdicts are unknown (fail-closed).
	merged2 := MergeVerdicts(pts[:1], map[string]bool{}, nil)
	if merged2[0].Verdict != VerdictUnknown {
		t.Fatalf("missing rule result must be unknown")
	}
}

// The hash must describe the executable content, not the rows: two suites that
// generated the same probes (fresh ids) freeze to the same fingerprint, and a
// second freeze of identical content is refused instead of minting a version.
func TestSuiteHashIsContentAddressed(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	freeze := func(attachments []string) (*EvalSuite, error) {
		su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
		if err != nil {
			t.Fatalf("suite: %v", err)
		}
		for i := 0; i < 5; i++ {
			added, err := es.AddCase(ctx, su.ID, sampleCase(fmt.Sprintf("case-%d", i), true))
			if err != nil {
				t.Fatalf("case: %v", err)
			}
			ex := &fakeExecutor{refPass: map[string]bool{}, degPass: map[string]bool{added.Points[0].ID: false}}
			if _, fails, err := es.ValidateCase(ctx, added.ID, ex, ex); err != nil || len(fails) > 0 {
				t.Fatalf("validate: %v %v", err, fails)
			}
			if i == 2 {
				added.Attachments = attachments
				if _, err := es.st.DB().ExecContext(ctx, `UPDATE eval_case SET attachments_json=? WHERE id=?`, mustJSON(attachments), added.ID); err != nil {
					t.Fatalf("attach: %v", err)
				}
			}
		}
		return es.FreezeSuite(ctx, su.ID)
	}
	v1, err := freeze(nil)
	if err != nil {
		t.Fatalf("freeze v1: %v", err)
	}
	// Same content, brand-new row ids → must be refused as a duplicate.
	_, dupErr := freeze(nil)
	if !errors.Is(dupErr, ErrValidation) {
		t.Fatalf("byte-identical freeze must be refused, got %v", dupErr)
	}
	if !strings.Contains(dupErr.Error(), "byte-identical") {
		t.Fatalf("refusal must explain identity: %v", dupErr)
	}
	// Different attachments are different content → a real new version.
	v2, err := freeze([]string{"fixtures/build.log"})
	if err != nil {
		t.Fatalf("freeze with attachment: %v", err)
	}
	if v1.ContentHash == v2.ContentHash {
		t.Fatalf("attachments must change the content hash: %s == %s", v1.ContentHash, v2.ContentHash)
	}
}

func TestCreateSuiteRejectsAPinThatDoesNotExist(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	_, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "the-void"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a suite must not be born with a dangling pin, got %v", err)
	}
}

func TestCreateSuiteDerivesTheBlueprintFromTheVersion(t *testing.T) {
	es, dom := evalCluster(t)
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if su.BlueprintID != "bp-bv-test" {
		t.Fatalf("blueprint id must come from the pinned version, got %q", su.BlueprintID)
	}
}

func TestCreateSuiteRejectsAVersionFromAnotherBlueprint(t *testing.T) {
	es, dom := evalCluster(t)
	_, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintID: "bp-bpv-1", BlueprintVersionID: "bv-test"})
	if err == nil || !strings.Contains(err.Error(), "belongs to blueprint") {
		t.Fatalf("a mismatched blueprint/version pair must be refused, got %v", err)
	}
}
