package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

// TestHandoffPromptInjectsSnapshotAndFeedDigest: the successor owner's prompt
// carries the previous owner identity/run, a bounded digest of its latest
// feed comment (with the pull anchor), and the repo-relative worktree
// snapshot — while NEVER carrying result_summary or the retired
// "Previous owner's last report" label (决策 4-4 revised).
func TestHandoffPromptInjectsSnapshotAndFeedDigest(t *testing.T) {
	t.Parallel()
	d, st, goalID, agentID := seedCtx(t)
	ctx := context.Background()
	prevAgent := seedSnapshotPrevAgent(t, st)

	snap := link.WorktreeSnapshot{
		RunID:        "run-prev-snap",
		AgentID:      prevAgent,
		Branch:       "feat-abc",
		HeadSHA:      "deadbeef",
		DirtyFiles:   []string{"M internal/daemon/daemon.go", "?? notes/todo.md"},
		ChangedFiles: []link.WorktreeChangedFile{{Path: "internal/daemon/daemon.go", Added: 12, Deleted: 3}},
		CapturedAt:   "2026-08-17T10:05:00Z",
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,run_type,status,cancel_reason,role,attempt,result_summary,worktree_snapshot,finished_at,queued_at,created_at)
		 VALUES ('run-prev-snap',?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		goalID, prevAgent, "worker", "worker", "cancelled", "handoff", "owner", 1,
		"RAW_RESULT_SUMMARY_SECRET", string(snapJSON),
		"2026-08-17T10:10:00Z", "2026-08-17T09:00:00Z", "2026-08-17T09:00:00Z"); err != nil {
		t.Fatalf("insert prev run: %v", err)
	}
	// An older report (must lose to the newest) and another agent's comment
	// (must be excluded by author) pin the "latest agent comment" query.
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at)
		 VALUES ('cmt-older',?, 'agent',?,NULL,?,?)`,
		goalID, prevAgent, "OLDER_REPORT_MARKER", "2026-08-17T09:30:00Z"); err != nil {
		t.Fatalf("insert older comment: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at)
		 VALUES ('cmt-latest',?, 'agent',?,NULL,?,?)`,
		goalID, prevAgent, "登录页改到一半，注册页还没动。\n下一步先补注册表单。", "2026-08-17T10:08:00Z"); err != nil {
		t.Fatalf("insert latest comment: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at)
		 VALUES ('cmt-other-agent',?, 'agent',?,NULL,?,?)`,
		goalID, agentID, "OTHER_AGENT_MARKER", "2026-08-17T10:09:00Z"); err != nil {
		t.Fatalf("insert other-agent comment: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO handoff_event (id,goal_id,from_type,from_id,to_type,to_id,from_run_id,to_run_id,reason,actor_type,actor_id,created_at)
		 VALUES ('he-snap',?, 'agent',?, 'agent',?, 'run-prev-snap', 'run-new', 'take over', 'human', '', ?)`,
		goalID, prevAgent, agentID, "2026-08-17T11:00:00Z"); err != nil {
		t.Fatalf("insert handoff event: %v", err)
	}

	q := &service.ClaimedRow{RunID: "run-new", GoalID: goalID, AgentID: agentID, Attempt: 1}
	prompt := d.assemblePrompt(ctx, q, promptInputs{
		runRole: "owner", goalTitle: "g", handoff: "你来接手注册页",
	})

	for _, want := range []string{
		"## Handoff snapshot (previous owner)",
		"PrevOwner", prevAgent, "run-prev-snap", "cancelled", "2026-08-17T10:10:00Z",
		"cmt-latest", "workloop goal comments --after cmt-latest",
		"登录页改到一半", "补注册表单",
		"M internal/daemon/daemon.go", "?? notes/todo.md",
		"internal/daemon/daemon.go (+12/-3)",
		"OWN workspace at a different path", "not to edit the previous owner's workspace",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("handoff prompt must carry %q, got:\n%s", want, prompt)
		}
	}
	for _, banned := range []string{
		"RAW_RESULT_SUMMARY_SECRET",
		"Previous owner's last report",
		"OLDER_REPORT_MARKER",
		"OTHER_AGENT_MARKER",
	} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("handoff prompt must NOT carry %q, got:\n%s", banned, prompt)
		}
	}
	// Repo-relative only: the snapshot must never leak an absolute path.
	if strings.Contains(prompt, "/home/") {
		t.Fatalf("handoff prompt leaked an absolute path:\n%s", prompt)
	}
}

