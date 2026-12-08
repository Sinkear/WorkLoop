package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// patchCluster: one worker + one published 2-task blueprint + a frozen suite
// pinned to it. Staging is the only thing under test here, so the cluster
// arrives ready to stage.
func patchCluster(t *testing.T, level string) (*EvalService, *BlueprintService, *store.Store, *EvalSuite, *BlueprintVersion) {
	t.Helper()
	return patchClusterN(t, level, 5)
}

func patchClusterN(t *testing.T, level string, nCases int) (*EvalService, *BlueprintService, *store.Store, *EvalSuite, *BlueprintVersion) {
	t.Helper()
	_, _, _, st := newTestCluster(t)
	bs := NewBlueprintService(st, events.NewBus())
	es := NewEvalService(st, events.NewBus())
	worker := seedAgent(t, st, "worker")
	var dom string
	if level == AcceptanceHOOTL {
		dom = seedHootlDomain(t, st)
	} else {
		dom = seedLevelDomain(t, st, "p-patch", level)
	}
	v := seedPublishedBlueprint(t, bs, worker, "demo", "step two brief")
	ctx := context.Background()
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: v.ID})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	ex := &scriptedExecutor{}
	for i := 0; i < nCases; i++ {
		c, err := es.AddCase(ctx, su.ID, sampleCase("c"+string(rune('a'+i)), true))
		if err != nil {
			t.Fatalf("case: %v", err)
		}
		if _, fails, err := es.ValidateCase(ctx, c.ID, ex, ex); err != nil || len(fails) > 0 {
			t.Fatalf("validate: %v %v", err, fails)
		}
	}
	frozen, err := es.FreezeSuite(ctx, su.ID)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	return es, bs, st, frozen, v
}

func specOf(t *testing.T, content string) *SpecGraph {
	t.Helper()
	var g SpecGraph
	if err := json.Unmarshal([]byte(content), &g); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	return &g
}

func briefPatch(t *testing.T, content, newBrief string) RSIPatch {
	t.Helper()
	g := specOf(t, content)
	var n2 *SpecNode
	for i := range g.Nodes {
		if g.Nodes[i].ID == "n2" {
			n2 = &g.Nodes[i]
		}
	}
	if n2 == nil {
		t.Fatal("fixture has no n2")
	}
	n2.Task.Brief = newBrief
	return RSIPatch{
		Ops:            []BlueprintPatch{{Op: "update_node", ID: "n2", Node: n2}},
		ExpectedEffect: "step two stops losing the case path",
		RetestPlan:     "c1 + regression cases",
	}
}

func TestStagePatchMaterialisesDraft(t *testing.T) {
	es, bs, _, frozen, v := patchCluster(t, AcceptanceHITL)
	ctx := context.Background()
	staged, err := es.StageCandidate(ctx, frozen.ID, v.ID, briefPatch(t, v.Content, "new brief"), PatchMain)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if staged.Role != PatchMain || staged.VersionID == "" || staged.RejectedReason != "" {
		t.Fatalf("staged = %+v", staged)
	}
	draft, err := bs.GetVersion(ctx, staged.VersionID)
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	if draft.Status != "draft" {
		t.Fatalf("staged content must stay a draft, got %s", draft.Status)
	}
	if draft.Version != 2 {
		t.Fatalf("draft version = %d, want 2", draft.Version)
	}
	if !strings.Contains(draft.Content, "new brief") {
		t.Fatalf("draft content lost the patch: %s", draft.Content)
	}
	if draft.ContentHash == "" {
		t.Fatalf("draft must carry a content hash")
	}
}

func TestStageRejectsGatePatchOnHootlProject(t *testing.T) {
	// A gate workflow can only exist in a hitl project, so the honest way to
	// reach "hootl project, gated workflow" is the historical one: publish
	// while hitl, then the project level changes.
	_, _, _, st := newTestCluster(t)
	bs := NewBlueprintService(st, events.NewBus())
	es := NewEvalService(st, events.NewBus())
	worker := seedAgent(t, st, "worker")
	dom := seedLevelDomain(t, st, "p-gate", AcceptanceHITL)
	ctx := context.Background()
	bp, err := bs.Create(ctx, "gated", "", gateJSON(worker), "human", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	v, err := bs.Publish(ctx, versions[0].ID, "init")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE domain SET acceptance_level='hootl' WHERE id=?`, dom); err != nil {
		t.Fatalf("flip level: %v", err)
	}
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: v.ID})
	if err != nil {
		t.Fatalf("suite: %v", err)
	}
	ex := &scriptedExecutor{}
	for i := 0; i < 5; i++ {
		c, err := es.AddCase(ctx, su.ID, sampleCase("c"+string(rune('a'+i)), true))
		if err != nil {
			t.Fatalf("case: %v", err)
		}
		if _, fails, err := es.ValidateCase(ctx, c.ID, ex, ex); err != nil || len(fails) > 0 {
			t.Fatalf("validate: %v %v", err, fails)
		}
	}
	frozen, err := es.FreezeSuite(ctx, su.ID)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	// Touch a task that has nothing to do with the gate: the refusal must come
	// from the graph's gate, not from the patch itself.
	g := specOf(t, v.Content)
	var target *SpecNode
	for i := range g.Nodes {
		if g.Nodes[i].ID == "n_ok" {
			target = &g.Nodes[i]
		}
	}
	if target == nil {
		t.Fatal("gate fixture has no n_ok")
	}
	target.Task.Brief = "ship it faster"
	patch := RSIPatch{
		Ops:            []BlueprintPatch{{Op: "update_node", ID: "n_ok", Node: target}},
		ExpectedEffect: "faster shipping",
		RetestPlan:     "c1",
	}
	_, err = es.StageCandidate(ctx, frozen.ID, v.ID, patch, PatchMain)
	if err == nil || !strings.Contains(err.Error(), "V7") {
		t.Fatalf("a hootl project with a gate in the graph must refuse staging with V7, got %v", err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM blueprint_version WHERE blueprint_id=? AND status='draft'`, v.BlueprintID).Scan(&n); err != nil {
		t.Fatalf("count drafts: %v", err)
	}
	if n != 0 {
		t.Fatalf("a rejected patch must not leave a draft behind, found %d", n)
	}
}

