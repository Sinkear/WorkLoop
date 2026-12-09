package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

func seedAnalysisGoal(t *testing.T, st *store.Store, assigneeType, assigneeID string) {
	t.Helper()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO domain (id,type,name,created_at) VALUES ('dom-rsi','scratch','rsi-agent-test',?)`, ts); err != nil {
		t.Fatalf("domain: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO runtime (id,name,status,machine_id,created_at) VALUES ('rt-rsi','rsi@local','active','',?)`, ts); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if assigneeID != "" {
		if _, err := st.DB().Exec(
			`INSERT INTO agent (id,name,runtime_id,created_at) VALUES (?,?, 'rt-rsi',?)`, assigneeID, assigneeID, ts); err != nil {
			t.Fatalf("agent: %v", err)
		}
	}
	if _, err := st.DB().Exec(
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_mode)
		 VALUES ('g-rsi','rsi agent test','dom-rsi',?,?, 'done',?,'train')`,
		assigneeType, assigneeID, ts); err != nil {
		t.Fatalf("goal: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO training_session (id,goal_id,status,started_at)
		 VALUES ('s-rsi','g-rsi','analyzing',?)`, ts); err != nil {
		t.Fatalf("session: %v", err)
	}
}

func seedAnalysisDecisionFixture(t *testing.T) (*store.Store, *events.Bus) {
	t.Helper()
	st := newTestStore(t)
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO domain (id,type,name,created_at) VALUES ('dom-rsi','scratch','rsi-agent-test',?)`, ts); err != nil {
		t.Fatalf("domain: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at,execution_mode)
		 VALUES ('g-rsi','rsi agent test','dom-rsi','agent','ag-rsi','done',?,'train')`, ts); err != nil {
		t.Fatalf("goal: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO training_session (id,goal_id,status,analysis_state,analysis_run_id,started_at)
		 VALUES ('s-rsi','g-rsi','analyzing','running','run-rsi',?)`, ts); err != nil {
		t.Fatalf("session: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO rsi_report (id,session_id,status,summary,workflow_json,created_at)
		 VALUES ('rep-rsi','s-rsi','analyzing','规则初判','{"nodes":[],"edges":[]}',?)`, ts); err != nil {
		t.Fatalf("report: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO rsi_finding (id,report_id,category,severity,confidence,title,explanation,suggestion,score,source,status,created_at)
		 VALUES ('f-rule','rep-rsi','serial_chain','warn','L2','四节点串行链','规则事实','考虑并行',0.8,'rule','open',?)`, ts); err != nil {
		t.Fatalf("finding: %v", err)
	}
	return st, events.NewBus()
}

func storeDecision(t *testing.T, st *store.Store, decision string) {
	t.Helper()
	if _, err := st.DB().Exec(
		`UPDATE training_session SET analysis_decision=? WHERE id='s-rsi'`, decision); err != nil {
		t.Fatalf("store decision: %v", err)
	}
}

func TestEnqueueAnalysisRunUsesGoalAgentAndLinksSession(t *testing.T) {
	st := newTestStore(t)
	seedAnalysisGoal(t, st, "agent", "ag-rsi")
	rs := NewRunService(st, events.NewBus())

	r, err := rs.EnqueueAnalysisRun(context.Background(), "g-rsi", "s-rsi", "analyze the frozen workflow")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if r.Role != "analysis" || r.AgentID != "ag-rsi" {
		t.Fatalf("run role/agent = %s/%s, want analysis/ag-rsi", r.Role, r.AgentID)
	}
	var prompt, runID, state string
	if err := st.DB().QueryRow(
		`SELECT r.prompt, ts.analysis_run_id, ts.analysis_state FROM run r
		   JOIN training_session ts ON ts.analysis_run_id=r.id WHERE r.id=?`, r.ID).
		Scan(&prompt, &runID, &state); err != nil {
		t.Fatalf("load linked run: %v", err)
	}
	if prompt != "analyze the frozen workflow" || runID != r.ID || state != "queued" {
		t.Fatalf("linked prompt=%q run=%q state=%q, want stored prompt + queued", prompt, runID, state)
	}
}

func TestEnqueueAnalysisRunFallsBackToSteward(t *testing.T) {
	st := newTestStore(t)
	seedAnalysisGoal(t, st, "human", "")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO agent (id,name,type,runtime_id,created_at) VALUES ('ag-steward','steward','steward','rt-rsi',?)`, ts); err != nil {
		t.Fatalf("steward: %v", err)
	}
	rs := NewRunService(st, events.NewBus())
	r, err := rs.EnqueueAnalysisRun(context.Background(), "g-rsi", "s-rsi", "analyze")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if r.AgentID != "ag-steward" {
		t.Fatalf("agent = %s, want steward fallback", r.AgentID)
	}
}

func TestAnalysisDecisionAppliesVerdictsAndSemanticFinding(t *testing.T) {
	st, bus := seedAnalysisDecisionFixture(t)
	storeDecision(t, st, `{
	  "summary": "规则把真实上下游误判成可并行",
	  "candidate_decisions": [
	    {"finding_id": "f-rule", "verdict": "reject", "reason": "两个节点共享同一份中间产物，真实数据依赖"}
	  ],
	  "new_findings": [
	    {"ref": "semantic-1", "category": "semantic_constraint", "severity": "warn",
	     "confidence": "L2", "title": "中间产物必须串行传递",
	     "explanation": "t2 读取 t1 的输出，无法并行", "suggestion": "保留依赖并补充交接约束"}
	  ],
	  "next_round_plan": "验证中间产物契约"
	}`)
	rsi := NewRSIService(st, bus)
	rc := goalRunContext{RunID: "run-rsi", GoalID: "g-rsi", AgentID: "ag-rsi", Role: "analysis", Status: "completed"}
	if err := rsi.OnAnalysisRunEnd(context.Background(), rc); err != nil {
		t.Fatalf("apply decision: %v", err)
	}

	var sessionStatus, analysisState, reportStatus, findingStatus, suggestion, narrative string
	if err := st.DB().QueryRow(
		`SELECT ts.status, ts.analysis_state, rp.status, f.status, f.suggestion, rp.narrative
		   FROM training_session ts JOIN rsi_report rp ON rp.session_id=ts.id
		   JOIN rsi_finding f ON f.report_id=rp.id AND f.id='f-rule' WHERE ts.id='s-rsi'`).
		Scan(&sessionStatus, &analysisState, &reportStatus, &findingStatus, &suggestion, &narrative); err != nil {
		t.Fatalf("load applied decision: %v", err)
	}
	if sessionStatus != "ready" || analysisState != "done" || reportStatus != "ready" {
		t.Fatalf("states = %s/%s/%s, want ready/done/ready", sessionStatus, analysisState, reportStatus)
	}
	if findingStatus != "dismissed" || !strings.Contains(suggestion, "[agent]") {
		t.Fatalf("rule verdict = %s/%q, want dismissed with agent reason", findingStatus, suggestion)
	}
	if !strings.Contains(narrative, "验证中间产物契约") {
		t.Fatalf("next_round_plan missing from narrative: %q", narrative)
	}
	var agentFindings int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM rsi_finding WHERE report_id='rep-rsi' AND source='agent'`).Scan(&agentFindings); err != nil {
		t.Fatalf("count agent findings: %v", err)
	}
	if agentFindings != 1 {
		t.Fatalf("agent findings = %d, want 1", agentFindings)
	}
	var comments int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM comment WHERE goal_id='g-rsi' AND author_type='agent' AND run_id='run-rsi'`).Scan(&comments); err != nil {
		t.Fatalf("count agent comment: %v", err)
	}
	if comments != 1 {
		t.Fatalf("agent comments = %d, want 1", comments)
	}
}

