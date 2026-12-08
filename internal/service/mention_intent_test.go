package service

import (
	"context"
	"testing"
)

// TestMentionIntentDeliveredOnFinish: a mention parked behind a live run must
// become a follow-up run when that run finishes — the instruction is not lost
// and no second turn starts while the first is live (issue #44).
func TestMentionIntentDeliveredOnFinish(t *testing.T) {
	gs, rs, cs, st := newTestCluster(t)
	ctx := context.Background()
	agentA := seedExecutorAgent(t, st, "A", 1)
	domID := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{Title: "intent", AssigneeType: "agent", AssigneeID: agentA, Status: "active", ProjectID: domID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	owner := enqueueFirst(t, rs, g)
	if c, err := rs.Claim(ctx, []string{agentA}); err != nil || c == nil || c.RunID != owner.ID {
		t.Fatalf("claim owner: c=%+v err=%v", c, err)
	}

	content := "[@A](mention://agent/" + agentA + ") also check the edge case"
	created, err := cs.Create(ctx, Comment{GoalID: g.ID, AuthorType: "human", AuthorID: "h1", Content: content})
	if err != nil {
		t.Fatalf("create mentioning comment: %v", err)
	}

	// While the owner runs: exactly one run and one PENDING intent.
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM run WHERE goal_id=? AND agent_id=?`, g.ID, agentA).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("intent must not start a second turn, got %d runs", n)
	}
	var intentStatus, intentRunID string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT status, run_id FROM mention_intent WHERE comment_id=? AND agent_id=?`,
		created.ID, agentA).Scan(&intentStatus, &intentRunID); err != nil {
		t.Fatalf("parked intent row: %v", err)
	}
	if intentStatus != "pending" || intentRunID != "" {
		t.Fatalf("intent = (%q,%q), want (pending,'')", intentStatus, intentRunID)
	}

	// The live run finishes → one follow-up consult run carries the comment.
	if err := rs.Finish(ctx, owner.ID, "completed", "owner done"); err != nil {
		t.Fatalf("finish owner: %v", err)
	}
	var followID, triggerID, role, followStatus string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id, trigger_comment_id, role, status FROM run
		  WHERE goal_id=? AND agent_id=? AND id<>? ORDER BY queued_at DESC LIMIT 1`,
		g.ID, agentA, owner.ID).Scan(&followID, &triggerID, &role, &followStatus); err != nil {
		t.Fatalf("follow-up run not created: %v", err)
	}
	if triggerID != created.ID {
		t.Errorf("follow-up trigger = %q, want the parked comment %q", triggerID, created.ID)
	}
	if role != "consult" {
		t.Errorf("follow-up role = %q, want consult", role)
	}
	if followStatus != "queued" {
		t.Errorf("follow-up status = %q, want queued", followStatus)
	}
	if err := st.DB().QueryRowContext(ctx,
		`SELECT status, run_id FROM mention_intent WHERE comment_id=? AND agent_id=?`,
		created.ID, agentA).Scan(&intentStatus, &intentRunID); err != nil {
		t.Fatalf("delivered intent row: %v", err)
	}
	if intentStatus != "delivered" || intentRunID != followID {
		t.Fatalf("intent after finish = (%q,%q), want (delivered,%q)", intentStatus, intentRunID, followID)
	}
}

// TestMentionIntentsBatchIntoOneFollowUp: two parked asks are delivered by ONE
// follow-up run — the oldest is the trigger, the other rides the prompt as a
// supplementary instruction (no run per comment, no lost comment).
func TestMentionIntentsBatchIntoOneFollowUp(t *testing.T) {
	gs, rs, cs, st := newTestCluster(t)
	ctx := context.Background()
	agentA := seedExecutorAgent(t, st, "A", 1)
	domID := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{Title: "intent-batch", AssigneeType: "agent", AssigneeID: agentA, Status: "active", ProjectID: domID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	owner := enqueueFirst(t, rs, g)
	if c, err := rs.Claim(ctx, []string{agentA}); err != nil || c == nil || c.RunID != owner.ID {
		t.Fatalf("claim owner: c=%+v err=%v", c, err)
	}
	first, err := cs.Create(ctx, Comment{GoalID: g.ID, AuthorType: "human", AuthorID: "h1",
		Content: "[@A](mention://agent/" + agentA + ") first ask"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := cs.Create(ctx, Comment{GoalID: g.ID, AuthorType: "human", AuthorID: "h1",
		Content: "[@A](mention://agent/" + agentA + ") second ask"})
	if err != nil {
		t.Fatal(err)
	}

	if err := rs.Finish(ctx, owner.ID, "completed", "owner done"); err != nil {
		t.Fatalf("finish owner: %v", err)
	}
	var followID string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id FROM run WHERE goal_id=? AND agent_id=? AND id<>?`, g.ID, agentA, owner.ID).
		Scan(&followID); err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
	more, err := rs.SupplementalMentionContents(ctx, followID, first.ID)
	if err != nil {
		t.Fatalf("supplemental contents: %v", err)
	}
	if len(more) != 1 || more[0] != second.Content {
		t.Fatalf("supplemental = %v, want the second ask %q", more, second.Content)
	}
	var delivered int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mention_intent WHERE status='delivered' AND run_id=?`, followID).Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if delivered != 2 {
		t.Errorf("delivered intents = %d, want 2", delivered)
	}
}

// TestMentionIntentDroppedOnTerminalGoal: parked asks cannot run on a terminal
// goal; delivery marks them dropped (the comment stays in the feed) instead of
// queueing a run that would never claim.
func TestMentionIntentDroppedOnTerminalGoal(t *testing.T) {
	gs, rs, cs, st := newTestCluster(t)
	ctx := context.Background()
	agentA := seedExecutorAgent(t, st, "A", 1)
	domID := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{Title: "intent-terminal", AssigneeType: "agent", AssigneeID: agentA, Status: "active", ProjectID: domID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	owner := enqueueFirst(t, rs, g)
	if c, err := rs.Claim(ctx, []string{agentA}); err != nil || c == nil || c.RunID != owner.ID {
		t.Fatalf("claim owner: c=%+v err=%v", c, err)
	}
	created, err := cs.Create(ctx, Comment{GoalID: g.ID, AuthorType: "human", AuthorID: "h1",
		Content: "[@A](mention://agent/" + agentA + ") late ask"})
	if err != nil {
		t.Fatal(err)
	}
	// The goal settles terminal while the intent waits (a direct transition —
	// the run is already decided elsewhere).
	if _, err := st.DB().ExecContext(ctx, `UPDATE goal SET status='done' WHERE id=?`, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run SET status='completed', finished_at=? WHERE id=?`, now(), owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := rs.DeliverMentionIntents(ctx, g.ID, agentA); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	var status string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT status FROM mention_intent WHERE comment_id=? AND agent_id=?`, created.ID, agentA).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "dropped" {
		t.Errorf("intent status = %q, want dropped", status)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM run WHERE goal_id=? AND agent_id=?`, g.ID, agentA).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("terminal goal must not enqueue a follow-up run, got %d runs", n)
	}
}

