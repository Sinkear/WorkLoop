package service

// Phase A acceptance tests (docs/BLUEPRINT-PROPOSAL.md §7 Phase A):
// A1 spec-driven goal cannot finalize done while compiled nodes are still
//    pending/running (the completeness checker — a skipped compile beat or a
//    leaked node structurally blocks finalization);
// A2 Activate is exactly-once: a blueprint compiles its full topology in one
//    transaction (ungated tasks run immediately, gated tasks wait for wake);
//    reactivation after terminal states never re-compiles;
// A3 CreateSubGoal is structurally refused on a blueprint-driven goal;
// A4 the beat-2 release path (wakeDependentsTx) resolves {{node.*}} refs and
//    marks the node running when the gated task's first run is born;
// A5 condition choices prune the graph at beat 1 (skipped tasks never run);
// A6 hash/integrity gate: a drifted pinned version refuses to compile;
// A7 published versions are immutable (draft-editable, published not);
// A8 infer goals (blueprint_version_id='') are untouched by every hook —
//    the four terminal hooks and the guard count are all no-ops.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// bpCluster wires the blueprint service into the standard test cluster.
func bpCluster(t *testing.T) (*GoalService, *RunService, *BlueprintService, *store.Store) {
	t.Helper()
	gs, rs, _, st := newTestCluster(t)
	bs := NewBlueprintService(st, events.NewBus())
	return gs, rs, bs, st
}

// bpJSON builds a small but complete spec: n1 → n2 → end (task,task,end).
// Edges carry explicit source_handle="done" (the task node's port) and every
// node needs a title — V1 rules.
func bpJSON(title, brief2 string) string {
	return `{
  "name": "bp",
  "description": "test blueprint",
  "nodes": [
    {"id": "n1", "type": "task", "title": "step one",
     "task": {"assignee": "agent:WORKER", "brief": "do {{goal.title}} first"}},
    {"id": "n2", "type": "task", "title": "step two",
     "task": {"assignee": "agent:WORKER", "brief": "` + brief2 + `"}},
    {"id": "n9", "type": "end", "title": "fin"}
  ],
  "edges": [
    {"source": "n1", "source_handle": "done", "target": "n2"},
    {"source": "n2", "source_handle": "done", "target": "n9"}
  ]
}`
}

// seedPublishedBlueprint registers + publishes a blueprint whose task
// assignees reference the given worker agent id (substituted for WORKER).
func seedPublishedBlueprint(t *testing.T, bs *BlueprintService, workerID, title, brief2 string) *BlueprintVersion {
	t.Helper()
	ctx := context.Background()
	content := strings.ReplaceAll(bpJSON(title, brief2), "agent:WORKER", "agent:"+workerID)
	bp, err := bs.Create(ctx, "bp-"+workerID, "", content, "human", "")
	if err != nil {
		t.Fatalf("create blueprint: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("blueprint versions missing: %v", err)
	}
	v, err := bs.Publish(ctx, versions[0].ID, "init")
	if err != nil {
		t.Fatalf("publish blueprint: %v", err)
	}
	return v
}

func blueprintNodeStates(t *testing.T, st *store.Store, goalID string) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(context.Background(),
		`SELECT node_key, state FROM blueprint_node WHERE goal_id=?`, goalID)
	if err != nil {
		t.Fatalf("scan blueprint nodes: %v", err)
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var k, s string
		if err := rows.Scan(&k, &s); err != nil {
			t.Fatalf("scan node state: %v", err)
		}
		m[k] = s
	}
	return m
}

// finishSubGoalRunAndAdvance finishes the sub-goal's current run as completed.
// The machine-verify path (no verifier) flips the sub_goal to verified inside
// the same Finish call, which also marks the blueprint node settled.
func finishSubGoalRunCompleted(t *testing.T, rs *RunService, st *store.Store, sgID string) {
	t.Helper()
	if err := rs.Finish(context.Background(), latestSubGoalRunID(t, st, sgID), "completed", "all good"); err != nil {
		t.Fatalf("finish sub-goal run: %v", err)
	}
}

// compileFixture: a published blueprint (worker → worker chain) + a BACKLOG
// goal pinned to it, ready to Activate.
func compileFixture(t *testing.T, gs *GoalService, bs *BlueprintService, st *store.Store, brief2 string) (goalID, versionID, workerID string) {
	t.Helper()
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	owner := seedAgent(t, st, "owner")
	domID := seedHootlDomain(t, st)
	v := seedPublishedBlueprint(t, bs, worker, "demo", brief2)
	g, err := gs.Create(ctx, Goal{
		Title: "bp goal", Description: "d", ProjectID: domID,
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog",
		BlueprintVersionID: v.ID,
	})
	if err != nil {
		t.Fatalf("create pinned goal: %v", err)
	}
	return g.ID, v.ID, worker
}