// TestHandoffPromptNoSnapshotNoReport: an old previous owner (no captured
// snapshot, no predating report comment) yields an explicit unavailable block
// — no empty quote, no fabricated file list. from_run_id is empty here, so the
// latest-terminal-owner fallback resolves the previous owner.
func TestHandoffPromptNoSnapshotNoReport(t *testing.T) {
	t.Parallel()
	d, st, goalID, agentID := seedCtx(t)
	ctx := context.Background()
	prevAgent := seedSnapshotPrevAgent(t, st)

	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,run_type,status,cancel_reason,role,attempt,result_summary,finished_at,queued_at,created_at)
		 VALUES ('run-prev-bare',?,?,?,?,?,?,?,?,?,?,?,?)`,
		goalID, prevAgent, "worker", "worker", "cancelled", "handoff", "owner", 1,
		"RAW_RESULT_SUMMARY_MUST_NOT_APPEAR", "2026-08-17T10:10:00Z",
		"2026-08-17T09:00:00Z", "2026-08-17T09:00:00Z"); err != nil {
		t.Fatalf("insert prev run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO handoff_event (id,goal_id,from_type,from_id,to_type,to_id,from_run_id,to_run_id,reason,actor_type,actor_id,created_at)
		 VALUES ('he-bare',?, 'agent',?, 'agent',?, '', 'run-new', 'take over', 'human', '', ?)`,
		goalID, prevAgent, agentID, "2026-08-17T11:00:00Z"); err != nil {
		t.Fatalf("insert handoff event: %v", err)
	}

	q := &service.ClaimedRow{RunID: "run-new", GoalID: goalID, AgentID: agentID, Attempt: 1}
	prompt := d.assemblePrompt(ctx, q, promptInputs{
		runRole: "owner", goalTitle: "g", handoff: "接手这个任务",
	})
	for _, want := range []string{
		"## Handoff snapshot (previous owner)",
		"PrevOwner", "run-prev-bare",
		"worktree snapshot is unavailable",
		"No agent report comment from the previous owner",
		"OWN workspace at a different path",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("unavailable-snapshot prompt must carry %q, got:\n%s", want, prompt)
		}
	}
	for _, banned := range []string{
		"RAW_RESULT_SUMMARY_MUST_NOT_APPEAR",
		"Previous owner's last report",
		"Uncommitted changes left in their workspace",
		"Files they were changing",
		"Their latest report (comment",
	} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("unavailable snapshot must not fabricate %q, got:\n%s", banned, prompt)
		}
	}
}

// TestHandoffSnapshotInjectedWithoutHandoffNote is the P2-a empty-note
// regression: HTTP/RPC assign does not require handoff_note, but Assign still
// records the handoff_event and binds to_run_id to the successor. The
// successor must receive the handoff block even when the note is empty.
func TestHandoffSnapshotInjectedWithoutHandoffNote(t *testing.T) {
	t.Parallel()
	d, st, goalID, agentID := seedCtx(t)
	ctx := context.Background()
	prevAgent := seedSnapshotPrevAgent(t, st)
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,run_type,status,role,attempt,finished_at,queued_at,created_at)
		 VALUES ('run-prev-empty-note',?,?,?,?,?,?,?,?,?,?)`,
		goalID, prevAgent, "worker", "worker", "cancelled", "owner", 1,
		"2026-08-17T10:10:00Z", "2026-08-17T09:00:00Z", "2026-08-17T09:00:00Z"); err != nil {
		t.Fatalf("insert prev run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO handoff_event (id,goal_id,from_type,from_id,to_type,to_id,from_run_id,to_run_id,reason,actor_type,actor_id,created_at)
		 VALUES ('he-empty-note',?, 'agent',?, 'agent',?, 'run-prev-empty-note', 'run-empty-note', '', 'human', '', ?)`,
		goalID, prevAgent, agentID, "2026-08-17T11:00:00Z"); err != nil {
		t.Fatalf("insert handoff event: %v", err)
	}

	q := &service.ClaimedRow{RunID: "run-empty-note", GoalID: goalID, AgentID: agentID, Attempt: 1}
	prompt := d.assemblePrompt(ctx, q, promptInputs{runRole: "owner", goalTitle: "g"})
	for _, want := range []string{
		"## Handoff snapshot (previous owner)",
		"PrevOwner", "run-prev-empty-note",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("an empty note must not suppress handoff memory; want %q, got:\n%s", want, prompt)
		}
	}
}