func TestAnalysisDecisionWithoutArtifactFailsSession(t *testing.T) {
	st, bus := seedAnalysisDecisionFixture(t)
	rsi := NewRSIService(st, bus)
	rc := goalRunContext{RunID: "run-rsi", GoalID: "g-rsi", AgentID: "ag-rsi", Role: "analysis", Status: "completed"}
	if err := rsi.OnAnalysisRunEnd(context.Background(), rc); err != nil {
		t.Fatalf("apply missing artifact: %v", err)
	}
	var status, state, errText string
	if err := st.DB().QueryRow(
		`SELECT status, analysis_state, error FROM training_session WHERE id='s-rsi'`).
		Scan(&status, &state, &errText); err != nil {
		t.Fatalf("load failed session: %v", err)
	}
	if status != "failed" || state != "failed" || !strings.Contains(errText, RsiDecisionFile) {
		t.Fatalf("session = %s/%s/%q, want failed/failed naming the missing artifact", status, state, errText)
	}
}

func TestBuildAnalysisPromptCarriesTheFrozenEvidence(t *testing.T) {
	st, bus := seedAnalysisDecisionFixture(t)
	rsi := NewRSIService(st, bus)
	prompt, err := rsi.buildAnalysisPrompt(context.Background(), "s-rsi", "g-rsi",
		&WorkflowGraph{Frozen: true}, []RsiFinding{{ID: "f-rule", Category: "serial_chain", Title: "四节点串行链"}})
	if err != nil {
		t.Fatalf("build prompt: %v", err)
	}
	for _, want := range []string{"rsi agent test", "f-rule", `"rule_findings"`, RsiDecisionFile, `"status": "done"`} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestAnalysisDecisionRequiresVerdictForEveryRuleFinding(t *testing.T) {
	st, bus := seedAnalysisDecisionFixture(t)
	storeDecision(t, st, `{"summary":"漏裁决","candidate_decisions":[],"new_findings":[]}`)
	rsi := NewRSIService(st, bus)
	rc := goalRunContext{RunID: "run-rsi", GoalID: "g-rsi", AgentID: "ag-rsi", Role: "analysis", Status: "completed"}
	if err := rsi.OnAnalysisRunEnd(context.Background(), rc); err != nil {
		t.Fatalf("apply incomplete decision: %v", err)
	}
	var status, state, errText string
	if err := st.DB().QueryRow(
		`SELECT status, analysis_state, error FROM training_session WHERE id='s-rsi'`).
		Scan(&status, &state, &errText); err != nil {
		t.Fatalf("load failed session: %v", err)
	}
	if status != "failed" || state != "failed" || !strings.Contains(errText, "no agent verdict") {
		t.Fatalf("session = %s/%s/%q, want failed with missing-verdict reason", status, state, errText)
	}
}

func TestDecodeAnalysisDecisionRejectsDuplicateVerdicts(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"summary": "dup",
		"candidate_decisions": []map[string]any{
			{"finding_id": "f-rule", "verdict": "accept", "reason": "a"},
			{"finding_id": "f-rule", "verdict": "reject", "reason": "b"},
		},
	})
	if _, err := decodeAnalysisDecision(string(raw)); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("decode duplicate verdicts error = %v, want duplicate rejection", err)
	}
}