// A1 + part of A2: after Activate the goal compiles; while the second task
// is still gated (pending), finishing the owner's run CANNOT finalize the
// goal — the guard holds on blueprint pending nodes. Completing both tasks
// settles every node and lets the goal finalize.
func TestBlueprintGuardBlocksFinalizationUntilNodesSettle(t *testing.T) {
	gs, rs, bs, st := bpCluster(t)
	ctx := context.Background()
	goalID, _, _ := compileFixture(t, gs, bs, st, "second step after {{node.n1.output}}")

	if _, err := gs.Activate(ctx, goalID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	states := blueprintNodeStates(t, st, goalID)
	if states["n1"] != "running" || states["n2"] != "pending" || states["n9"] != "pending" {
		t.Fatalf("post-compile states wrong: %v", states)
	}

	// The owner run finishes "successfully" — but n2 is still gated/pending.
	ownerRun, err := rs.EnqueueForGoal(ctx, *mustGoal(t, gs, goalID))
	if err != nil {
		t.Fatalf("enqueue owner run: %v", err)
	}
	if err := rs.Finish(ctx, ownerRun.ID, "completed", "owner done"); err != nil {
		t.Fatalf("finish owner run: %v", err)
	}
	g, err := gs.Get(ctx, goalID)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status == "done" {
		t.Fatalf("goal finalized while blueprint node n2 still pending — the completeness check is broken")
	}

	// Worker finishes task 1 → its node settles, task 2 releases with its
	// brief resolved (beat 2), then finishes too. Now the goal CAN finalize.
	sgs, err := gs.ListSubGoals(ctx, goalID)
	if err != nil || len(sgs) != 2 {
		t.Fatalf("expected 2 compiled sub-goals, got %d (%v)", len(sgs), err)
	}
	// Find by depends_on shape: the ungated one first.
	var first, second *SubGoal
	for i := range sgs {
		if len(sgs[i].DependsOn) == 0 {
			first = &sgs[i]
		} else {
			second = &sgs[i]
		}
	}
	if first == nil || second == nil {
		t.Fatalf("compiled topology lost its gating shape: %+v", sgs)
	}
	finishSubGoalRunCompleted(t, rs, st, first.ID)

	secondGot, err := gs.GetSubGoal(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(secondGot.Description, "{{node.") {
		t.Fatalf("gated task brief still has unresolved node refs after release (beat 2): %q", secondGot.Description)
	}
	if !strings.Contains(secondGot.Description, "all good") {
		t.Fatalf("beat-2 must substitute the upstream run summary, got %q", secondGot.Description)
	}
	if n := subGoalRunCount(t, st, second.ID); n != 1 {
		t.Fatalf("released gated task must have exactly 1 run, got %d", n)
	}
	finishSubGoalRunCompleted(t, rs, st, second.ID)

	states = blueprintNodeStates(t, st, goalID)
	if states["n1"] != "settled" || states["n2"] != "settled" {
		t.Fatalf("task nodes must be settled after their runs verify, got %v", states)
	}
	// n9 (end) flips LAZILY inside the next guard evaluation — by design
	// (the guard is the single place that observes "all tasks terminal").

	// Final owner reconcile: the guard now passes — the end node flips and
	// the goal finalizes.
	finalRun, err := rs.EnqueueForGoal(ctx, *mustGoal(t, gs, goalID))
	if err != nil {
		t.Fatalf("enqueue final owner run: %v", err)
	}
	if err := rs.Finish(ctx, finalRun.ID, "completed", "all verified"); err != nil {
		t.Fatalf("finish final owner run: %v", err)
	}
	g, err = gs.Get(ctx, goalID)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != "done" {
		t.Fatalf("goal with all-settled blueprint nodes must finalize to done, got %q", g.Status)
	}
	states = blueprintNodeStates(t, st, goalID)
	if states["n9"] != "settled" {
		t.Fatalf("end node must flip settled at finalization, got %q", states["n9"])
	}
}

func mustGoal(t *testing.T, gs *GoalService, id string) *Goal {
	t.Helper()
	g, err := gs.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("load goal %s: %v", id, err)
	}
	return g
}

// A2: Activate compiles exactly once. A terminal goal re-activated (admin
// path) hits the reopen guard — existing rows mean no re-compile, so the
// sub-goal count does not double.
func TestBlueprintCompileIsExactlyOnce(t *testing.T) {
	gs, rs, bs, st := bpCluster(t)
	ctx := context.Background()
	goalID, _, _ := compileFixture(t, gs, bs, st, "second step")

	if _, err := gs.Activate(ctx, goalID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	sgs, err := gs.ListSubGoals(ctx, goalID)
	if err != nil || len(sgs) != 2 {
		t.Fatalf("first compile must produce 2 sub-goals, got %d (%v)", len(sgs), err)
	}

	// Cancel the ungated task: the cascade (failGatedDependentsTx) fails the
	// gated one in the same transaction — so ONE cancel closes both. The
	// blueprint mirror must record BOTH as failed (not pending), otherwise
	// the guard would hold the reopen forever.
	var ungatedID string
	for i := range sgs {
		if len(sgs[i].DependsOn) == 0 {
			ungatedID = sgs[i].ID
		}
	}
	if _, err := gs.CancelSubGoal(ctx, ungatedID); err != nil {
		t.Fatalf("cancel ungated sub-goal: %v", err)
	}
	states := blueprintNodeStates(t, st, goalID)
	if states["n1"] != "failed" || states["n2"] != "failed" {
		t.Fatalf("cascade must fail both spec nodes (n1/n2), got %v", states)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE goal SET status='backlog' WHERE id=?`, goalID); err != nil {
		t.Fatal(err)
	}
	if _, err := gs.Activate(ctx, goalID); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	sgs2, err := gs.ListSubGoals(ctx, goalID)
	if err != nil || len(sgs2) != 2 {
		t.Fatalf("reopen must not recompile the blueprint — sub-goal count must stay 2, got %d (%v)", len(sgs2), err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blueprint_node WHERE goal_id=?`, goalID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("reopen must not duplicate blueprint_node rows (want 3, got %d)", n)
	}
	_ = rs
}

// A3: ad-hoc sub-goal creation is refused on a blueprint-driven goal.
func TestBlueprintGoalRefusesAdHocSubGoals(t *testing.T) {
	gs, rs, bs, st := bpCluster(t)
	ctx := context.Background()
	goalID, _, worker := compileFixture(t, gs, bs, st, "second step")
	if _, err := gs.Activate(ctx, goalID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	_, err := gs.CreateSubGoal(ctx, goalID, "sneaky", "ad hoc", worker, "", nil, "human", "")
	if err == nil {
		t.Fatalf("CreateSubGoal must be structurally refused on a blueprint-driven goal")
	}
	if !strings.Contains(err.Error(), "blueprint-driven") {
		t.Fatalf("refusal must name the blueprint contract, got: %v", err)
	}
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("refusal must be a validation error, got %T %v", err, err)
	}
	_ = rs
}

// A5: conditions prune at beat 1 — the not-chosen branch's tasks are born
// 'skipped', never get sub_goal rows, and the chosen branch gates correctly.
func TestBlueprintConditionPrunesAtCompile(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	owner := seedAgent(t, st, "owner")
	domID := seedDomain(t, st)
	content := `{
  "name": "cond", "description": "",
  "nodes": [
    {"id": "t_root", "type": "task", "title": "root",
     "task": {"assignee": "agent:` + worker + `", "brief": "always runs"}},
    {"id": "c1", "type": "condition", "title": "branch?",
     "condition": {"cases": [{"id": "hot", "test": "goal.category == \"hitl\""}]}},
    {"id": "t_hot", "type": "task", "title": "hot path",
     "task": {"assignee": "agent:` + worker + `", "brief": "only for hitl"}},
    {"id": "t_cold", "type": "task", "title": "cold path",
     "task": {"assignee": "agent:` + worker + `", "brief": "only for hootl"}},
    {"id": "n9", "type": "end", "title": "fin"}
  ],
  "edges": [
    {"source": "t_root", "source_handle": "done", "target": "c1"},
    {"source": "c1", "source_handle": "hot", "target": "t_hot"},
    {"source": "c1", "source_handle": "else", "target": "t_cold"},
    {"source": "t_hot", "source_handle": "done", "target": "n9"},
    {"source": "t_cold", "source_handle": "done", "target": "n9"}
  ]
}`
	bp, err := bs.Create(ctx, "cond-bp", "", content, "human", "")
	if err != nil {
		t.Fatalf("create cond blueprint: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("versions: %v", err)
	}
	v, err := bs.Publish(ctx, versions[0].ID, "init")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	// Category hitl → the 'hot' case matches → t_cold must be pruned.
	g, err := gs.Create(ctx, Goal{
		Title: "hot goal", ProjectID: domID, Category: "hitl",
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog",
		BlueprintVersionID: v.ID,
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if _, err := gs.Activate(ctx, g.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	states := blueprintNodeStates(t, st, g.ID)
	if states["t_cold"] != "skipped" {
		t.Fatalf("cold-branch task must be pruned to skipped, got %q", states["t_cold"])
	}
	if states["t_hot"] != "pending" {
		t.Fatalf("hot-branch task must survive (gated), got %q", states["t_hot"])
	}
	var sgCount int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sub_goal WHERE goal_id=?`, g.ID).Scan(&sgCount); err != nil {
		t.Fatal(err)
	}
	if sgCount != 2 {
		t.Fatalf("pruned task must never get a sub_goal (want 2: root+hot, got %d)", sgCount)
	}
}

// A6: a drifted pinned version (content_hash mismatch) refuses to compile —
// the activation fails and the goal stays backlog (no partial compile).
func TestBlueprintDriftedVersionRefusesCompile(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	goalID, versionID, _ := compileFixture(t, gs, bs, st, "second step")
	// Corrupt the stored content without fixing the hash.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE blueprint_version SET content='{\"name\":\"x\"}' WHERE id=?`, versionID); err != nil {
		t.Fatal(err)
	}
	_, err := gs.Activate(ctx, goalID)
	if err == nil {
		t.Fatalf("activation must refuse to compile a drifted pinned version")
	}
	if !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("refusal must name the hash mismatch, got: %v", err)
	}
	g := mustGoal(t, gs, goalID)
	if g.Status != "backlog" {
		t.Fatalf("a refused compile must leave the goal in backlog, got %q", g.Status)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blueprint_node WHERE goal_id=?`, goalID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a refused compile must leave zero blueprint_node rows, got %d", n)
	}
}

// A7: draft versions are editable; published versions are immutable.
func TestBlueprintPublishedVersionsAreImmutable(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "imm-worker")
	bp, err := bs.Create(ctx, "imm", "", strings.ReplaceAll(bpJSON("t", "b"), "agent:WORKER", "agent:"+worker), "human", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("versions: %v", err)
	}
	wj := func(brief string) string {
		return strings.ReplaceAll(bpJSON("t", brief), "agent:WORKER", "agent:"+worker)
	}
	v := versions[0]
	if _, err := bs.UpdateDraft(ctx, v.ID, wj("b2")); err != nil {
		t.Fatalf("draft must be editable: %v", err)
	}
	pub, err := bs.Publish(ctx, v.ID, "v1")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := bs.UpdateDraft(ctx, pub.ID, wj("b3")); err == nil {
		t.Fatalf("published version must refuse content edits")
	}
	// NewDraft carries the content forward as an editable v2.
	d2, err := bs.NewDraft(ctx, bp.ID, "iterate")
	if err != nil {
		t.Fatalf("new draft: %v", err)
	}
	if d2.Version != 2 || d2.Status != "draft" {
		t.Fatalf("new draft must be v2/draft, got v%d/%s", d2.Version, d2.Status)
	}
	if !strings.Contains(d2.Content, "b2") {
		t.Fatalf("new draft must carry the published content forward, got %s", d2.Content)
	}
}

// A8: every hook is a no-op for infer goals. A plain infer goal with an
// ad-hoc sub-goal runs the full existing lifecycle unchanged, and no
// blueprint_node rows appear.
func TestInferGoalUnaffectedByBlueprintHooks(t *testing.T) {
	gs, rs, _, st := newTestCluster(t)
	ctx := context.Background()
	a := seedAgent(t, st, "a")
	b := seedAgent(t, st, "b")
	domID := seedHootlDomain(t, st)
	g, err := gs.Create(ctx, Goal{Title: "infer", Description: "d", ProjectID: domID, AssigneeType: "agent", AssigneeID: a, Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if g.BlueprintVersionID != "" {
		t.Fatalf("infer goal must pin no blueprint, got %q", g.BlueprintVersionID)
	}
	sg, err := gs.CreateSubGoal(ctx, g.ID, "step", "work", b, "", nil, "human", "")
	if err != nil {
		t.Fatalf("infer goal must still allow ad-hoc sub-goals: %v", err)
	}
	finishSubGoalRunCompleted(t, rs, st, sg.ID)
	sgGot, err := gs.GetSubGoal(ctx, sg.ID)
	if err != nil || sgGot.Status != "verified" {
		t.Fatalf("infer sub-goal must verify through the existing path, got %q (%v)", sgGot.Status, err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blueprint_node WHERE goal_id=?`, g.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("infer goal must produce no blueprint_node rows, got %d", n)
	}
	// The guard's pending count is 0 — finalization is driven by the
	// existing pendingSG/pendingChanges conditions only.
	r := enqueueFirst(t, rs, g)
	if err := rs.Finish(ctx, r.ID, "completed", "done"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	gg := mustGoal(t, gs, g.ID)
	if gg.Status != "done" {
		t.Fatalf("infer goal must finalize through the unchanged path, got %q", gg.Status)
	}
}

// TestBlueprintSquadAssigneeCompilesToLeader pins the multi-squad question
// (m01687): a task node assigned to a SQUAD compiles to a sub_goal owned by
// that squad's LEADER agent. Runs are claimed per agent (Claim JOINs the
// agent table), so shipping a squad id into run.agent_id would deadlock the
// node in the queue forever — compile-time resolution is the fix.
func TestBlueprintSquadAssigneeCompilesToLeader(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()

	leader := seedAgent(t, st, "squad-leader")
	owner := seedAgent(t, st, "owner")
	sqSvc := NewSquadService(st, events.NewBus())
	sq, err := sqSvc.Create(ctx, Squad{Name: "ops-squad", Description: "ops", LeaderID: leader})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}

	content := strings.ReplaceAll(bpJSON("squad chain", "finish it"), "agent:WORKER", "squad:"+sq.ID)
	bp, err := bs.Create(ctx, "bp-squad", "", content, "human", "")
	if err != nil {
		t.Fatalf("create blueprint: %v", err)
	}
	_, versions, err := bs.Get(ctx, bp.ID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("blueprint versions missing: %v", err)
	}
	if _, err := bs.Publish(ctx, versions[0].ID, "init"); err != nil {
		t.Fatalf("publish blueprint: %v", err)
	}

	domain := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{
		Title: "multi squad", AssigneeType: "agent", AssigneeID: owner,
		Status: "backlog", ProjectID: domain, BlueprintVersionID: versions[0].ID,
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if _, err := gs.Activate(ctx, g.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}

	var got []struct{ id, assignee string }
	rows, err := st.DB().QueryContext(ctx,
		`SELECT id, assignee_id FROM sub_goal WHERE goal_id=? ORDER BY created_at`, g.ID)
	if err != nil {
		t.Fatalf("query sub-goals: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r struct{ id, assignee string }
		if err := rows.Scan(&r.id, &r.assignee); err != nil {
			t.Fatalf("scan sub-goal: %v", err)
		}
		got = append(got, r)
	}
	if len(got) != 2 {
		t.Fatalf("compiled sub-goals = %d, want 2", len(got))
	}
	for _, r := range got {
		if r.assignee != leader {
			t.Fatalf("sub_goal %s assignee = %q, want leader agent %q (squad ids deadlock Claim)", r.id, r.assignee, leader)
		}
	}
}

// TestValidateSpecTaskPortsAreBroadcast (方案 A, 2026-12): a task/spawn
// declares exactly one output port, done, and that port is a BROADCAST
// dependency — several edges on it are all live at once. There is no
// "failed" port: failure is the work item's lifecycle, not a graph branch.
// Only an exact duplicate (same source, handle AND target) is rejected.
func TestValidateSpecTaskPortsAreBroadcast(t *testing.T) {
	task := func(id, title string) SpecNode {
		return SpecNode{ID: id, Type: "task", Title: title,
			Task: &SpecTask{Assignee: "agent:w", Brief: "do " + id}}
	}
	end := func(id string) SpecNode {
		return SpecNode{ID: id, Type: "end", Title: "fin"}
	}
	edge := func(src, handle, dst string) SpecEdge {
		return SpecEdge{Source: src, SourceHandle: handle, Target: dst}
	}
	graph := func(nodes []SpecNode, edges []SpecEdge) *SpecGraph {
		return &SpecGraph{Name: "ports", Nodes: nodes, Edges: edges}
	}

	t.Run("done fans out", func(t *testing.T) {
		g := graph(
			[]SpecNode{task("n1", "root"), task("n2", "left"), task("n3", "right"), end("n9")},
			[]SpecEdge{edge("n1", "done", "n2"), edge("n1", "done", "n3"),
				edge("n2", "done", "n9"), edge("n3", "done", "n9")})
		if probs := ValidateSpec(g); len(probs) != 0 {
			t.Fatalf("fan-out should validate, got %v", probs)
		}
	})

	t.Run("failed port is gone", func(t *testing.T) {
		g := graph(
			[]SpecNode{task("n1", "root"), task("n2", "next"), end("n9")},
			[]SpecEdge{edge("n1", "done", "n2"), edge("n1", "failed", "n9"),
				edge("n2", "done", "n9")})
		probs := strings.Join(ValidateSpec(g), "\n")
		if !strings.Contains(probs, `"failed" is not a declared port`) {
			t.Fatalf("failed handle must be rejected, got %v", probs)
		}
	})

	t.Run("exact duplicate rejected", func(t *testing.T) {
		g := graph(
			[]SpecNode{task("n1", "root"), task("n2", "next"), end("n9")},
			[]SpecEdge{edge("n1", "done", "n2"), edge("n1", "done", "n2"),
				edge("n2", "done", "n9")})
		probs := strings.Join(ValidateSpec(g), "\n")
		if !strings.Contains(probs, "duplicate edge") {
			t.Fatalf("exact duplicate must be rejected, got %v", probs)
		}
	})

	t.Run("done is mandatory", func(t *testing.T) {
		g := graph(
			[]SpecNode{task("n1", "root"), task("n2", "next"), end("n9")},
			[]SpecEdge{edge("n1", "done", "n2"), edge("n2", "done", "n9"),
				edge("n1", "done", "n9")})
		// n1 has done edges, n2 has done → valid; now drop n2's only edge.
		g.Edges = []SpecEdge{edge("n1", "done", "n2"), edge("n1", "done", "n9")}
		probs := strings.Join(ValidateSpec(g), "\n")
		if !strings.Contains(probs, `mandatory port "done" has no outbound edge`) {
			t.Fatalf("missing done edge must be rejected, got %v", probs)
		}
	})
}

// TestEnsureDefaultWorkflow: a freshly created squad must end up with a
// published default workflow, and a second call must be idempotent (the task
// form resolves this value when the user starts a task). This is the backend
// half of the "project + squad but no workflow" onboarding fix.
func TestEnsureDefaultWorkflow(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	_ = gs
	ctx := context.Background()
	leader := seedAgent(t, st, "default-flow-leader")
	sq, err := NewSquadService(st, events.NewBus()).Create(ctx, Squad{
		Name: "默认流小队", LeaderID: leader,
	})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}

	bp, ver, created, err := bs.EnsureDefaultWorkflow(ctx, sq.ID)
	if err != nil {
		t.Fatalf("ensure default workflow: %v", err)
	}
	if !created || bp == nil || ver == nil {
		t.Fatalf("first ensure must create+publish, got bp=%v ver=%v created=%v", bp, ver, created)
	}
	if ver.Status != "published" {
		t.Fatalf("default workflow version must be published, got %q", ver.Status)
	}
	fresh, err := NewSquadService(st, events.NewBus()).Get(ctx, sq.ID)
	if err != nil {
		t.Fatalf("reload squad: %v", err)
	}
	if fresh.DefaultWorkflowID != bp.ID {
		t.Fatalf("squad default workflow = %q, want %q", fresh.DefaultWorkflowID, bp.ID)
	}

	bp2, ver2, created2, err := bs.EnsureDefaultWorkflow(ctx, sq.ID)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if created2 || bp2 == nil || bp2.ID != bp.ID || ver2 == nil || ver2.ID != ver.ID {
		t.Fatalf("second ensure must reuse the same published default, got bp=%v ver=%v created=%v", bp2, ver2, created2)
	}
}

// TestEnsureDefaultWorkflowRespectsExplicitNoDefault: an existing published
// workflow without default_workflow_id is the squad page's explicit
// "auto-decompose, do not pin" choice; Ensure must not silently promote it.
func TestEnsureDefaultWorkflowRespectsExplicitNoDefault(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, st, "no-default-leader")
	sq, err := NewSquadService(st, events.NewBus()).Create(ctx, Squad{Name: "显式自动拆解队", LeaderID: leader})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}
	bp, _, _, err := bs.EnsureDefaultWorkflow(ctx, sq.ID)
	if err != nil || bp == nil {
		t.Fatalf("ensure default: bp=%v err=%v", bp, err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE squad SET default_workflow_id='' WHERE id=?`, sq.ID); err != nil {
		t.Fatalf("clear default: %v", err)
	}
	bp2, ver2, created2, err := bs.EnsureDefaultWorkflow(ctx, sq.ID)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if bp2 != nil || ver2 != nil || created2 {
		t.Fatalf("explicit no-default must be respected, got bp=%v ver=%v created=%v", bp2, ver2, created2)
	}
	fresh, err := NewSquadService(st, events.NewBus()).Get(ctx, sq.ID)
	if err != nil {
		t.Fatalf("reload squad: %v", err)
	}
	if fresh.DefaultWorkflowID != "" {
		t.Fatalf("default_workflow_id must stay empty, got %q", fresh.DefaultWorkflowID)
	}
}

// TestEnsureDefaultWorkflowRecoversFailedDraft: a create-then-publish failure
// leaves a platform draft. The retry must publish that draft instead of
// creating a duplicate name (UNIQUE(squad_id,name)).
func TestEnsureDefaultWorkflowRecoversFailedDraft(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, st, "draft-recovery-leader")
	sq, err := NewSquadService(st, events.NewBus()).Create(ctx, Squad{Name: "草稿恢复队", LeaderID: leader})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}
	name := sq.Name + " 默认工作流"
	content := strings.ReplaceAll(bpJSON("draft", "finish"), "agent:WORKER", "squad:"+sq.ID)
	draft, err := bs.CreateForSquad(ctx, sq.ID, name, "draft", content, "platform", "")
	if err != nil {
		t.Fatalf("seed draft: %v", err)
	}
	versions, err := bs.ListVersions(ctx, draft.ID)
	if err != nil || len(versions) != 1 || versions[0].Status != "draft" {
		t.Fatalf("seed draft versions: %v %+v", err, versions)
	}

	bp, ver, created, err := bs.EnsureDefaultWorkflow(ctx, sq.ID)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if bp == nil || ver == nil || ver.Status != "published" || created {
		t.Fatalf("recovery must publish the existing draft, got bp=%v ver=%v created=%v", bp, ver, created)
	}
	if bp.ID != draft.ID {
		t.Fatalf("recovered blueprint %q, want existing draft %q", bp.ID, draft.ID)
	}
	fresh, err := NewSquadService(st, events.NewBus()).Get(ctx, sq.ID)
	if err != nil {
		t.Fatalf("reload squad: %v", err)
	}
	if fresh.DefaultWorkflowID != draft.ID {
		t.Fatalf("default = %q, want %q", fresh.DefaultWorkflowID, draft.ID)
	}
}

// TestSquadDeleteRefusesPinnedDefaultWorkflow: a goal handed off from the
// squad keeps its blueprint pin (Assign only changes assignee columns). The
// pristine-default cleanup must still refuse instead of orphaning the pin.
func TestSquadDeleteRefusesPinnedDefaultWorkflow(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, st, "pinned-default-leader")
	nextAgent := seedAgent(t, st, "pinned-default-agent")
	squadSvc := NewSquadService(st, events.NewBus())
	sq, err := squadSvc.Create(ctx, Squad{Name: "被钉默认队", LeaderID: leader})
	if err != nil {
		t.Fatalf("seed squad: %v", err)
	}
	if _, _, _, err := bs.EnsureDefaultWorkflow(ctx, sq.ID); err != nil {
		t.Fatalf("ensure default: %v", err)
	}
	dom := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{
		Title: "handoff keeps pin", ProjectID: dom,
		AssigneeType: "squad", AssigneeID: sq.ID, Status: "backlog",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if g.BlueprintVersionID == "" {
		t.Fatal("squad task must pin the default workflow")
	}
	if _, err := gs.Assign(ctx, g.ID, "agent", nextAgent, "handoff", "human", ""); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	err = squadSvc.Delete(ctx, sq.ID)
	if err == nil {
		t.Fatal("delete must be refused while a non-terminal goal pins the default workflow")
	}
	if !strings.Contains(err.Error(), "non-terminal goal") {
		t.Fatalf("delete error = %v, want pin guard", err)
	}
}

// TestSquadDeleteRollsBackAndGuardsDefaultWorkflowReferences covers the three
// reference guards added to the pristine-default cleanup, and proves the
// transaction rolls back when a LATER guard (the connection check) refuses.
func TestSquadDeleteRollsBackAndGuardsDefaultWorkflowReferences(t *testing.T) {
	count := func(st *store.Store, q string, args ...any) int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatalf("count %q: %v", q, err)
		}
		return n
	}
	setup := func(t *testing.T, name string) (*SquadService, *Squad, *Blueprint, *BlueprintVersion, string, *store.Store) {
		t.Helper()
		_, _, bs, st := bpCluster(t)
		leader := seedAgent(t, st, name+"-leader")
		squadSvc := NewSquadService(st, events.NewBus())
		sq, err := squadSvc.Create(context.Background(), Squad{Name: name, LeaderID: leader})
		if err != nil {
			t.Fatalf("seed squad: %v", err)
		}
		bp, ver, _, err := bs.EnsureDefaultWorkflow(context.Background(), sq.ID)
		if err != nil || bp == nil || ver == nil {
			t.Fatalf("ensure default: bp=%v ver=%v err=%v", bp, ver, err)
		}
		return squadSvc, sq, bp, ver, seedDomain(t, st), st
	}
	assertIntact := func(t *testing.T, st *store.Store, sq *Squad, bp *Blueprint, ver *BlueprintVersion) {
		t.Helper()
		if n := count(st, `SELECT COUNT(*) FROM squad WHERE id=?`, sq.ID); n != 1 {
			t.Fatalf("squad row count = %d, want 1 (delete must roll back)", n)
		}
		if n := count(st, `SELECT COUNT(*) FROM blueprint WHERE id=?`, bp.ID); n != 1 {
			t.Fatalf("blueprint row count = %d, want 1 (delete must roll back)", n)
		}
		if n := count(st, `SELECT COUNT(*) FROM blueprint_version WHERE id=?`, ver.ID); n != 1 {
			t.Fatalf("blueprint_version row count = %d, want 1 (delete must roll back)", n)
		}
	}

	t.Run("refused delete keeps squad, blueprint and version", func(t *testing.T) {
		squadSvc, sq, bp, ver, dom, st := setup(t, "回滚队")
		g, err := NewGoalService(st, events.NewBus()).Create(context.Background(), Goal{
			Title: "pin", ProjectID: dom, AssigneeType: "squad", AssigneeID: sq.ID, Status: "backlog",
		})
		if err != nil {
			t.Fatalf("create goal: %v", err)
		}
		if g.BlueprintVersionID == "" {
			t.Fatal("goal must pin default workflow")
		}
		if err := squadSvc.Delete(context.Background(), sq.ID); err == nil {
			t.Fatal("delete must be refused")
		}
		assertIntact(t, st, sq, bp, ver)
	})

	t.Run("enabled/disabled schedule pin blocks", func(t *testing.T) {
		squadSvc, sq, bp, ver, dom, st := setup(t, "排程钉队")
		worker := seedAgent(t, st, "排程执行者")
		if _, err := st.DB().Exec(
			`INSERT INTO schedule (id,name,title_template,assignee_type,assignee_id,project_id,cron_expression,blueprint_version_id,enabled,created_at)
			 VALUES ('sch-1','s','t','agent',?,?, '0 9 * * *', ?,0,'t')`, worker, dom, ver.ID); err != nil {
			t.Fatalf("insert schedule: %v", err)
		}
		if err := squadSvc.Delete(context.Background(), sq.ID); err == nil {
			t.Fatal("delete must be refused by schedule pin")
		}
		assertIntact(t, st, sq, bp, ver)
	})

	t.Run("eval suite reference blocks", func(t *testing.T) {
		squadSvc, sq, bp, ver, dom, st := setup(t, "评测钉队")
		if _, err := st.DB().Exec(
			`INSERT INTO eval_suite (id,project_id,squad_id,blueprint_id,blueprint_version_id,version,created_at)
			 VALUES ('suite-1',?,?,?,?,1,'t')`, dom, sq.ID, bp.ID, ver.ID); err != nil {
			t.Fatalf("insert suite: %v", err)
		}
		if err := squadSvc.Delete(context.Background(), sq.ID); err == nil {
			t.Fatal("delete must be refused by eval suite")
		}
		assertIntact(t, st, sq, bp, ver)
	})

	t.Run("later connection guard rolls default cleanup back", func(t *testing.T) {
		squadSvc, sq, bp, ver, dom, st := setup(t, "回滚连接队")
		if _, err := st.DB().Exec(
			`INSERT INTO connection (id,squad_id,project_id,provider,repo,created_at)
			 VALUES ('conn-1',?,?, 'github','acme/repo','t')`, sq.ID, dom); err != nil {
			t.Fatalf("insert connection: %v", err)
		}
		if err := squadSvc.Delete(context.Background(), sq.ID); err == nil {
			t.Fatal("delete must be refused by connection guard")
		}
		assertIntact(t, st, sq, bp, ver)
	})
}

// TestValidateSpecTaskArtifacts covers the node output contract: names are
// identifiers, paths stay inside the workspace, materials/ is read-only, and
// duplicate names/paths are rejected.
func TestValidateSpecTaskArtifacts(t *testing.T) {
	task := func(arts []SpecArtifact) SpecNode {
		return SpecNode{ID: "n1", Type: "task", Title: "make",
			Task: &SpecTask{Assignee: "agent:w", Brief: "do", Artifacts: arts}}
	}
	end := SpecNode{ID: "n9", Type: "end", Title: "fin"}
	graph := func(arts []SpecArtifact) *SpecGraph {
		return &SpecGraph{Name: "artifacts", Nodes: []SpecNode{task(arts), end},
			Edges: []SpecEdge{{Source: "n1", SourceHandle: "done", Target: "n9"}}}
	}

	good := []SpecArtifact{
		{Name: "topic", Path: "outputs/topic.md", MediaType: "text/markdown", Required: true},
		{Name: "candidates", Path: "outputs/candidates.json"},
	}
	if probs := ValidateSpec(graph(good)); len(probs) != 0 {
		t.Fatalf("valid artifacts rejected: %v", probs)
	}

	bad := []SpecArtifact{
		{Name: "", Path: "outputs/a.md"},
		{Name: "root", Path: "."},
		{Name: "abs", Path: "/etc/passwd"},
		{Name: "up", Path: "../escape.md"},
		{Name: "materials", Path: "materials/case/data.md"},
		{Name: "assets", Path: "assets/topic-bank.json"},
		{Name: "dup", Path: "outputs/a.md"},
		{Name: "dup", Path: "outputs/b.md"},
		{Name: "dupPath", Path: "outputs/a.md"},
	}
	probs := strings.Join(ValidateSpec(graph(bad)), "\n")
	for _, want := range []string{"artifact[0].name is required", "must name a file", "inside the workspace", "must not write into materials/", "must not write into assets/", "duplicate artifact name", "duplicate artifact path"} {
		if !strings.Contains(probs, want) {
			t.Fatalf("missing expected problem %q in:\n%s", want, probs)
		}
	}
}

// TestGoalDomainIDTemplateAlias keeps pre-rename workflows publishable: the
// old {{goal.domain_id}} / condition goal.domain_id is a deprecated alias for
// project_id (not a silent unknown field).
func TestGoalDomainIDTemplateAlias(t *testing.T) {
	task := SpecNode{ID: "n1", Type: "task", Title: "make",
		Task: &SpecTask{Assignee: "agent:w", Brief: "project {{goal.domain_id}}"}}
	cond := SpecNode{ID: "n2", Type: "condition", Title: "check",
		Condition: &SpecCond{Cases: []SpecCase{{ID: "yes", Test: `goal.domain_id == "p1"`}}}}
	end := SpecNode{ID: "n9", Type: "end", Title: "fin"}
	g := &SpecGraph{Name: "alias", Nodes: []SpecNode{task, cond, end},
		Edges: []SpecEdge{
			{Source: "n1", SourceHandle: "done", Target: "n2"},
			{Source: "n2", SourceHandle: "yes", Target: "n9"},
			{Source: "n2", SourceHandle: "else", Target: "n9"},
		}}
	if probs := ValidateSpec(g); len(probs) != 0 {
		t.Fatalf("goal.domain_id alias rejected: %v", probs)
	}
}

// TestParseResolvedArtifactsForms accepts the JSON-string form mergeResolved
// writes and a raw array (hand-authored/legacy) without losing fields.
func TestParseResolvedArtifactsForms(t *testing.T) {
	raw := `{"assignee_spec":"agent:w","artifacts":[{"name":"a","path":"outputs/a.md","required":true}]}`
	got, err := ParseResolvedArtifacts(raw)
	if err != nil || len(got) != 1 || got[0].Name != "a" || !got[0].Required {
		t.Fatalf("raw array form: %+v %v", got, err)
	}
	encoded := `{"assignee_spec":"agent:w","artifacts":"[{\"name\":\"a\",\"path\":\"outputs/a.md\",\"required\":true}]"}`
	got, err = ParseResolvedArtifacts(encoded)
	if err != nil || len(got) != 1 || got[0].Path != "outputs/a.md" {
		t.Fatalf("string-encoded form: %+v %v", got, err)
	}
	if got, err := ParseResolvedArtifacts(`{"assignee_spec":"agent:w"}`); got != nil || err != nil {
		t.Fatalf("no artifacts key must parse to nil/nil, got %v/%v", got, err)
	}
	for _, bad := range []string{`{not json`, `null`, `{"artifacts":123}`, `{"artifacts":"not-json"}`} {
		if _, err := ParseResolvedArtifacts(bad); err == nil {
			t.Fatalf("malformed contract %q must error", bad)
		}
	}
}

// TestCompileFreezesTaskArtifacts: the per-goal ledger snapshots the artifact
// contract so a later blueprint edit cannot change what this goal's nodes owe.
func TestCompileFreezesTaskArtifacts(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	worker := seedAgent(t, st, "art-worker")
	owner := seedAgent(t, st, "art-owner")
	domID := seedDomain(t, st)
	ctx := context.Background()
	spec := `{
  "name": "artifact-bp",
  "nodes": [
    {"id":"n_make","type":"task","title":"make","task":{"assignee":"agent:` + worker + `","brief":"make the report","artifacts":[{"name":"report","path":"outputs/report.md","media_type":"text/markdown","required":true}]}},
    {"id":"n_end","type":"end","title":"fin"}
  ],
  "edges": [{"source":"n_make","source_handle":"done","target":"n_end"}]
}`
	v := seedPublishedContent(t, bs, "artifact-bp", spec)
	g, err := gs.Create(ctx, Goal{Title: "art goal", ProjectID: domID,
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog", BlueprintVersionID: v.ID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if _, err := gs.Activate(ctx, g.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	arts, err := ParseResolvedArtifacts(resolvedConfigOf(t, st, g.ID, "n_make"))
	if err != nil {
		t.Fatalf("parse frozen artifacts: %v", err)
	}
	if len(arts) != 1 || arts[0].Name != "report" || !arts[0].Required || arts[0].Path != "outputs/report.md" {
		t.Fatalf("artifact contract not frozen into resolved_config: %+v", arts)
	}
}
