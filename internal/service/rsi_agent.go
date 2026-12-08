package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/logging"
)

// RsiDecisionFile is the single artifact an analysis run writes. The daemon
// reads it from the run.finished artifact upload; a run that exits without it
// is FAILED, not silently degraded to a rules-only "ready".
const RsiDecisionFile = "workloop-rsi-decision.json"

const (
	maxAnalysisDecisionBytes = 512 * 1024
	maxAgentFindings         = 20
	maxAgentProposals        = 5
	maxAgentPatches          = 50
	analysisQueueTTL         = 30 * time.Minute
)

var ErrNoAnalysisAgent = errors.New("no analysis agent available for this training goal")

// analysisDecision is the structured verdict an analysis run writes to
// RsiDecisionFile. Rules provide candidates and facts; the agent decides
// adoption and may add semantic findings/proposals of its own.
type analysisDecision struct {
	Summary            string                     `json:"summary"`
	Confidence         string                     `json:"confidence,omitempty"`
	CandidateDecisions []analysisCandidateVerdict `json:"candidate_decisions"`
	NewFindings        []analysisNewFinding       `json:"new_findings"`
	Proposals          []analysisAgentProposal    `json:"proposals"`
	NextRoundPlan      string                     `json:"next_round_plan,omitempty"`
}

type analysisCandidateVerdict struct {
	FindingID string   `json:"finding_id"`
	Verdict   string   `json:"verdict"` // accept|reject|merge
	Reason    string   `json:"reason"`
	Evidence  []string `json:"evidence,omitempty"`
}

type analysisNewFinding struct {
	Ref         string   `json:"ref,omitempty"`
	Category    string   `json:"category"`
	Severity    string   `json:"severity"`
	Confidence  string   `json:"confidence"`
	Title       string   `json:"title"`
	Explanation string   `json:"explanation"`
	Suggestion  string   `json:"suggestion"`
	Evidence    []string `json:"evidence,omitempty"`
}

type analysisAgentProposal struct {
	Title             string           `json:"title"`
	Hypothesis        string           `json:"hypothesis"`
	ExpectedMetric    string           `json:"expected_metric"`
	ExpectedDirection string           `json:"expected_direction"`
	FindingRef        string           `json:"finding_ref,omitempty"`
	Patches           []BlueprintPatch `json:"patches"`
}

type analysisEvidence struct {
	Goal           map[string]any   `json:"goal"`
	Session        map[string]any   `json:"session"`
	Workflow       *WorkflowGraph   `json:"workflow"`
	RuleFindings   []RsiFinding     `json:"rule_findings"`
	BlueprintSpec  json.RawMessage  `json:"blueprint_spec,omitempty"`
	SubGoals       []map[string]any `json:"sub_goals,omitempty"`
	Runs           []map[string]any `json:"runs,omitempty"`
	Comments       []map[string]any `json:"comments,omitempty"`
	PriorDecisions []string         `json:"prior_decisions,omitempty"`
}

// EnqueueAnalysisRun is the only way an RSI session gets an analysis attempt.
// It resolves the analyst, enqueues a read-only role=analysis run, stores the
// prompt on the run, and links the session in the SAME transaction.
func (s *RunService) EnqueueAnalysisRun(ctx context.Context, goalID, sessionID, prompt string) (*Run, error) {
	if goalID == "" || sessionID == "" {
		return nil, NewFieldRequiredError("goal_id/session_id")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, NewValidationError("analysis prompt is empty")
	}
	agentID, err := s.analysisAgentForGoal(ctx, goalID)
	if err != nil {
		return nil, err
	}
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, ev, err := s.enqueueTx(ctx, tx, goalID, agentID, 1, false, "", "", "", "", "analysis")
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE run SET prompt=? WHERE id=?`, prompt, r.ID); err != nil {
		return nil, fmt.Errorf("store analysis prompt: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE training_session SET analysis_run_id=?, analysis_state='queued'
		  WHERE id=? AND goal_id=?`,
		r.ID, sessionID, goalID)
	if err != nil {
		return nil, fmt.Errorf("link analysis run: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("training session %s does not belong to goal %s (or is missing)", sessionID, goalID)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if ev != nil {
		s.bus.Publish(ctx, *ev)
	}
	logging.Infof("rsi: analysis run %s queued for session %s (agent %s)", r.ID, sessionID, agentID)
	return r, nil
}