func TestAnalysisProposalIsPendingAndDataFlowDeleteIsRejected(t *testing.T) {
	st, bus := seedAnalysisDecisionFixture(t)
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO runtime (id,name,status,created_at) VALUES ('rt-worker','worker@test','active',?)`, ts); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO agent (id,name,runtime_id,created_at) VALUES ('ag-worker','worker','rt-worker',?)`, ts); err != nil {
		t.Fatalf("worker agent: %v", err)
	}
	content := strings.ReplaceAll(chain4JSON(true), "agent:WORKER", "agent:ag-worker")
	if _, err := st.DB().Exec(
		`INSERT INTO blueprint (id,name,created_at) VALUES ('bp-rsi','rsi chain',?)`, ts); err != nil {
		t.Fatalf("blueprint: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO blueprint_version (id,blueprint_id,version,content,content_hash,status,created_at)
		 VALUES ('bv-rsi-0123456789abcdef','bp-rsi',1,?,?, 'published',?)`,
		content, hashContent(content), ts); err != nil {
		t.Fatalf("blueprint version: %v", err)
	}
	if _, err := st.DB().Exec(
		`UPDATE goal SET blueprint_version_id='bv-rsi-0123456789abcdef' WHERE id='g-rsi'`); err != nil {
		t.Fatalf("pin blueprint: %v", err)
	}
	storeDecision(t, st, `{
	  "summary": "接受串联发现但保留真实数据依赖",
	  "candidate_decisions": [
	    {"finding_id": "f-rule", "verdict": "accept", "reason": "链确实长，但要保留 t1→t2 的数据流"}
	  ],
	  "proposals": [
	    {"title": "调整 t2 的说明", "hypothesis": "更明确的交接说明能减少返工",
	     "expected_metric": "rework_ratio", "expected_direction": "down",
	     "finding_ref": "f-rule",
	     "patches": [
	       {"op": "update_node", "id": "t2", "node": {"id": "t2", "type": "task", "title": "step two refined",
	        "task": {"assignee": "agent:ag-worker", "brief": "build on {{node.t1.output}} directly"}}}
	     ]}
	  ]
	}`)
	rsi := NewRSIService(st, bus)
	bs := NewBlueprintService(st, bus)
	rsi.SetBlueprint(bs)
	rc := goalRunContext{RunID: "run-rsi", GoalID: "g-rsi", AgentID: "ag-rsi", Role: "analysis", Status: "completed"}
	if err := rsi.OnAnalysisRunEnd(context.Background(), rc); err != nil {
		t.Fatalf("apply decision with proposal: %v", err)
	}
	var proposals int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM blueprint_proposal
		  WHERE blueprint_id='bp-rsi' AND base_version_id='bv-rsi-0123456789abcdef' AND finding_id='f-rule'
		    AND created_by_type='agent' AND status='pending'`).Scan(&proposals); err != nil {
		t.Fatalf("count proposals: %v", err)
	}
	if proposals != 1 {
		t.Fatalf("agent proposals = %d, want 1 pending proposal linked to the finding", proposals)
	}
	// The platform boundary: t2's brief references t1's output, so deleting
	// t1 must be refused even though the agent authored the patch.
	err := rsi.validateAgentPatches(context.Background(), "bv-rsi-0123456789abcdef",
		[]BlueprintPatch{{Op: "delete_node", ID: "t1"}})
	if err == nil || !strings.Contains(err.Error(), "orphan") {
		t.Fatalf("delete referenced node error = %v, want orphan-reference rejection", err)
	}
}