// TestMentionIntentDeliversWhenLiveRunAlreadyGone (insert-vs-finish race): the
// parked insert may happen after the live run already finished, so delivery is
// attempted immediately — no later Finish will come back for the intent.
func TestMentionIntentDeliversWhenLiveRunAlreadyGone(t *testing.T) {
	gs, rs, cs, st := newTestCluster(t)
	ctx := context.Background()
	agentA := seedExecutorAgent(t, st, "A", 1)
	domID := seedDomain(t, st)
	g, err := gs.Create(ctx, Goal{Title: "intent-race", AssigneeType: "agent", AssigneeID: agentA, Status: "active", ProjectID: domID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	owner := enqueueFirst(t, rs, g)
	if c, err := rs.Claim(ctx, []string{agentA}); err != nil || c == nil || c.RunID != owner.ID {
		t.Fatalf("claim owner: c=%+v err=%v", c, err)
	}
	// The run ends through a path that BYPASSES Finish (terminal status stamp),
	// so only the immediate delivery attempt can save the ask.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run SET status='cancelled', cancel_reason='goal_terminal', finished_at=? WHERE id=?`, now(), owner.ID); err != nil {
		t.Fatal(err)
	}
	// A plain comment (no mention, so no dispatch) whose intent is parked
	// manually: the insert lands after the run already went terminal.
	com, err := cs.Create(ctx, Comment{GoalID: g.ID, AuthorType: "human", AuthorID: "h1",
		Content: "race ask that arrived after the run ended"})
	if err != nil {
		t.Fatalf("create comment: %v", err)
	}
	if err := rs.QueueMentionIntent(ctx, g.ID, agentA, com.ID, owner.ID, "human", "h1"); err != nil {
		t.Fatalf("queue intent: %v", err)
	}
	var status string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT status FROM mention_intent WHERE comment_id=?`, com.ID).Scan(&status); err != nil {
		t.Fatalf("intent row: %v", err)
	}
	if status != "delivered" {
		t.Fatalf("intent status = %q, want delivered (race closed by immediate delivery)", status)
	}
	var followID string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id FROM run WHERE goal_id=? AND agent_id=? AND id<>?`, g.ID, agentA, owner.ID).
		Scan(&followID); err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
}
