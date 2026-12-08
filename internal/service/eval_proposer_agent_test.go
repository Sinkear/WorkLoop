package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

type stubProposer struct {
	reply string
	err   error
	seen  string
}

func (s *stubProposer) InvokeProposer(_ context.Context, prompt string) (string, error) {
	s.seen = prompt
	return s.reply, s.err
}

func TestParsePatchJSONIsStrict(t *testing.T) {
	good := `{"ops":[{"op":"update_node","id":"n2","node":{"id":"n2","type":"task","title":"t","task":{"assignee":"agent:x","brief":"b"}}}],"expected_effect":"case c fails on ambiguity","retest_plan":"rerun case c and see if ambiguity persists"}`
	if _, err := ParsePatchJSON(good); err != nil {
		t.Fatalf("good patch rejected: %v", err)
	}
	cases := map[string]string{
		"no ops":        `{"ops":[],"expected_effect":"x","retest_plan":"y"}`,
		"no effect":     `{"ops":[{"op":"update_node","id":"n2","node":{"id":"n2","type":"task","title":"t","task":{"assignee":"agent:x","brief":"b"}}}],"retest_plan":"y"}`,
		"no plan":       `{"ops":[{"op":"update_node","id":"n2","node":{"id":"n2","type":"task","title":"t","task":{"assignee":"agent:x","brief":"b"}}}],"expected_effect":"x"}`,
		"unknown op":    `{"ops":[{"op":"rewrite_everything"}],"expected_effect":"x","retest_plan":"y"}`,
		"unknown field": `{"ops":[{"op":"update_node","id":"n2"}],"expected_effect":"x","retest_plan":"y","score":0.9}`,
		"no json":       `I would improve the brief.`,
	}
	for name, reply := range cases {
		if _, err := ParsePatchJSON(reply); err == nil {
			t.Fatalf("%s: must be rejected", name)
		}
	}
}

func TestAskPromptShowsGraphAndTitlesNotRubric(t *testing.T) {
	su := &EvalSuite{ID: "s1", BlueprintID: "bp1"}
	prompt := AskPrompt(su, `{"nodes":[{"id":"n1"}]}`, []string{"case alpha"}, "bp1 v3", IterationFocusToken)
	for _, want := range []string{"bp1 v3", `{"nodes":[{"id":"n1"}]}`, "case alpha", "expected_effect", "retest_plan"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
	// Titles only: no rubric statements or evidence hints.
	if strings.Contains(prompt, "statement:") || strings.Contains(prompt, "evidence hint:") {
		t.Fatalf("proposer must not see the rubric:\n%s", prompt)
	}
	if !strings.Contains(prompt, "省 Token") || !strings.Contains(prompt, "never relaxes") {
		t.Fatalf("proposer must receive the round focus and its guardrail:\n%s", prompt)
	}
}

func TestProposeAndStageStagesWhatTheAgentReturned(t *testing.T) {
	es, _, _, su, base := patchCluster(t, AcceptanceHITL)
	patched := briefPatch(t, base.Content, "a precisely specified second step")
	raw, err := json.Marshal(patched)
	if err != nil {
		t.Fatalf("marshal patch: %v", err)
	}
	p := &stubProposer{reply: string(raw)}
	staged, err := es.ProposeAndStage(context.Background(), su.ID, base.ID, &AgentProposer{Invoker: p})
	if err != nil {
		t.Fatalf("propose+stage: %v", err)
	}
	if staged.Role != PatchMain || staged.VersionID == "" {
		t.Fatalf("staged = %+v", staged)
	}
	if !strings.Contains(p.seen, base.Content) {
		t.Fatal("proposer did not receive the pinned spec graph")
	}
}

func TestProposalCannotTargetADraftSuite(t *testing.T) {
	_, _, _, st := newTestCluster(t)
	bs := NewBlueprintService(st, events.NewBus())
	es := NewEvalService(st, events.NewBus())
	worker := seedAgent(t, st, "worker")
	dom := seedLevelDomain(t, st, "p-propose", AcceptanceHITL)
	v := seedPublishedBlueprint(t, bs, worker, "demo", "brief")
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintVersionID: v.ID})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	_, err = es.ProposeAndStage(context.Background(), su.ID, v.ID, &AgentProposer{Invoker: &stubProposer{reply: "{}"}})
	if err == nil {
		t.Fatal("a draft suite must not accept proposals")
	}
}