// analysisAgentForGoal prefers the goal's own executable assignee (agent or
// squad leader) and falls back to the system steward. That fallback is what
// makes "every triggered training analysis has an agent" possible for human
// goals and squads without a leader.
func (s *RunService) analysisAgentForGoal(ctx context.Context, goalID string) (string, error) {
	var assigneeType, assigneeID string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(assignee_type,''), COALESCE(assignee_id,'') FROM goal WHERE id=?`,
		goalID).Scan(&assigneeType, &assigneeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", NewValidationError("goal not found")
		}
		return "", err
	}
	agentExists := func(id string) bool {
		if id == "" {
			return false
		}
		var n int
		return s.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM agent WHERE id=?`, id).Scan(&n) == nil && n > 0
	}
	switch assigneeType {
	case "agent":
		if agentExists(assigneeID) {
			return assigneeID, nil
		}
	case "squad":
		var leader string
		if err := s.st.DB().QueryRowContext(ctx,
			`SELECT COALESCE(leader_id,'') FROM squad WHERE id=?`, assigneeID).Scan(&leader); err == nil && agentExists(leader) {
			return leader, nil
		}
	}
	var steward string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT id FROM agent WHERE type='steward' LIMIT 1`).Scan(&steward); err == nil && agentExists(steward) {
		return steward, nil
	}
	return "", ErrNoAnalysisAgent
}

// MarkAnalysisRunning is called at claim time so the UI can tell "queued for
// the analyst" from "the analyst is working".
func (s *RSIService) MarkAnalysisRunning(ctx context.Context, runID string) {
	_, _ = s.st.DB().ExecContext(ctx,
		`UPDATE training_session SET analysis_state='running', analysis_decision=''
		  WHERE analysis_run_id=? AND analysis_state IN ('queued','running')`, runID)
}

// RecordAnalysisDecision stores the artifact BEFORE Finish, so the reconcile
// triggered by the run's terminal state always sees the decision. Validation
// is decodeAnalysisDecision's job (it tolerates fenced/annotated JSON and
// rejects malformed bytes as an explicit analysis failure).
func (s *RSIService) RecordAnalysisDecision(ctx context.Context, runID, payload string) error {
	if len(payload) == 0 || len(payload) > maxAnalysisDecisionBytes {
		return fmt.Errorf("analysis decision size %d is outside (0,%d]", len(payload), maxAnalysisDecisionBytes)
	}
	// This single conditional UPDATE is idempotent, so a transient SQLITE_BUSY
	// must not turn a completed agent analysis into a permanent failure.
	return withBusyRetry(func() error { return s.recordAnalysisDecisionOnce(ctx, runID, payload) })
}

func (s *RSIService) recordAnalysisDecisionOnce(ctx context.Context, runID, payload string) error {
	res, err := s.st.DB().ExecContext(ctx,
		`UPDATE training_session SET analysis_decision=?
		  WHERE analysis_run_id=? AND analysis_state IN ('queued','running')`,
		payload, runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("analysis run %s is not linked to a live session", runID)
	}
	return nil
}

func (s *RSIService) enqueueAnalysisAgent(ctx context.Context, sessionID, goalID string, graph *WorkflowGraph, findings []RsiFinding) error {
	if s.runSvc == nil {
		return errors.New("run service not wired")
	}
	prompt, err := s.buildAnalysisPrompt(ctx, sessionID, goalID, graph, findings)
	if err != nil {
		return err
	}
	_, err = s.runSvc.EnqueueAnalysisRun(ctx, goalID, sessionID, prompt)
	return err
}

func (s *RSIService) buildAnalysisPrompt(ctx context.Context, sessionID, goalID string, graph *WorkflowGraph, findings []RsiFinding) (string, error) {
	ev, err := s.buildAnalysisEvidence(ctx, sessionID, goalID, graph, findings)
	if err != nil {
		return "", err
	}
	body, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal analysis evidence: %w", err)
	}
	return fmt.Sprintf(`You are the RSI analysis agent for a terminal training goal.

Your authority:
- Rules produced FACTS and CANDIDATE findings. They are not decisions.
- You must decide every rule finding: accept, reject, or merge.
- You may add semantic findings the rules cannot see (real upstream/downstream
  dependencies, handoff quality, granularity, missing constraints, verification
  placement, human gates that must remain).
- You may author at most %d proposals. A patch that breaks a real data flow is
  rejected by the platform even if you accept it.

Hard constraints:
- Do NOT modify validators, permissions, budgets, or platform parameters.
- Do NOT publish or approve a blueprint version. Proposals stay pending.
- Do NOT treat a declared dependency as removable without semantic evidence.
- If a serial chain is genuinely upstream/downstream, reject the fork candidate
  and record the real dependency as a finding/constraint.
- prior_decisions is historical context only. Adjudicate ONLY the finding ids
  in the current rule_findings array; do not copy ids from prior decisions.

Read the `+"`evidence`"+` JSON below. Then write EXACTLY ONE JSON object to the
artifact file `+"`%s`"+` in the absolute artifact directory appended by the
executor. Do not wrap it in markdown fences.

Decision schema:
{
  "summary": "what actually happened and what you decided",
  "confidence": "low|medium|high",
  "candidate_decisions": [
    {"finding_id": "<rule finding id>", "verdict": "accept|reject|merge",
     "reason": "...", "evidence": ["..."]}
  ],
  "new_findings": [
    {"ref": "optional-stable-ref", "category": "semantic_constraint|brief_quality|...",
     "severity": "info|warn|critical", "confidence": "L1|L2|L3",
     "title": "...", "explanation": "...", "suggestion": "...",
     "evidence": ["..."]}
  ],
  "proposals": [
    {"title": "...", "hypothesis": "...", "expected_metric": "critical_path_ms|parallel_speedup|...",
     "expected_direction": "up|down", "finding_ref": "<existing id or new_findings[].ref>",
     "patches": [{"op": "add_node|update_node|delete_node|add_edge|delete_edge",
                 "id": "...", "node": {...}, "edge": {...}}]}
  ],
  "next_round_plan": "what the next round should test"
}

If you find no safe improvement, say so; an empty proposals array is valid.