// TestHandoffSnapshotNotInjectedForOlderHandoffEvent is the P2-a stale-event
// regression: Reopen/Relaunch write goal.handoff_note, which the prompt reads
// as in.handoff, but they do NOT insert a handoff_event. An old event bound to
// an older successor run must not be rendered as this run's previous owner.
func TestHandoffSnapshotNotInjectedForOlderHandoffEvent(t *testing.T) {
	t.Parallel()
	d, st, goalID, agentID := seedCtx(t)
	ctx := context.Background()
	prevAgent := seedSnapshotPrevAgent(t, st)
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,run_type,status,role,attempt,finished_at,queued_at,created_at)
		 VALUES ('run-prev-original',?,?,?,?,?,?,?,?,?,?)`,
		goalID, prevAgent, "worker", "worker", "cancelled", "owner", 1,
		"2026-08-17T10:10:00Z", "2026-08-17T09:00:00Z", "2026-08-17T09:00:00Z"); err != nil {
		t.Fatalf("insert prev run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO handoff_event (id,goal_id,from_type,from_id,to_type,to_id,from_run_id,to_run_id,reason,actor_type,actor_id,created_at)
		 VALUES ('he-old',?, 'agent',?, 'agent',?, 'run-prev-original', 'run-original-successor', 'take over', 'human', '', ?)`,
		goalID, prevAgent, agentID, "2026-08-17T11:00:00Z"); err != nil {
		t.Fatalf("insert handoff event: %v", err)
	}

	q := &service.ClaimedRow{RunID: "run-reopened", GoalID: goalID, AgentID: agentID, Attempt: 1}
	prompt := d.assemblePrompt(ctx, q, promptInputs{
		runRole: "owner", goalTitle: "g", handoff: "Reopened: retry the failed gate",
	})
	if strings.Contains(prompt, "## Handoff snapshot") || strings.Contains(prompt, "Previous owner:") {
		t.Fatalf("a Reopen/Relaunch run must not inherit an older handoff event's block, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Reopened: retry the failed gate") {
		t.Fatalf("the reopen note itself must still reach the wake line, got:\n%s", prompt)
	}
}

// TestHandoffSnapshotSanitizesControlCharactersInPaths is the P2-b
// regression: Git permits newlines and other control characters in file
// names. Rendering them raw would let a path forge an independent prompt
// line; every dirty/changed bullet must stay on one line and show visible
// escapes instead.
func TestHandoffSnapshotSanitizesControlCharactersInPaths(t *testing.T) {
	t.Parallel()
	d, st, goalID, agentID := seedCtx(t)
	ctx := context.Background()
	prevAgent := seedSnapshotPrevAgent(t, st)
	snap := link.WorktreeSnapshot{
		RunID:   "run-prev-control",
		AgentID: prevAgent,
		DirtyFiles: []string{
			"?? line\nbreak.txt",
			"M normal.go",
			"M tab\tname.txt",
			"M cr\rname.txt",
		},
		ChangedFiles: []link.WorktreeChangedFile{
			{Path: "dir/line\nbreak.txt", Added: 1, Deleted: 1},
			{Path: "normal.go", Added: 2, Deleted: 3},
			{Path: "esc\x1b[31mred.txt", Added: 4, Deleted: 5},
		},
		CapturedAt: "2026-08-17T10:05:00Z",
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,run_type,status,role,attempt,worktree_snapshot,finished_at,queued_at,created_at)
		 VALUES ('run-prev-control',?,?,?,?,?,?,?,?,?,?,?)`,
		goalID, prevAgent, "worker", "worker", "cancelled", "owner", 1,
		string(snapJSON), "2026-08-17T10:10:00Z", "2026-08-17T09:00:00Z", "2026-08-17T09:00:00Z"); err != nil {
		t.Fatalf("insert prev run: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO handoff_event (id,goal_id,from_type,from_id,to_type,to_id,from_run_id,to_run_id,reason,actor_type,actor_id,created_at)
		 VALUES ('he-control',?, 'agent',?, 'agent',?, 'run-prev-control', 'run-control', 'take over', 'human', '', ?)`,
		goalID, prevAgent, agentID, "2026-08-17T11:00:00Z"); err != nil {
		t.Fatalf("insert handoff event: %v", err)
	}

	q := &service.ClaimedRow{RunID: "run-control", GoalID: goalID, AgentID: agentID, Attempt: 1}
	prompt := d.assemblePrompt(ctx, q, promptInputs{
		runRole: "owner", goalTitle: "g", handoff: "take over",
	})
	for _, want := range []string{
		"## Handoff snapshot (previous owner)",
		"  - ?? line\\nbreak.txt\n",
		"  - M tab\\tname.txt\n",
		"  - M cr\\rname.txt\n",
		"  - dir/line\\nbreak.txt (+1/-1)\n",
		"  - normal.go (+2/-3)\n",
		"  - esc\\x1b[31mred.txt (+4/-5)\n",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("sanitized handoff prompt must carry %q, got:\n%s", want, prompt)
		}
	}
	// A raw newline before "break.txt" would mean the filename forged an
	// independent prompt line.
	if strings.Contains(prompt, "\nbreak.txt") {
		t.Fatalf("a path newline leaked into the prompt as a line break:\n%s", prompt)
	}
	for _, line := range strings.Split(prompt, "\n") {
		if !strings.HasPrefix(line, "  - ") {
			continue
		}
		for _, r := range line {
			if r < 0x20 || r == 0x7f {
				t.Fatalf("handoff bullet contains a raw control character %U: %q", r, line)
			}
		}
	}
}