func TestStageRejectsStructuralAndDeclarativeGarbage(t *testing.T) {
	es, bs, _, frozen, v := patchCluster(t, AcceptanceHITL)
	ctx := context.Background()
	base := briefPatch(t, v.Content, "x")
	casesToTry := []struct {
		name string
		p    RSIPatch
		want string
	}{
		{"no ops", RSIPatch{ExpectedEffect: "e", RetestPlan: "r"}, "at least one op"},
		{"no effect", RSIPatch{Ops: base.Ops, RetestPlan: "r"}, "expected_effect"},
		{"no retest", RSIPatch{Ops: base.Ops, ExpectedEffect: "e"}, "retest_plan"},
		{"unknown op", RSIPatch{Ops: []BlueprintPatch{{Op: "set_prompt"}}, ExpectedEffect: "e", RetestPlan: "r"}, "unknown op"},
	}
	for _, c := range casesToTry {
		_, err := es.StageCandidate(ctx, frozen.ID, v.ID, c.p, PatchMain)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
	var n int
	if err := bs.st.DB().QueryRow(`SELECT COUNT(*) FROM blueprint_version WHERE blueprint_id=? AND status='draft'`, v.BlueprintID).Scan(&n); err != nil {
		t.Fatalf("count drafts: %v", err)
	}
	if n != 0 {
		t.Fatalf("refusals must not materialise drafts, found %d", n)
	}
}

func TestStageRefusesForeignBase(t *testing.T) {
	es, bs, _, frozen, v := patchCluster(t, AcceptanceHITL)
	ctx := context.Background()
	// Publish a second version on the same blueprint; the suite still pins the
	// first, so staging against the second must be refused.
	d, err := bs.NewDraft(ctx, v.BlueprintID, "next")
	if err != nil {
		t.Fatalf("new draft: %v", err)
	}
	other, err := bs.Publish(ctx, d.ID, "next")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	_, err = es.StageCandidate(ctx, frozen.ID, other.ID, briefPatch(t, other.Content, "z"), PatchMain)
	if err == nil || !strings.Contains(err.Error(), "not the version this case set pins") {
		t.Fatalf("foreign base must be refused, got %v", err)
	}
}

func TestStageCandidatesCapsAtTwoAndDemotesBadBackup(t *testing.T) {
	es, _, _, frozen, v := patchCluster(t, AcceptanceHITL)
	ctx := context.Background()
	good := briefPatch(t, v.Content, "a")
	bad := RSIPatch{Ops: []BlueprintPatch{{Op: "delete_node", ID: "n9"}}, ExpectedEffect: "e", RetestPlan: "r"}
	third := briefPatch(t, v.Content, "c")
	staged, err := es.StageCandidates(ctx, frozen.ID, v.ID, []RSIPatch{good, bad, third})
	if err != nil {
		t.Fatalf("stage candidates: %v", err)
	}
	if len(staged) != 2 {
		t.Fatalf("staged %d candidates, want 2 (cap)", len(staged))
	}
	if staged[0].Role != PatchMain || staged[0].VersionID == "" {
		t.Fatalf("main = %+v", staged[0])
	}
	if staged[1].Role != PatchBackup || staged[1].VersionID != "" || staged[1].RejectedReason == "" {
		t.Fatalf("invalid backup must be recorded as rejected, got %+v", staged[1])
	}
}

func TestStageRejectsUnfrozenSuite(t *testing.T) {
	es, _, _, frozen, v := patchCluster(t, AcceptanceHITL)
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: frozen.ProjectID, BlueprintVersionID: v.ID})
	if err == nil {
		_, err = es.StageCandidate(context.Background(), su.ID, v.ID, briefPatch(t, v.Content, "b"), PatchMain)
	}
	if err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Fatalf("unfrozen suite must refuse staging, got %v", err)
	}
	if errors.Is(err, errPatchRejected) {
		t.Fatalf("an unfrozen suite is a caller error, not a bad proposal: %v", err)
	}
}