Evidence JSON:
%s`, maxAgentProposals, RsiDecisionFile, string(body)), nil
}

func (s *RSIService) buildAnalysisEvidence(ctx context.Context, sessionID, goalID string, graph *WorkflowGraph, findings []RsiFinding) (*analysisEvidence, error) {
	ev := &analysisEvidence{
		Goal:         map[string]any{},
		Session:      map[string]any{},
		Workflow:     graph,
		RuleFindings: findings,
	}
	var title, desc, category, assigneeType, assigneeID, projectID, versionID, goalStatus, startedAt, status string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(g.title,''), COALESCE(g.description,''), COALESCE(g.category,'hitl'),
		        COALESCE(g.assignee_type,''), COALESCE(g.assignee_id,''), COALESCE(g.project_id,''),
		        COALESCE(g.blueprint_version_id,''), COALESCE(g.status,''), ts.started_at, ts.status
		   FROM goal g JOIN training_session ts ON ts.goal_id=g.id WHERE ts.id=?`,
		sessionID).Scan(&title, &desc, &category, &assigneeType, &assigneeID, &projectID, &versionID, &goalStatus,
		&startedAt, &status); err != nil {
		return nil, fmt.Errorf("load analysis evidence header: %w", err)
	}
	ev.Goal = map[string]any{
		"id": goalID, "title": title, "description": clipText(desc, 8000),
		"category": category, "assignee_type": assigneeType, "assignee_id": assigneeID,
		"project_id": projectID, "blueprint_version_id": versionID, "status": goalStatus,
	}
	ev.Session = map[string]any{"id": sessionID, "status": status, "started_at": startedAt}

	if versionID != "" {
		var content string
		if err := s.st.DB().QueryRowContext(ctx,
			`SELECT COALESCE(content,'') FROM blueprint_version WHERE id=?`, versionID).Scan(&content); err == nil && json.Valid([]byte(content)) {
			ev.BlueprintSpec = json.RawMessage(content)
		}
	}

	if rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,title,COALESCE(description,''),COALESCE(assignee_id,''),status,COALESCE(depends_on,'[]')
		   FROM sub_goal WHERE goal_id=? ORDER BY created_at ASC LIMIT 60`, goalID); err == nil {
		for rows.Next() {
			var id, t, d, a, st, deps string
			if rows.Scan(&id, &t, &d, &a, &st, &deps) == nil {
				ev.SubGoals = append(ev.SubGoals, map[string]any{
					"id": id, "title": t, "description": clipText(d, 2000),
					"assignee_id": a, "status": st, "depends_on": deps,
				})
			}
		}
		rows.Close()
	}
	if rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,role,status,attempt,COALESCE(sub_goal_id,''),COALESCE(result_summary,''),COALESCE(started_at,''),COALESCE(finished_at,'')
		   FROM run WHERE goal_id=? AND role IN ('owner','subgoal','verify','review','consult')
		   ORDER BY COALESCE(finished_at,created_at) DESC LIMIT 30`, goalID); err == nil {
		for rows.Next() {
			var id, role, st, sg, summary, started, finished string
			var attempt int
			if rows.Scan(&id, &role, &st, &attempt, &sg, &summary, &started, &finished) == nil {
				ev.Runs = append(ev.Runs, map[string]any{
					"id": id, "role": role, "status": st, "attempt": attempt,
					"sub_goal_id": sg, "result_summary": clipText(summary, 800),
					"started_at": started, "finished_at": finished,
				})
			}
		}
		rows.Close()
	}
	if rows, err := s.st.DB().QueryContext(ctx,
		`SELECT author_type,COALESCE(content,'') FROM comment WHERE goal_id=? ORDER BY created_at DESC LIMIT 12`, goalID); err == nil {
		for rows.Next() {
			var at, content string
			if rows.Scan(&at, &content) == nil {
				ev.Comments = append(ev.Comments, map[string]any{"author_type": at, "content": clipText(content, 1200)})
			}
		}
		rows.Close()
	}

	// Rejected candidates are constraints for later rounds. Include the most
	// recent decisions from the same workflow; for auto-decomposed goals the
	// project scope is the comparable cohort.
	// The session snapshot is the truthful owner; derive it from the session.
	var squadSnap, bpSnap string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT `+squadSnapshotSQL+`,`+workflowSnapshotSQL+` FROM training_session ts
		 JOIN goal g ON g.id=ts.goal_id
		 LEFT JOIN blueprint_version gbv ON gbv.id=g.blueprint_version_id
		 WHERE ts.id=?`, sessionID).Scan(&squadSnap, &bpSnap); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load analysis cohort snapshot: %w", err)
	}
	scope, args := squadSnapshotSQL+"=? AND "+workflowSnapshotSQL+"=?", []any{squadSnap, bpSnap}
	if bpSnap == "" {
		scope, args = "COALESCE(g.project_id,'')=? AND COALESCE(ts.blueprint_id,'')=''", []any{projectID}
	}
	if rows, err := s.st.DB().QueryContext(ctx,
		`SELECT ts.analysis_decision FROM training_session ts
		   JOIN goal g ON g.id=ts.goal_id
		   LEFT JOIN blueprint_version gbv ON gbv.id=g.blueprint_version_id
		  WHERE ts.id!=? AND COALESCE(ts.analysis_decision,'')!='' AND `+scope+`
		  ORDER BY ts.started_at DESC LIMIT 3`, append([]any{sessionID}, args...)...); err == nil {
		for rows.Next() {
			var raw string
			if rows.Scan(&raw) == nil {
				ev.PriorDecisions = append(ev.PriorDecisions, clipText(raw, 12000))
			}
		}
		rows.Close()
	}
	return ev, nil
}

// OnAnalysisRunEnd applies the decision artifact and only then makes the
// session ready. A missing artifact, failed run, or malformed decision marks
// the session failed — the UI can then say "no agent participation" instead of
// pretending the deterministic rules completed the analysis.
func (s *RSIService) OnAnalysisRunEnd(ctx context.Context, rc goalRunContext) error {
	// Apply is serialized in-process: the normal Finish→reconcile path and the
	// periodic stale-session sweep below may both reach the same run. The
	// session state check is the durable idempotence guard; this mutex keeps
	// the side effects (comments/events) from racing in the other direction.
	s.analysisApplyMu.Lock()
	defer s.analysisApplyMu.Unlock()

	var sessionID, goalID, state, decisionRaw string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,goal_id,COALESCE(analysis_state,''),COALESCE(analysis_decision,'')
		   FROM training_session WHERE analysis_run_id=?`, rc.RunID).
		Scan(&sessionID, &goalID, &state, &decisionRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load analysis session for run %s: %w", rc.RunID, err)
	}
	if state == "done" || state == "failed" {
		return nil
	}
	if rc.Status != "completed" {
		reason := fmt.Sprintf("analysis run %s ended %s", rc.RunID, rc.Status)
		if strings.TrimSpace(rc.Summary) != "" {
			reason += ": " + rc.Summary
		}
		return s.failAnalysis(ctx, sessionID, goalID, rc, reason)
	}
	if strings.TrimSpace(decisionRaw) == "" {
		return s.failAnalysis(ctx, sessionID, goalID, rc, "analysis run finished without "+RsiDecisionFile)
	}
	d, err := decodeAnalysisDecision(decisionRaw)
	if err != nil {
		return s.failAnalysis(ctx, sessionID, goalID, rc, "invalid analysis decision: "+err.Error())
	}
	if err := s.applyAnalysisDecision(ctx, sessionID, goalID, rc, d); err != nil {
		return s.failAnalysis(ctx, sessionID, goalID, rc, "apply analysis decision: "+err.Error())
	}
	return nil
}