// TestIngestRunFinishedRecordsSnapshotOnHandoffCutRun mirrors the session
// pointer regression: onGoalAssigned may already have stamped the run
// 'cancelled' (+ handoff) in the claim→register window, but the snapshot from
// the still-running executor's terminal report must still be persisted.
func TestIngestRunFinishedRecordsSnapshotOnHandoffCutRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	bus := events.NewBus()
	runSvc := service.NewRunService(st, bus)
	d := &Daemon{st: st, bus: bus, runSvc: runSvc, ctx: context.Background()}

	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO runtime (id,name,machine_id,created_at) VALUES ('rt-snap','rt-snap','m1','')`); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,runtime_id,created_at) VALUES ('agent-snap','agent-snap','rt-snap','')`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,status,token,cancel_reason,machine_id,queued_at,created_at)
		 VALUES ('run-cut-snap','goal-snap','agent-snap','worker','cancelled','tok-snap','handoff','m1',?,?)`,
		nowStr(), nowStr()); err != nil {
		t.Fatalf("insert pre-stamped run: %v", err)
	}
	snapshot := `{"run_id":"run-cut-snap","agent_id":"agent-snap","branch":"feat-x","head_sha":"abc","dirty_files":["M a.go"],"changed_files":[{"path":"a.go","added":2,"deleted":1}],"truncated":false,"error":"","captured_at":"2026-08-17T10:00:00Z"}`
	if rerr := d.IngestRunFinished(ctx, "m1", link.RunFinishedParams{
		RunID: "run-cut-snap", Status: "cancelled", Token: "tok-snap",
		WorktreeSnapshot: snapshot,
	}); rerr != nil {
		t.Fatalf("IngestRunFinished: %v", rerr)
	}
	var stored string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT worktree_snapshot FROM run WHERE id='run-cut-snap'`).Scan(&stored); err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if stored != snapshot {
		t.Fatalf("handoff-cut run's snapshot was not recorded:\n got %q\nwant %q", stored, snapshot)
	}
}

func seedSnapshotPrevAgent(t *testing.T, st *store.Store) string {
	t.Helper()
	ctx := context.Background()
	var rtID string
	if err := st.DB().QueryRowContext(ctx, `SELECT id FROM runtime LIMIT 1`).Scan(&rtID); err != nil {
		t.Fatalf("load runtime: %v", err)
	}
	prev, err := service.NewAgentService(st, events.NewBus()).Create(ctx, service.Agent{Name: "PrevOwner", RuntimeID: rtID})
	if err != nil {
		t.Fatalf("seed prev owner: %v", err)
	}
	return prev.ID
}