func TestClaimAllowsAnalysisRunOnTerminalGoal(t *testing.T) {
	gs, rs, _, st := newTestCluster(t)
	ctx := context.Background()
	agentID := seedAgent(t, st, "analyst")
	domID := seedHootlDomain(t, st)
	g, err := gs.Create(ctx, Goal{
		Title: "terminal training goal", AssigneeType: "agent", AssigneeID: agentID,
		Status: "active", ProjectID: domID, ExecutionMode: "train", SampleRate: 1,
	})
	if err != nil {
		t.Fatalf("goal: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO training_session (id,goal_id,status,started_at) VALUES ('s-claim',?,'analyzing',?)`,
		g.ID, ts); err != nil {
		t.Fatalf("session: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE goal SET status='done' WHERE id=?`, g.ID); err != nil {
		t.Fatalf("terminal goal: %v", err)
	}
	analysis, err := rs.EnqueueAnalysisRun(ctx, g.ID, "s-claim", "analyze")
	if err != nil {
		t.Fatalf("enqueue analysis: %v", err)
	}
	// A queued owner run on a done goal must stay unclaimable; only the
	// analysis run passes the terminal-goal gate.
	if _, err := st.DB().Exec(
		`INSERT INTO run (id,goal_id,agent_id,status,role,attempt,queued_at,created_at)
		 VALUES ('run-owner-done',?,?,'queued','owner',1,?,?)`, g.ID, agentID, ts, ts); err != nil {
		t.Fatalf("owner run: %v", err)
	}
	got, err := rs.Claim(ctx, []string{agentID})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if got == nil || got.RunID != analysis.ID {
		t.Fatalf("claimed %+v, want the analysis run %s", got, analysis.ID)
	}
}

func TestReconcileStaleAnalysisFailsQueuedRunAfterTTL(t *testing.T) {
	st := newTestStore(t)
	seedAnalysisGoal(t, st, "agent", "ag-rsi")
	ts := time.Now().UTC().Add(-analysisQueueTTL - time.Minute).Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO run (id,goal_id,agent_id,status,role,attempt,queued_at,created_at)
		 VALUES ('run-stale', 'g-rsi', 'ag-rsi', 'queued', 'analysis', 1, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := st.DB().Exec(
		`UPDATE training_session SET analysis_state='queued', analysis_run_id='run-stale' WHERE id='s-rsi'`); err != nil {
		t.Fatalf("link session: %v", err)
	}
	rsi := NewRSIService(st, events.NewBus())
	n, err := rsi.ReconcileStaleAnalysis(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("reconciled = %d, want 1", n)
	}
	var runStatus, reason, sessionStatus, analysisState, errText string
	if err := st.DB().QueryRow(
		`SELECT status, cancel_reason FROM run WHERE id='run-stale'`).Scan(&runStatus, &reason); err != nil {
		t.Fatalf("load run: %v", err)
	}
	if err := st.DB().QueryRow(
		`SELECT status, analysis_state, error FROM training_session WHERE id='s-rsi'`).
		Scan(&sessionStatus, &analysisState, &errText); err != nil {
		t.Fatalf("load session: %v", err)
	}
	if runStatus != "cancelled" || reason != "analysis_queue_timeout" {
		t.Fatalf("run = %s/%s, want cancelled/analysis_queue_timeout", runStatus, reason)
	}
	if sessionStatus != "failed" || analysisState != "failed" || !strings.Contains(errText, "timed out") {
		t.Fatalf("session = %s/%s/%q, want failed/failed with timeout reason", sessionStatus, analysisState, errText)
	}
}

func TestReconcileStaleAnalysisKeepsRecentQueuedRun(t *testing.T) {
	st := newTestStore(t)
	seedAnalysisGoal(t, st, "agent", "ag-rsi")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(
		`INSERT INTO run (id,goal_id,agent_id,status,role,attempt,queued_at,created_at)
		 VALUES ('run-live', 'g-rsi', 'ag-rsi', 'queued', 'analysis', 1, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := st.DB().Exec(
		`UPDATE training_session SET analysis_state='queued', analysis_run_id='run-live' WHERE id='s-rsi'`); err != nil {
		t.Fatalf("link session: %v", err)
	}
	rsi := NewRSIService(st, events.NewBus())
	n, err := rsi.ReconcileStaleAnalysis(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 0 {
		t.Fatalf("reconciled = %d, want 0 for a live queued run", n)
	}
	var runStatus, sessionStatus, analysisState string
	if err := st.DB().QueryRow(`SELECT status FROM run WHERE id='run-live'`).Scan(&runStatus); err != nil {
		t.Fatalf("load run: %v", err)
	}
	if err := st.DB().QueryRow(
		`SELECT status, analysis_state FROM training_session WHERE id='s-rsi'`).
		Scan(&sessionStatus, &analysisState); err != nil {
		t.Fatalf("load session: %v", err)
	}
	if runStatus != "queued" || sessionStatus != "analyzing" || analysisState != "queued" {
		t.Fatalf("live queued run/session = %s/%s/%s, want queued/analyzing/queued", runStatus, sessionStatus, analysisState)
	}
}

// TestAgentProposalReleasesKeyAfterPublishedApproval is the agent-path
// regression for Issue #9: the agent proposal guard must share MR 5's
// liveClaimedKeys release predicate, so an approved proposal whose applied
// draft has been published no longer owns the node/edge keys. Before the
// alignment, rsi_agent.go had its own proposalKeyOwner SQL that ignored
// published drafts and refused such proposals forever.
func TestAgentProposalReleasesKeyAfterPublishedApproval(t *testing.T) {
	ctx := context.Background()
	_, _, bs, rsi, st, goalID, _, _, _ := translateFixture(t, plainTaskEndJSON)
	sg := sgOf(t, st, goalID)
	g := graphFor(t, st, goalID, []string{"t1"}, map[string]int64{"t1": 30000})
	g.Nodes[0].Attempt = 3
	g.Nodes = append(g.Nodes, WorkflowNode{Key: "v:t1", Kind: "verify", SubGoalID: sg["t1"], Reworks: 2, Attempt: 3})
	sessionID := prepReviewSession(t, st, rsi, goalID, g)
	findingID := insertFinding(t, st, sessionID, "retry_amplification")

	first, err := rsi.DraftProposalFromFinding(ctx, findingID)
	if err != nil {
		t.Fatalf("draft first proposal: %v", err)
	}
	_, draft, err := bs.ApproveProposal(ctx, first.ID, "human", "tester")
	if err != nil {
		t.Fatalf("approve first proposal: %v", err)
	}
	if draft == nil || draft.Status != "draft" {
		t.Fatalf("approve must open an unpublished draft, got %+v", draft)
	}

	proposal := analysisAgentProposal{
		Title:      "agent retry iteration",
		Hypothesis: "the agent iterates on the same node after human review",
		FindingRef: "f",
		Patches:    first.Patches,
	}
	refs := map[string]string{"f": findingID}

	// Approved + draft unpublished still owns the keys.
	ok, reason, err := rsi.createAgentProposal(ctx, goalID, "rep-agent", "ag-agent", proposal, refs)
	if err != nil {
		t.Fatalf("agent proposal before publish: %v", err)
	}
	if ok {
		t.Fatalf("agent proposal must be refused while %s is approved and unpublished", first.ID)
	}
	if !strings.Contains(reason, first.ID) {
		t.Fatalf("refusal should name the owning proposal %s, got %q", first.ID, reason)
	}

	// Publishing the applied draft releases the keys; the agent may iterate.
	if _, err := bs.Publish(ctx, draft.ID, "publish approved draft"); err != nil {
		t.Fatalf("publish applied draft: %v", err)
	}
	proposal.Title = "agent retry after publish"
	ok, reason, err = rsi.createAgentProposal(ctx, goalID, "rep-agent", "ag-agent", proposal, refs)
	if err != nil || !ok {
		t.Fatalf("agent proposal after publish = ok:%v reason:%q err:%v", ok, reason, err)
	}
}