// ReconcileStaleAnalysis is the periodic backstop for sessions whose analysis
// run was terminalized OUTSIDE Finish/reconcile (the runaway reaper and human
// StopRun stamp run.status directly). Without this sweep those sessions stay
// queued/running forever: no decision, no failure event, no failure comment —
// exactly the silent hang the agent-mandatory rule forbids.
func (s *RSIService) ReconcileStaleAnalysis(ctx context.Context) (int, error) {
	queueCutoff := time.Now().UTC().Add(-analysisQueueTTL).Format(time.RFC3339Nano)
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT ts.id, ts.goal_id, COALESCE(ts.analysis_run_id,''),
		        COALESCE(r.status,''), COALESCE(r.agent_id,''), COALESCE(r.result_summary,''),
		        COALESCE(r.queued_at,'')
		   FROM training_session ts
		   LEFT JOIN run r ON r.id = ts.analysis_run_id
		  WHERE ts.analysis_state IN ('queued','running')
		    AND (COALESCE(ts.analysis_run_id,'')='' OR r.id IS NULL
		         OR r.status IN ('completed','failed','cancelled')
		         OR (r.status='queued' AND COALESCE(r.queued_at,'')!='' AND r.queued_at<?))`,
		queueCutoff)
	if err != nil {
		return 0, fmt.Errorf("scan stale analysis sessions: %w", err)
	}
	type staleAnalysis struct{ sessionID, goalID, runID, status, agentID, summary, queuedAt string }
	var stale []staleAnalysis
	for rows.Next() {
		var x staleAnalysis
		if err := rows.Scan(&x.sessionID, &x.goalID, &x.runID, &x.status, &x.agentID, &x.summary, &x.queuedAt); err != nil {
			rows.Close()
			return 0, err
		}
		stale = append(stale, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, x := range stale {
		if x.status == "queued" {
			// A queued analysis that no runtime ever claims must not hang the
			// training session forever. Cancel it conditionally, then fail the
			// session through the same path as other abnormal run endings.
			res, err := s.st.DB().ExecContext(ctx,
				`UPDATE run SET status='cancelled', cancel_reason='analysis_queue_timeout', finished_at=?
				  WHERE id=? AND status='queued'`, now(), x.runID)
			if err != nil {
				logging.Warnf("[rsi] cancel stale analysis run %s: %v", x.runID, err)
				continue
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue // claimed or terminalized by another writer since the scan
			}
			x.status = "cancelled"
			if strings.TrimSpace(x.summary) == "" {
				x.summary = fmt.Sprintf("analysis queue timed out after %s", analysisQueueTTL)
			}
		}
		rc := goalRunContext{RunID: x.runID, GoalID: x.goalID, AgentID: x.agentID, Role: "analysis", Status: x.status, Summary: x.summary}
		var applyErr error
		if x.status == "" {
			// The linked run row is gone (or was never persisted): OnAnalysisRunEnd
			// cannot find the session by run id, so fail it directly.
			applyErr = s.failAnalysis(ctx, x.sessionID, x.goalID, rc, "analysis run is missing")
		} else {
			applyErr = s.OnAnalysisRunEnd(ctx, rc)
		}
		if applyErr != nil {
			logging.Warnf("[rsi] reconcile stale analysis session %s: %v", x.sessionID, applyErr)
			continue
		}
		if x.runID != "" {
			if _, err := s.st.DB().ExecContext(ctx,
				`UPDATE run SET reconciled_at=? WHERE id=? AND reconciled_at=''`, now(), x.runID); err != nil {
				logging.Warnf("[rsi] stamp stale analysis run %s reconciled: %v", x.runID, err)
				continue
			}
		}
		n++
	}

	// Sweep analyzing sessions whose analysis_state was reset but run row never
	// enqueued (crash window between tx.Commit and enqueueAnalysisAgent).
	analyzingCutoff := time.Now().UTC().Add(-analysisQueueTTL).Format(time.RFC3339Nano)
	rows2, err := s.st.DB().QueryContext(ctx,
		`SELECT ts.id, ts.goal_id
		   FROM training_session ts
		  WHERE ts.status='analyzing' AND COALESCE(ts.analysis_state,'')=''
		    AND ts.started_at IS NOT NULL AND ts.started_at < ?`, analyzingCutoff)
	if err != nil {
		return n, fmt.Errorf("scan analyzing sessions: %w", err)
	}
	type strandedAnalyzing struct{ sessionID, goalID string }
	var stranded []strandedAnalyzing
	for rows2.Next() {
		var x strandedAnalyzing
		if err := rows2.Scan(&x.sessionID, &x.goalID); err != nil {
			rows2.Close()
			return n, err
		}
		stranded = append(stranded, x)
	}
	rows2.Close()
	if err := rows2.Err(); err != nil {
		return n, err
	}
	for _, x := range stranded {
		res, err := s.st.DB().ExecContext(ctx,
			`UPDATE training_session SET status='failed', analysis_state='failed', error=?, finished_at=?
			  WHERE id=? AND status='analyzing' AND COALESCE(analysis_state,'')=''`,
			"analysis run was never enqueued", now(), x.sessionID)
		if err != nil {
			logging.Warnf("[rsi] fail stranded analyzing session %s: %v", x.sessionID, err)
			continue
		}
		if n2, _ := res.RowsAffected(); n2 == 0 {
			continue
		}
		n++
	}
	return n, nil
}

func decodeAnalysisDecision(raw string) (*analysisDecision, error) {
	if len(raw) > maxAnalysisDecisionBytes {
		return nil, fmt.Errorf("decision exceeds %d bytes", maxAnalysisDecisionBytes)
	}
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "\ufeff")
	if strings.HasPrefix(raw, "```") {
		if i := strings.Index(raw, "\n"); i >= 0 {
			raw = raw[i+1:]
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
	}
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return nil, errors.New("no JSON object found")
	}
	var d analysisDecision
	if err := json.Unmarshal([]byte(raw[start:end+1]), &d); err != nil {
		return nil, err
	}
	if len(d.CandidateDecisions) > 100 {
		return nil, errors.New("too many candidate decisions")
	}
	if len(d.NewFindings) > maxAgentFindings {
		return nil, fmt.Errorf("more than %d new findings", maxAgentFindings)
	}
	if len(d.Proposals) > maxAgentProposals {
		return nil, fmt.Errorf("more than %d proposals", maxAgentProposals)
	}
	seenVerdicts := map[string]bool{}
	for i, v := range d.CandidateDecisions {
		if strings.TrimSpace(v.FindingID) == "" {
			return nil, fmt.Errorf("candidate_decisions[%d]: finding_id is required", i)
		}
		if seenVerdicts[v.FindingID] {
			return nil, fmt.Errorf("candidate_decisions[%d]: duplicate finding_id %s", i, v.FindingID)
		}
		seenVerdicts[v.FindingID] = true
		switch v.Verdict {
		case "accept", "reject", "merge":
		default:
			return nil, fmt.Errorf("candidate_decisions[%d]: verdict must be accept, reject, or merge", i)
		}
	}
	for i, p := range d.Proposals {
		if len(p.Patches) == 0 || len(p.Patches) > maxAgentPatches {
			return nil, fmt.Errorf("proposals[%d]: patches must be 1..%d", i, maxAgentPatches)
		}
	}
	return &d, nil
}

