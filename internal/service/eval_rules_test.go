package service

import (
	"context"
	"strings"
	"testing"
)

func TestParseRuleRef(t *testing.T) {
	ok := []string{
		"rule:nonempty",
		"rule:contains=art",
		"rule:absent=FORBIDDEN",
		"rule:regex=^art:[a-z]+/",
	}
	for _, ref := range ok {
		if _, err := parseRuleRef(ref); err != nil {
			t.Fatalf("%q should parse: %v", ref, err)
		}
	}
	bad := []string{
		"go build ./...",      // legacy shell-shaped refs are no longer accepted
		"rule:",               // no name
		"rule:contains",       // missing arg
		"rule:contains=",      // empty arg
		"rule:nonempty=x",     // argument where none allowed
		"rule:regex=[",        // invalid regexp
		"rule:startswith=art", // unknown rule
	}
	for _, ref := range bad {
		if _, err := parseRuleRef(ref); err == nil {
			t.Fatalf("%q must be rejected", ref)
		}
	}
}

func TestAddCaseRejectsUnparseableRuleRef(t *testing.T) {
	es, dom := evalCluster(t)
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintVersionID: "bpv-1"})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	c := sampleCase("bad-rule", true)
	c.Points[0].CheckRef = "go build ./..."
	if _, err := es.AddCase(context.Background(), su.ID, c); err == nil || !strings.Contains(err.Error(), "rule:") {
		t.Fatalf("an unparseable rule must be refused at write time, got %v", err)
	}
}

// The judge must not be able to overrule the platform's own check: a rule
// point that fails makes the run fail even if the judge says pass.
func TestRuleBeatsJudge(t *testing.T) {
	es, _, _, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	// Point requires the artifact NOT to contain the word the executor always
	// emits; judge always passes. Rule wins → every case must fail.
	cases, err := es.ListCases(ctx, frozen.ID)
	if err != nil {
		t.Fatalf("cases: %v", err)
	}
	// Swap in a vetoing rule on the frozen suite is impossible; instead run an
	// ad-hoc suite built for this test.
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: frozen.ProjectID, BlueprintVersionID: v.ID})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	c := sampleCase("veto", true)
	c.Points[0].CheckRef = "rule:absent=art" // executor artifacts all start with "art"
	c.Smoke = false
	added, err := es.AddCase(ctx, su.ID, c)
	if err != nil {
		t.Fatalf("case: %v", err)
	}
	ex := &alwaysPassExecutor{}
	if _, fails, err := es.ValidateCase(ctx, added.ID, ex, ex); err != nil || len(fails) == 0 {
		t.Fatalf("reference must be rejected by the vetoing rule, err=%v failures=%v", err, fails)
	}
	_ = cases
}

// A rule that the artifact satisfies passes without asking the judge at all.
func TestRuleOnlyPointIgnoresJudge(t *testing.T) {
	pts := []EvalPoint{{ID: "p", Kind: PointFunctional, Mandatory: true, CheckKind: CheckRule, CheckRef: "rule:contains=needle"}}
	got := mergedVerdicts(pts, "haystack needle haystack", []PointVerdict{{PointID: "p", Verdict: VerdictFail}})
	if len(got) != 1 || got[0].Verdict != VerdictPass {
		t.Fatalf("rule pass must stand even when the judge disagrees: %+v", got)
	}
	got = mergedVerdicts(pts, "haystack", []PointVerdict{{PointID: "p", Verdict: VerdictPass}})
	if len(got) != 1 || got[0].Verdict != VerdictFail {
		t.Fatalf("rule fail must stand even when the judge agrees: %+v", got)
	}
}

// An unparseable stored rule degrades to unknown (fail-closed), never to pass.
func TestUnparseableStoredRuleIsUnknownNotPass(t *testing.T) {
	pts := []EvalPoint{{ID: "p", Kind: PointFunctional, Mandatory: true, CheckKind: CheckRule, CheckRef: "make test"}}
	got := mergedVerdicts(pts, "anything", nil)
	if len(got) != 1 || got[0].Verdict != VerdictUnknown {
		t.Fatalf("want unknown, got %+v", got)
	}
	passed, unknown := mandatoryVerdicts(pts, got)
	if passed || unknown != 1 {
		t.Fatalf("unknown must fail closed: passed=%v unknown=%d", passed, unknown)
	}
}

type alwaysPassExecutor struct{}

func (alwaysPassExecutor) RunCase(_ context.Context, in CaseInput) (CaseOutput, error) {
	return CaseOutput{Artifact: "art:frozen/case"}, nil
}

func (alwaysPassExecutor) JudgeCase(_ context.Context, _ CaseInput, _ string, points []EvalPoint) ([]PointVerdict, error) {
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictPass, Evidence: []string{"art"}})
	}
	return out, nil
}
