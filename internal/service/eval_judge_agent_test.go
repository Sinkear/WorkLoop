package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type stubInvoker struct {
	reply string
	err   error
	seen  string
}

func (s *stubInvoker) InvokeJudge(_ context.Context, prompt string) (string, error) {
	s.seen = prompt
	return s.reply, s.err
}

func judgePoints() []EvalPoint {
	return []EvalPoint{
		{ID: "p1", Kind: PointFunctional, Text: "the report names the failing test", Mandatory: true, CheckKind: CheckJudge, EvidenceHint: "report.md line"},
		{ID: "p2", Kind: PointEfficiency, Text: "cost stays under the baseline", Mandatory: false, CheckKind: CheckJudge, EvidenceHint: "cost ledger"},
	}
}

func TestJudgePromptCarriesOnlyTheJudgingMaterial(t *testing.T) {
	in := CaseInput{CaseID: "c1", Prompt: "fix the parser and write a report"}
	prompt := JudgePrompt(in, "artifact body", judgePoints(), "model-x", "")

	for _, want := range []string{"fix the parser and write a report", "artifact body", "id=p1", "the report names the failing test", "a score, a grade", "unknown"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	// The ask-side material must never leak into the judge's context: not the
	// proposer's rationale, not a retest plan, not previous verdicts.
	for _, deny := range []string{"expected_effect", "retest_plan", "previous verdict", "score:"} {
		if strings.Contains(strings.ToLower(prompt), deny) {
			t.Fatalf("prompt leaked %q:\n%s", deny, prompt)
		}
	}
}

func TestJudgePromptCarriesDirectionWithoutRelaxingRubric(t *testing.T) {
	prompt := JudgePrompt(
		CaseInput{CaseID: "c1", Prompt: "run the workflow"},
		"artifact body",
		judgePoints(),
		"model-x",
		IterationFocusSpeed,
	)
	if !strings.Contains(prompt, "提速度") || !strings.Contains(prompt, "must not change any rubric point") {
		t.Fatalf("judge must receive the round direction together with its guardrail:\n%s", prompt)
	}
}

func TestParseJudgeJSONStripsAgentWrapping(t *testing.T) {
	reply := "Sure, here is the JSON:\n```json\n{\"points\":[{\"point_id\":\"p1\",\"verdict\":\"pass\",\"evidence\":[\"report.md:12\"]}]}\n```\nDone."
	out, err := ParseJudgeJSON(reply)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(out.Points) != 1 || out.Points[0].Verdict != VerdictPass {
		t.Fatalf("out = %+v", out)
	}
	if _, err := ParseJudgeJSON("no json here"); err == nil {
		t.Fatal("prose without JSON must be an error, not an empty pass")
	}
}

func TestAgentJudgeRejectsInventedPointIDs(t *testing.T) {
	inv := &stubInvoker{reply: `{"points":[{"point_id":"p9","verdict":"pass","evidence":["x:1"]}]}`}
	j := &AgentJudge{Invoker: inv}
	if _, err := j.JudgeCase(context.Background(), CaseInput{CaseID: "c1", Prompt: "p"}, "artifact", judgePoints()); err == nil {
		t.Fatal("a verdict for an unknown point must be rejected")
	}
}

func TestAgentJudgeRefusesEmptyArtifact(t *testing.T) {
	j := &AgentJudge{Invoker: &stubInvoker{}}
	if _, err := j.JudgeCase(context.Background(), CaseInput{CaseID: "c1"}, "   ", judgePoints()); err == nil {
		t.Fatal("nothing to grade must be an error, not an all-unknown pass")
	}
}

func TestAgentJudgePassesPromptToInvoker(t *testing.T) {
	inv := &stubInvoker{reply: `{"points":[{"point_id":"p1","verdict":"unknown","evidence":["missing"]}]}`}
	j := &AgentJudge{Invoker: inv, Model: "m1"}
	got, err := j.JudgeCase(context.Background(), CaseInput{CaseID: "c1", Prompt: "task"}, "art", judgePoints())
	if err != nil {
		t.Fatalf("judge: %v", err)
	}
	if got[0].Verdict != VerdictUnknown {
		t.Fatalf("unknown must survive as unknown: %+v", got)
	}
	if !strings.Contains(inv.seen, "task") || !strings.Contains(inv.seen, "m1") {
		t.Fatalf("invoker saw %q", inv.seen)
	}
}

func TestEvalDomainTravelsOnContext(t *testing.T) {
	ctx := WithEvalDomain(context.Background(), "dom-1")
	if EvalDomainFrom(ctx) != "dom-1" {
		t.Fatal("domain stamp lost")
	}
	if EvalDomainFrom(WithEvalDomain(context.Background(), "")) != "" {
		t.Fatal("empty domain must not stamp")
	}
}

func TestJudgeConfigSeparatesMissingFromMistyped(t *testing.T) {
	var nilSettings *SettingsService
	cfg := LoadJudgeConfig(context.Background(), nilSettings)
	if cfg.Configured() {
		t.Fatalf("nil settings must be unconfigured: %+v", cfg)
	}
	if !strings.Contains(cfg.MissingReason(), judgeAssigneeIDKey) {
		t.Fatalf("reason = %q", cfg.MissingReason())
	}
	if cfg.Timeout <= 0 || cfg.BudgetUSD <= 0 {
		t.Fatalf("defaults must stay positive: %+v", cfg)
	}
	if got := (JudgeConfig{AssigneeID: "a", BudgetUSD: 1, Timeout: time.Minute}); !got.Configured() {
		t.Fatal("fully set config must be configured")
	}
}

type domainSpyProposer struct {
	domain string
	reply  string
}

func (s *domainSpyProposer) InvokeProposer(ctx context.Context, _ string) (string, error) {
	s.domain = EvalDomainFrom(ctx)
	return s.reply, nil
}

func TestProposalCarriesTheSuitesProject(t *testing.T) {
	es, _, _, su, base := patchCluster(t, AcceptanceHITL)
	patched := briefPatch(t, base.Content, "precise step two")
	raw, _ := json.Marshal(patched)
	spy := &domainSpyProposer{reply: string(raw)}
	if _, err := es.ProposeAndStage(context.Background(), su.ID, base.ID, &AgentProposer{Invoker: spy}); err != nil {
		t.Fatalf("propose: %v", err)
	}
	if spy.domain != su.ProjectID {
		t.Fatalf("proposer must run inside the suite's project: got %q want %q", spy.domain, su.ProjectID)
	}
}

func TestJudgeTurnRefusesToRunWithoutProject(t *testing.T) {
	goals, _, _, st := newTestCluster(t)
	inv := &GoalJudgeInvoker{Goals: goals, Store: st}
	_, err := inv.InvokeJudge(context.Background(), "grade this")
	if err == nil || !strings.Contains(err.Error(), "no project") {
		t.Fatalf("a judging goal without a project must fail before creation, got %v", err)
	}
}

func TestParseJudgeJSONPrefersFenceOverTrailingExample(t *testing.T) {
	reply := "```json\n{\"points\":[{\"point_id\":\"p1\",\"verdict\":\"pass\",\"evidence\":[\"a:1\"]}]}\n```\nExample of what I mean:\n```json\n{\"points\":[]}\n```"
	out, err := ParseJudgeJSON(reply)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(out.Points) != 1 || out.Points[0].PointID != "p1" {
		t.Fatalf("the answer block must win over a trailing example: %+v", out.Points)
	}
}