func (s *RSIService) applyAnalysisDecision(ctx context.Context, sessionID, goalID string, rc goalRunContext, d *analysisDecision) error {
	var reportID, workflowJSON, oldSummary, oldNarrative string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,COALESCE(workflow_json,'{}'),COALESCE(summary,''),COALESCE(narrative,'')
		   FROM rsi_report WHERE session_id=?`, sessionID).
		Scan(&reportID, &workflowJSON, &oldSummary, &oldNarrative); err != nil {
		return fmt.Errorf("load report: %w", err)
	}
	graph := decodeWorkflow(workflowJSON)
	if graph == nil {
		g, err := s.BuildGoalWorkflow(ctx, goalID)
		if err != nil {
			return fmt.Errorf("load workflow: %w", err)
		}
		graph = g
	}
	ruleFindings, err := s.loadReportFindings(ctx, reportID, "rule")
	if err != nil {
		return err
	}
	verdicts := map[string]analysisCandidateVerdict{}
	refToFinding := map[string]string{}
	for _, v := range d.CandidateDecisions {
		verdicts[v.FindingID] = v
	}
	for _, f := range ruleFindings {
		refToFinding[f.ID] = f.ID
		if _, ok := verdicts[f.ID]; !ok {
			return fmt.Errorf("rule finding %q (%s) has no agent verdict", f.Title, f.Category)
		}
	}
	for _, v := range d.CandidateDecisions {
		if _, ok := refToFinding[v.FindingID]; !ok {
			return fmt.Errorf("candidate decision references unknown rule finding %q", v.FindingID)
		}
	}
	// Validate new-finding refs BEFORE writing any of them: a collision must
	// fail the decision without leaving a half-applied finding set behind. The
	// same pre-write ordering keeps a crash replay deterministic.
	seenRefs := map[string]bool{}
	for _, nf := range d.NewFindings {
		if strings.TrimSpace(nf.Title) == "" || strings.TrimSpace(nf.Category) == "" {
			continue
		}
		ref := strings.TrimSpace(nf.Ref)
		if ref == "" {
			continue
		}
		if _, exists := refToFinding[ref]; exists || seenRefs[ref] {
			return fmt.Errorf("new finding ref %q collides with an existing finding reference", ref)
		}
		seenRefs[ref] = true
	}

	accepted := make([]RsiFinding, 0, len(ruleFindings))
	acceptedN, rejectedN := 0, 0
	for _, f := range ruleFindings {
		v := verdicts[f.ID]
		status := "confirmed"
		if v.Verdict == "reject" {
			status = "dismissed"
			rejectedN++
		} else {
			f.Status = "confirmed"
			accepted = append(accepted, f)
			acceptedN++
		}
		// instr() makes the reason suffix idempotent: a crash-replay re-runs
		// this update, and the suggestion must not grow a second copy.
		marker := "[agent] " + clipText(v.Reason, 1200)
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE rsi_finding SET status=?,
			        suggestion=CASE WHEN instr(suggestion, ?)>0 THEN suggestion
			                        ELSE TRIM(suggestion || char(10) || ?) END
			  WHERE id=?`,
			status, marker, marker, f.ID); err != nil {
			return fmt.Errorf("apply verdict to %s: %w", f.ID, err)
		}
	}

	agentFindingN := 0
	for _, nf := range d.NewFindings {
		if strings.TrimSpace(nf.Title) == "" || strings.TrimSpace(nf.Category) == "" {
			continue
		}
		id, err := s.insertAgentFinding(ctx, reportID, nf, agentFindingN)
		if err != nil {
			return err
		}
		ref := strings.TrimSpace(nf.Ref)
		if ref == "" {
			ref = id
		}
		refToFinding[ref] = id
		agentFindingN++
	}

	// Agent-authored proposals get first claim on patch keys: the agent is the
	// primary decision-maker, and accepted rule translations must not stack a
	// conflicting patch on top.
	proposalN := 0
	skipped := []string{}
	for _, p := range d.Proposals {
		ok, reason, err := s.createAgentProposal(ctx, goalID, reportID, rc.AgentID, p, refToFinding)
		if err != nil {
			return err
		}
		if ok {
			proposalN++
		} else if reason != "" {
			skipped = append(skipped, reason)
		}
	}
	blocks := s.draftAutoProposals(ctx, goalID, graph, accepted)
	for _, b := range blocks {
		skipped = append(skipped, fmt.Sprintf("%s《%s》：%s", b.FindingCategory, b.ProposalTitle, b.Reason))
	}

	finalFindings, err := s.loadReportFindings(ctx, reportID, "")
	if err != nil {
		return err
	}
	summary := strings.TrimSpace(d.Summary)
	if summary == "" {
		summary = oldSummary
	}
	narrative := strings.TrimSpace(oldNarrative)
	if summary != "" {
		narrative = strings.TrimSpace(narrative + "\n\n## Agent 裁决\n" + summary)
	}
	if strings.TrimSpace(d.NextRoundPlan) != "" {
		narrative += "\n\n## 下一轮计划\n" + strings.TrimSpace(d.NextRoundPlan)
	}
	// Report + session finalize atomically: no reader may ever see a ready
	// report attached to a session still marked running (or the reverse).
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`UPDATE rsi_report SET status='ready', summary=?, narrative=?, error='', finished_at=? WHERE id=?`,
		summary, narrative, now(), reportID); err != nil {
		return fmt.Errorf("finalize report: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE training_session SET status='ready', analysis_state='done', error='', finished_at=?
		  WHERE id=? AND analysis_run_id=?`, now(), sessionID, rc.RunID)
	if err != nil {
		return fmt.Errorf("finalize session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("analysis session %s no longer points at run %s", sessionID, rc.RunID)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Comments and the block explanation are post-commit side effects: a
	// crash-replay before finalize must not duplicate them.
	s.surfaceTranslationBlocks(ctx, goalID, blocks)
	s.finalizeRound(ctx, sessionID, summary, finalFindings)
	s.bus.Publish(ctx, events.Event{Topic: "rsi:ready", Payload: map[string]any{
		"session_id": sessionID, "goal_id": goalID, "findings": len(finalFindings),
		"analysis_run_id": rc.RunID, "accepted": acceptedN, "rejected": rejectedN,
		"proposals": proposalN,
	}})
	s.postAnalysisComment(ctx, goalID, rc, d, acceptedN, rejectedN, proposalN, agentFindingN, skipped)
	return nil
}

func (s *RSIService) loadReportFindings(ctx context.Context, reportID, source string) ([]RsiFinding, error) {
	q := `SELECT id,report_id,category,severity,confidence,title,explanation,suggestion,evidence_json,score,status,source,created_at
	      FROM rsi_finding WHERE report_id=?`
	args := []any{reportID}
	if source != "" {
		q += ` AND source=?`
		args = append(args, source)
	}
	q += ` ORDER BY score DESC, created_at ASC`
	rows, err := s.st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RsiFinding{}
	for rows.Next() {
		var f RsiFinding
		var ev string
		if err := rows.Scan(&f.ID, &f.ReportID, &f.Category, &f.Severity, &f.Confidence,
			&f.Title, &f.Explanation, &f.Suggestion, &ev, &f.Score, &f.Status, &f.Source, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.Evidence = decodeStrings(ev)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *RSIService) insertAgentFinding(ctx context.Context, reportID string, nf analysisNewFinding, idx int) (string, error) {
	severity := nf.Severity
	if severity != "critical" && severity != "warn" && severity != "info" {
		severity = "info"
	}
	confidence := nf.Confidence
	if confidence != "L1" && confidence != "L2" && confidence != "L3" {
		confidence = "L1"
	}
	base := scoreBaseInfo
	if severity == "warn" {
		base = scoreBaseWarn
	} else if severity == "critical" {
		base = scoreBaseCritical
	}
	ev, _ := json.Marshal(nf.Evidence)
	// Deterministic id + INSERT OR IGNORE makes a crash-replay insert the same
	// agent finding once instead of duplicating it under a fresh random id.
	id := agentFindingID(reportID, nf, idx)
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT OR IGNORE INTO rsi_finding (id,report_id,category,severity,confidence,title,explanation,suggestion,evidence_json,score,source,status,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?, 'agent', 'open', ?)`,
		id, reportID, clipText(nf.Category, 64), severity, confidence, clipText(nf.Title, 300),
		clipText(nf.Explanation, 4000), clipText(nf.Suggestion, 4000), string(ev), base, now()); err != nil {
		return "", fmt.Errorf("insert agent finding: %w", err)
	}
	return id, nil
}

