package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

func seedDraftForPinning(t *testing.T, bs *BlueprintService, workerID string) BlueprintVersion {
	t.Helper()
	ctx := context.Background()
	content := strings.ReplaceAll(bpJSON("pinned draft", "finish"), "agent:WORKER", "agent:"+workerID)
	bp, err := bs.Create(ctx, "pinned draft-"+workerID, "", content, "human", "")
	if err != nil {
		t.Fatalf("create blueprint: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	return versions[0]
}

func TestOrdinaryCreateRejectsDraftPin(t *testing.T) {
	gs, _, _, _, _ := propCluster(t)
	bs := NewBlueprintService(gs.st, events.NewBus())
	ctx := context.Background()
	agent := seedAgent(t, gs.st, "draft-worker")
	dom := seedLevelDomain(t, gs.st, "draft-domain", AcceptanceHITL)
	draft := seedDraftForPinning(t, bs, agent)
	_, err := gs.Create(ctx, Goal{
		Title: "ordinary", Description: "d", ProjectID: dom,
		AssigneeType: "agent", AssigneeID: agent, Status: "backlog",
		BlueprintVersionID: draft.ID,
	})
	if err == nil {
		t.Fatal("ordinary create must reject a draft pin")
	}
}

func TestProbeCreateAcceptsDraftPinAndDraftBecomesImmutable(t *testing.T) {
	gs, _, _, _, _ := propCluster(t)
	bs := NewBlueprintService(gs.st, events.NewBus())
	ctx := context.Background()
	agent := seedAgent(t, gs.st, "probe-worker")
	dom := seedLevelDomain(t, gs.st, "probe-domain", AcceptanceHITL)
	draft := seedDraftForPinning(t, bs, agent)
	g, err := gs.Create(ctx, Goal{
		Title: "probe", Description: "d", ProjectID: dom,
		AssigneeType: "agent", AssigneeID: agent, Status: "backlog",
		BlueprintVersionID: draft.ID,
		ExecutionContext:   GoalExecutionContextProbe,
	})
	if err != nil {
		t.Fatalf("probe create: %v", err)
	}
	if _, err := bs.UpdateDraft(ctx, draft.ID, `{"nodes":[],"edges":[]}`); err == nil {
		t.Fatal("UpdateDraft must reject a draft pinned by a goal")
	}
	if err := bs.DeleteVersion(ctx, draft.ID); err == nil {
		t.Fatal("DeleteVersion must continue to reject a pinned draft")
	}
	if _, err := gs.Get(ctx, g.ID); err != nil {
		t.Fatalf("get probe goal: %v", err)
	}
}
