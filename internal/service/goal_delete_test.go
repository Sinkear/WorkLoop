package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestGoalDeleteCleansFullDependents reproduces the FK-787 defect: deleting a
// goal that carries owner/subgoal runs, comments, mention_intent rows, workflow
// edges and a training session must remove every dependent row in the same
// transaction and leave no residue behind.
func TestGoalDeleteCleansFullDependents(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()

	agentID := seedAgent(t, st, "worker")
	g, err := gs.Create(ctx, Goal{
		Title: "delete me", Description: "full dependency set",
		AssigneeType: "agent", AssigneeID: agentID, Status: "active",
		ProjectID: seedDomain(t, st),
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}

	// Owner/sub-goal run records (two attempts each, as in the reported goal).
	for _, role := range []string{"owner", "subgoal"} {
		for attempt := 1; attempt <= 2; attempt++ {
			mustExec(t, st,
				`INSERT INTO run (id,goal_id,agent_id,run_kind,status,role,attempt,queued_at,created_at)
				 VALUES (?,?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("%s-%s-%d", role, g.ID, attempt), g.ID, agentID,
				"worker", "failed", role, attempt, now(), now())
		}
	}

	// A comment plus the mention_intent that pins it (mention_intent.goal_id and
	// mention_intent.comment_id are both FKs, so it must be deleted first).
	commentID := "comment-" + g.ID
	mustExec(t, st,
		`INSERT INTO comment (id,goal_id,author_type,content,created_at) VALUES (?,?,?,?,?)`,
		commentID, g.ID, "human", "please handle", now())
	mustExec(t, st,
		`INSERT INTO mention_intent (id,goal_id,agent_id,comment_id,status,created_at)
		 VALUES (?,?,?,?,?,?)`,
		"mi-"+g.ID, g.ID, agentID, commentID, "pending", now())

	// Orchestration graph edge and RSI training session both FK goal(id).
	mustExec(t, st,
		`INSERT INTO workflow_edge (id,goal_id,from_node,to_node,kind,source,confidence,created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		"we-"+g.ID, g.ID, "goal", "run:"+g.ID, "created", "explicit", "L1", now())
	mustExec(t, st,
		`INSERT INTO training_session (id,goal_id,started_at) VALUES (?,?,?)`,
		"ts-"+g.ID, g.ID, now())

	if err := gs.Delete(ctx, g.ID); err != nil {
		t.Fatalf("delete goal with full dependents: %v", err)
	}

	for _, q := range []struct {
		table string
		where string
	}{
		{"goal", "id=?"},
		{"run", "goal_id=?"},
		{"comment", "goal_id=?"},
		{"mention_intent", "goal_id=?"},
		{"workflow_edge", "goal_id=?"},
		{"training_session", "goal_id=?"},
	} {
		var n int
		if err := st.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM `+q.table+` WHERE `+q.where, g.ID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", q.table, err)
		}
		if n != 0 {
			t.Errorf("%s left %d row(s) after goal delete", q.table, n)
		}
	}
}

// TestGoalDeleteErrorNamesBlockingStatement: when a statement fails, the error
// must name the failed statement and the goal id so operators can locate the
// blocking dependency instead of seeing a bare FK error. A blocker table with an
// un-cascaded FK to goal(id) forces the final DELETE FROM goal to fail.
func TestGoalDeleteErrorNamesBlockingStatement(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()

	agentID := seedAgent(t, st, "worker")
	g, err := gs.Create(ctx, Goal{
		Title: "blocked", AssigneeType: "agent", AssigneeID: agentID,
		Status: "active", ProjectID: seedDomain(t, st),
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	mustExec(t, st,
		`CREATE TABLE goal_delete_blocker (id TEXT PRIMARY KEY, goal_id TEXT NOT NULL REFERENCES goal(id))`)
	mustExec(t, st,
		`INSERT INTO goal_delete_blocker (id,goal_id) VALUES (?,?)`, "block-"+g.ID, g.ID)

	err = gs.Delete(ctx, g.ID)
	if err == nil {
		t.Fatal("expected delete to fail while a blocker FK references the goal")
	}
	msg := err.Error()
	if !strings.Contains(msg, "DELETE FROM goal") {
		t.Errorf("error does not name the failed statement: %q", msg)
	}
	if !strings.Contains(msg, g.ID) {
		t.Errorf("error does not carry the goal id: %q", msg)
	}
	if !strings.Contains(msg, "goal_delete_blocker") {
		t.Errorf("error does not surface the blocking table: %q", msg)
	}
}