func agentFindingID(reportID string, nf analysisNewFinding, idx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s\x00%s", reportID, idx, nf.Ref, nf.Category, nf.Title, nf.Explanation)))
	return fmt.Sprintf("af-%x", sum[:16])
}

func (s *RSIService) createAgentProposal(ctx context.Context, goalID, reportID, agentID string, p analysisAgentProposal, refs map[string]string) (bool, string, error) {
	if strings.TrimSpace(p.Title) == "" {
		return false, "agent proposal without title", nil
	}
	if len(p.Patches) == 0 {
		return false, "agent proposal without patches", nil
	}
	var versionID, blueprintID string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT bv.id,bv.blueprint_id FROM goal g
		   JOIN blueprint_version bv ON bv.id=g.blueprint_version_id
		  WHERE g.id=?`, goalID).Scan(&versionID, &blueprintID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "infer goal has no blueprint spec to patch", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("load blueprint pin: %w", err)
	}
	if s.blueprintSvc == nil {
		return false, "blueprint service not wired", nil
	}
	if err := s.validateAgentPatches(ctx, versionID, p.Patches); err != nil {
		logging.Warnf("[rsi] agent proposal %q rejected by data-flow guard: %v", p.Title, err)
		return false, "agent proposal rejected: " + err.Error(), nil
	}
	if owner, err := s.proposalKeyOwner(ctx, blueprintID, p.Patches); err != nil {
		return false, "", err
	} else if owner != "" {
		return false, "agent proposal touches keys already owned by pending proposal " + owner, nil
	}
	findingID := refs[strings.TrimSpace(p.FindingRef)]
	if findingID == "" {
		nf := analysisNewFinding{
			Category: "agent_proposal", Severity: "info", Confidence: "L1",
			Title: "Agent 提案：" + p.Title, Explanation: p.Hypothesis,
			Suggestion: "由分析 agent 提出，经平台校验后进入待审提案。",
		}
		id, err := s.insertAgentFinding(ctx, reportID, nf, 0)
		if err != nil {
			return false, "", err
		}
		findingID = id
	}
	if _, err := s.blueprintSvc.CreateProposal(ctx, blueprintID, versionID, p.Title, p.Hypothesis,
		p.ExpectedMetric, p.ExpectedDirection, p.Patches, findingID, "agent", agentID); err != nil {
		if errors.Is(err, ErrValidation) {
			logging.Warnf("[rsi] agent proposal %q rejected by validator: %v", p.Title, err)
			return false, "agent proposal rejected by validator: " + err.Error(), nil
		}
		return false, "", fmt.Errorf("create agent proposal %q: %w", p.Title, err)
	}
	logging.Infof("[rsi] agent proposal drafted for goal %s: %s", goalID, p.Title)
	return true, "", nil
}

// validateAgentPatches is the hard boundary the agent may not cross: a patch
// that removes a node/edge still referenced by a surviving brief's
// {{node.X.*}} template is refused before CreateProposal sees it.
func (s *RSIService) validateAgentPatches(ctx context.Context, versionID string, patches []BlueprintPatch) error {
	if s.blueprintSvc == nil {
		return errors.New("blueprint service not wired")
	}
	base, err := s.blueprintSvc.getVersion(ctx, versionID)
	if err != nil {
		return err
	}
	spec, err := parseSpecContent(base)
	if err != nil {
		return err
	}
	deletedNodes := map[string]bool{}
	deletedEdges := map[string]bool{} // source→target
	for i, p := range patches {
		switch p.Op {
		case "add_node", "update_node", "delete_node", "add_edge", "delete_edge":
		default:
			return fmt.Errorf("patches[%d]: unsupported op %q", i, p.Op)
		}
		if p.Op == "delete_node" {
			if p.ID == "" {
				return fmt.Errorf("patches[%d]: delete_node requires id", i)
			}
			deletedNodes[p.ID] = true
		}
		if p.Op == "delete_edge" {
			if p.Edge == nil {
				return fmt.Errorf("patches[%d]: delete_edge requires edge", i)
			}
			deletedEdges[p.Edge.Source+"\x00"+p.Edge.Target] = true
		}
	}
	for _, n := range spec.Nodes {
		if deletedNodes[n.ID] {
			continue
		}
		text := specNodeText(n)
		for deleted := range deletedNodes {
			if strings.Contains(text, "{{node."+deleted+".") {
				return fmt.Errorf("deleting node %q would orphan a reference in node %q", deleted, n.ID)
			}
		}
		for edge := range deletedEdges {
			parts := strings.SplitN(edge, "\x00", 2)
			if len(parts) == 2 && parts[1] == n.ID && strings.Contains(text, "{{node."+parts[0]+".") {
				return fmt.Errorf("deleting edge %s→%s would orphan node %q's data reference", parts[0], parts[1], n.ID)
			}
		}
	}
	return nil
}

func specNodeText(n SpecNode) string {
	var b strings.Builder
	if n.Task != nil {
		b.WriteString(n.Task.Brief)
	}
	if n.Spawn != nil {
		b.WriteString(n.Spawn.Brief)
	}
	if n.Gate != nil {
		b.WriteString(n.Gate.Prompt)
		if n.Gate.Auto != nil {
			b.WriteString(n.Gate.Auto.When)
		}
	}
	if n.Condition != nil {
		for _, c := range n.Condition.Cases {
			b.WriteString(c.Test)
		}
		b.WriteString(n.Condition.Else)
	}
	if n.Router != nil {
		for _, c := range n.Router.Classes {
			b.WriteString(c.Title)
			b.WriteString(c.Description)
		}
		b.WriteString(n.Router.Fallback)
	}
	return b.String()
}

func (s *RSIService) proposalKeyOwner(ctx context.Context, blueprintID string, patches []BlueprintPatch) (string, error) {
	keys := patchKeys(patches)
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT p.id,p.patches_json FROM blueprint_proposal p
		   JOIN blueprint_version v ON v.id=p.base_version_id
		  WHERE v.blueprint_id=? AND p.status IN ('pending','approved')`, blueprintID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if rows.Scan(&id, &raw) != nil {
			continue
		}
		var existing []BlueprintPatch
		if json.Unmarshal([]byte(raw), &existing) != nil {
			continue
		}
		for k := range patchKeys(existing) {
			if keys[k] {
				return id, nil
			}
		}
	}
	return "", rows.Err()
}

func (s *RSIService) finalizeRound(ctx context.Context, sessionID, summary string, findings []RsiFinding) {
	var roundID string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT id FROM rsi_round WHERE session_id=? ORDER BY round_no DESC LIMIT 1`, sessionID).Scan(&roundID); err != nil {
		return
	}
	fj, _ := json.Marshal(findings)
	critical := 0
	for _, f := range findings {
		if f.Severity == "critical" {
			critical++
		}
	}
	topCat, topTitle := "", ""
	if len(findings) > 0 {
		topCat, topTitle = findings[0].Category, findings[0].Title
	}
	_, _ = s.st.DB().ExecContext(ctx,
		`UPDATE rsi_round SET findings_json=?, finding_count=?, critical_count=?,
		        top_category=?, top_title=?, summary=? WHERE id=?`,
		string(fj), len(findings), critical, topCat, topTitle, summary, roundID)
}

func (s *RSIService) failAnalysis(ctx context.Context, sessionID, goalID string, rc goalRunContext, reason string) error {
	reason = clipText(reason, 2000)
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE training_session SET status='failed', analysis_state='failed', error=?, finished_at=?
		  WHERE id=? AND analysis_run_id=? AND analysis_state IN ('queued','running')`,
		reason, now(), sessionID, rc.RunID)
	if err != nil {
		return fmt.Errorf("fail analysis session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // already finalized (or re-linked); never overwrite a ready round
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE rsi_report SET status='failed', error=?, finished_at=? WHERE session_id=?`,
		reason, now(), sessionID); err != nil {
		return fmt.Errorf("fail analysis report: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bus.Publish(ctx, events.Event{Topic: "rsi:analysis_failed", Payload: map[string]any{
		"session_id": sessionID, "goal_id": goalID, "run_id": rc.RunID, "reason": reason,
	}})
	content := "⚠️ RSI 分析 agent 未完成本轮分析：" + reason
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at,run_id)
		 VALUES (?,?,'system','',NULL,?,?,?)`,
		newID(), goalID, content, now(), rc.RunID); err != nil {
		logging.Warnf("[rsi] post analysis failure on goal %s: %v", goalID, err)
	}
	return nil
}

func (s *RSIService) postAnalysisComment(ctx context.Context, goalID string, rc goalRunContext, d *analysisDecision, accepted, rejected, proposals, newFindings int, skipped []string) {
	var b strings.Builder
	b.WriteString("🧠 RSI 分析 agent 已完成本轮裁决。\n\n")
	if strings.TrimSpace(d.Summary) != "" {
		b.WriteString(clipText(d.Summary, 3000))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "规则候选：采纳 %d，拒绝 %d；agent 语义新发现 %d；agent 提案 %d。\n", accepted, rejected, newFindings, proposals)
	if len(skipped) > 0 {
		b.WriteString("未生成提案：\n")
		for i, s := range skipped {
			if i >= 8 {
				b.WriteString("- …\n")
				break
			}
			b.WriteString("- " + clipText(s, 500) + "\n")
		}
	}
	if strings.TrimSpace(d.NextRoundPlan) != "" {
		b.WriteString("\n下一轮计划：\n" + clipText(d.NextRoundPlan, 3000))
	}
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at,run_id)
		 VALUES (?,?,'agent',?,NULL,?,?,?)`,
		newID(), goalID, rc.AgentID, b.String(), now(), rc.RunID); err != nil {
		logging.Warnf("[rsi] post agent analysis comment on goal %s: %v", goalID, err)
	}
}

func (s *RSIService) surfaceTranslationBlocks(ctx context.Context, goalID string, blocks []translationBlock) {
	if len(blocks) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🔒 本轮分析有 %d 条可执行优化建议未生成提案——待审提案占用了相关节点（或同名提案已存在）：\n", len(blocks))
	for i, blk := range blocks {
		if i >= 10 {
			b.WriteString("- …\n")
			break
		}
		switch blk.Reason {
		case "touched":
			fmt.Fprintf(&b, "%d. [%s]《%s》：待审提案 %s 已占用节点/边 %s\n", i+1, blk.FindingCategory, blk.ProposalTitle, blk.OwnerProposalID, blk.Key)
		case "same-title":
			fmt.Fprintf(&b, "%d. [%s]《%s》：同名提案 %s 已存在\n", i+1, blk.FindingCategory, blk.ProposalTitle, blk.OwnerProposalID)
		default:
			fmt.Fprintf(&b, "%d. [%s]《%s》：%s\n", i+1, blk.FindingCategory, blk.ProposalTitle, blk.Reason)
		}
	}
	b.WriteString("请先审批或拒绝上述待审提案，下一轮分析即可继续自动转化。")
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO comment (id,goal_id,author_type,author_id,parent_id,content,created_at) VALUES (?,?,'system','',NULL,?,?)`,
		newID(), goalID, b.String(), now()); err != nil {
		logging.Warnf("[rsi] surface translation blocks on goal %s: %v", goalID, err)
	}
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
