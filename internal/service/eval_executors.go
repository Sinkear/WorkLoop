package service

// Two CaseExecutor implementations that sit on opposite ends of the cost
// spectrum.
//
// ReplayExecutor costs nothing: it feeds back an artifact some earlier run
// already produced. It cannot discover a regression, but it answers a question
// that matters every time a rubric is edited — "would this suite still reach
// the same verdicts on the evidence we already have?" Comparing stored verdicts
// with a fresh judge pass turns rubric drift into a visible number instead of a
// surprise during a paid round.
//
// LiveExecutor costs real money: it creates a training goal, pins the candidate
// version, waits for the run to settle and returns the artifact. Three rules are
// enforced here rather than left to callers:
//   - a run without a budget cap is refused (an unbounded probe is a bug),
//   - the goal is marked as training so it never mixes with the board,
//   - a run that ends in review is an error, not a pass: training must not
//     depend on a human showing up.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/store"
)

// ---------------------------------------------------------------- replay

// ReplayExecutor answers RunCase from eval_run rows already in the database.
// Phase picks which rows are eligible ("smoke", "full", or "" for any).
type ReplayExecutor struct {
	st    *store.Store
	Phase string
}

func NewReplayExecutor(st *store.Store, phase string) *ReplayExecutor {
	return &ReplayExecutor{st: st, Phase: phase}
}

func (e *ReplayExecutor) RunCase(ctx context.Context, in CaseInput) (CaseOutput, error) {
	query := `SELECT result_json, judge_json, cost_ms, cost_usd FROM eval_run
	          WHERE suite_id=? AND case_id=? AND blueprint_version_id=? AND status<>?`
	args := []any{in.SuiteID, in.CaseID, in.BlueprintVersionID, RunError}
	if e.Phase != "" {
		query += ` AND phase=?`
		args = append(args, e.Phase)
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT 1`
	var artifact, judgeJSON string
	var costMS int64
	var costUSD float64
	err := e.st.DB().QueryRowContext(ctx, query, args...).Scan(&artifact, &judgeJSON, &costMS, &costUSD)
	if errors.Is(err, sql.ErrNoRows) {
		return CaseOutput{}, fmt.Errorf("no recorded run for case %s at version %s: replay cannot invent evidence", in.CaseID, in.BlueprintVersionID)
	}
	if err != nil {
		return CaseOutput{}, fmt.Errorf("replay lookup: %w", err)
	}
	if strings.TrimSpace(artifact) == "" {
		return CaseOutput{}, fmt.Errorf("recorded run for case %s has an empty artifact: nothing to judge", in.CaseID)
	}
	return CaseOutput{Artifact: artifact, CostMS: costMS, CostUSD: 0}, nil
}

// StoredJudge replays the verdicts recorded with the same run. It is meant to
// be paired with ReplayExecutor: one row in, the same row's judgement out.
type StoredJudge struct {
	st    *store.Store
	Phase string
}

func NewStoredJudge(st *store.Store, phase string) *StoredJudge {
	return &StoredJudge{st: st, Phase: phase}
}

func (j *StoredJudge) JudgeCase(ctx context.Context, in CaseInput, _ string, points []EvalPoint) ([]PointVerdict, error) {
	query := `SELECT judge_json FROM eval_run WHERE suite_id=? AND case_id=? AND blueprint_version_id=? AND status<>?`
	args := []any{in.SuiteID, in.CaseID, in.BlueprintVersionID, RunError}
	if j.Phase != "" {
		query += ` AND phase=?`
		args = append(args, j.Phase)
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT 1`
	var raw string
	if err := j.st.DB().QueryRowContext(ctx, query, args...).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("no recorded judgement for case %s at version %s", in.CaseID, in.BlueprintVersionID)
		}
		return nil, fmt.Errorf("stored judge lookup: %w", err)
	}
	var verdicts []PointVerdict
	if err := json.Unmarshal([]byte(raw), &verdicts); err != nil {
		return nil, fmt.Errorf("stored judge payload is not valid JSON (fail-closed): %w", err)
	}
	// Only return points this rubric asks about; anything missing stays absent
	// and MergeVerdicts turns it into unknown.
	want := map[string]bool{}
	for _, p := range points {
		want[p.ID] = true
	}
	out := make([]PointVerdict, 0, len(verdicts))
	for _, v := range verdicts {
		if want[v.PointID] {
			out = append(out, v)
		}
	}
	return out, nil
}

// RejudgeDrift is one point whose verdict changes when the same artifact is
// judged again. A non-empty list means the rubric moved, not the workflow.
type RejudgeDrift struct {
	CaseID   string `json:"case_id"`
	PointID  string `json:"point_id"`
	Recorded string `json:"recorded"`
	Rejudged string `json:"rejudged"`
}

// RejudgeSuite replays every case of a frozen suite version through the stored
// artifacts and a (possibly new) judge, and reports verdict movement. It writes
// nothing: re-judging is an inspection, not a training round.
func (s *EvalService) RejudgeSuite(ctx context.Context, suiteID, versionID string, judge CaseJudge) ([]RejudgeDrift, int, error) {
	su, err := s.GetSuite(ctx, suiteID)
	if err != nil {
		return nil, 0, err
	}
	ctx = WithEvalDomain(ctx, su.ProjectID)
	ctx = WithIterationFocus(ctx, s.currentIterationFocus(ctx, su))
	if su.Status != SuiteFrozen {
		return nil, 0, NewValidationError("only a frozen case set has recorded evidence to re-judge")
	}
	cases, err := s.ListCases(ctx, suiteID)
	if err != nil {
		return nil, 0, err
	}
	replay := NewReplayExecutor(s.st, "")
	stored := NewStoredJudge(s.st, "")
	var drift []RejudgeDrift
	checked := 0
	for _, c := range cases {
		if c.Status != CaseValidated {
			continue
		}
		in := CaseInput{SuiteID: suiteID, CaseID: c.ID, BlueprintVersionID: versionID}
		out, err := replay.RunCase(ctx, in)
		if err != nil {
			// No evidence for this case at this version: skip, do not fail the
			// whole report (a partial suite run is legitimate).
			continue
		}
		checked++
		oldV, err := stored.JudgeCase(ctx, in, out.Artifact, c.Points)
		if err != nil {
			return nil, 0, err
		}
		newV, err := judge.JudgeCase(WithEvalDomain(ctx, su.ProjectID), in, out.Artifact, c.Points)
		if err != nil {
			return nil, 0, err
		}
		oldByID := map[string]PointVerdict{}
		for _, v := range oldV {
			oldByID[v.PointID] = v
		}
		for _, v := range mergedVerdicts(c.Points, out.Artifact, newV) {
			was := oldByID[v.PointID].Verdict
			if was == "" {
				was = VerdictUnknown
			}
			if was != v.Verdict {
				drift = append(drift, RejudgeDrift{CaseID: c.ID, PointID: v.PointID, Recorded: was, Rejudged: v.Verdict})
			}
		}
	}
	return drift, checked, nil
}

// ---------------------------------------------------------------- live

// WorkflowRequest is what the platform asks a runner to execute. It carries no
// rubric: the executor sees the task and the attachments, never the grading.
type WorkflowRequest struct {
	ProjectID          string
	BlueprintVersionID string
	// SquadID is the suite's owning squad. When set, the probe goal's owner is
	// this squad so pinning the squad's workflow passes the ownership guard.
	// Empty means a legacy blueprint with no squad: fall back to the configured
	// deployment identity.
	SquadID string
	Title   string
	Prompt  string
	// IterationFocus is the current Loop round's direction. The workflow agents
	// see it as a prioritisation hint; it never replaces the case prompt or
	// lowers a rubric threshold.
	IterationFocus string
	Attachments    []string
	Tags           []string
	BudgetUSD      float64
	Training       bool
}

// WorkflowOutcome is the runner's artifact plus the cost it actually incurred.
type WorkflowOutcome struct {
	Artifact string
	CostUSD  float64
	CostMS   int64
	GoalID   string
	RunID    string
}

// WorkflowRunner executes one probe against a real workflow version.
type WorkflowRunner interface {
	RunWorkflow(ctx context.Context, req WorkflowRequest) (WorkflowOutcome, error)
}

// EvalRuntime is the pair the execution endpoints need. Either member may be
// nil; the handler reports which one is missing instead of running blind.
type EvalRuntime struct {
	Executor CaseExecutor
	Judge    CaseJudge
	// Proposer is the asking side (jour fixe: separate identity from the judge).
	Proposer *AgentProposer
	// Author writes case drafts from a developer direction. It reuses the
	// proposer identity: both are structured asking-side turns, and keeping a
	// fourth config would multiply setup cost without adding independence.
	Author *AgentCaseAuthor
}

// LiveExecutor adapts a WorkflowRunner to the CaseExecutor contract.
type LiveExecutor struct {
	Runner      WorkflowRunner
	ProjectID   string
	BudgetUSD   float64
	TitlePrefix string
	Now         func() time.Time
}

func NewLiveExecutor(runner WorkflowRunner, projectID string, budgetUSD float64) *LiveExecutor {
	return &LiveExecutor{Runner: runner, ProjectID: projectID, BudgetUSD: budgetUSD, TitlePrefix: "rsi: ", Now: time.Now}
}

func (e *LiveExecutor) RunCase(ctx context.Context, in CaseInput) (CaseOutput, error) {
	// The case's project rides the context (a suite belongs to exactly one
	// project, and one executor serves many suites). A per-call stamp beats a
	// mutable field: SetDomain on a shared executor is a data race across
	// concurrent round/validate requests.
	domain := e.ProjectID
	if d := EvalDomainFrom(ctx); d != "" {
		domain = d
	}
	if domain == "" {
		return CaseOutput{}, fmt.Errorf("case %s has no project: a training run must execute inside the project it measures", in.CaseID)
	}
	if e.Runner == nil {
		return CaseOutput{}, errors.New("live executor has no workflow runner")
	}
	if e.BudgetUSD <= 0 {
		return CaseOutput{}, fmt.Errorf("refusing to run case %s without a budget cap: pass a positive per-case budget", in.CaseID)
	}
	title := e.TitlePrefix + "case " + in.CaseID
	if in.Degraded {
		title += " (degraded probe)"
	}
	req := WorkflowRequest{
		ProjectID:          domain,
		BlueprintVersionID: in.BlueprintVersionID,
		SquadID:            in.SquadID,
		Title:              title,
		Prompt:             in.Prompt,
		IterationFocus:     IterationFocusFrom(ctx),
		Attachments:        in.Attachments,
		Tags:               in.DomainTags,
		BudgetUSD:          e.BudgetUSD,
		Training:           true,
	}
	start := e.Now()
	out, err := e.Runner.RunWorkflow(ctx, req)
	if err != nil {
		return CaseOutput{}, fmt.Errorf("run case %s: %w", in.CaseID, err)
	}
	costMS := out.CostMS
	if costMS <= 0 {
		costMS = e.Now().Sub(start).Milliseconds()
	}
	if out.CostUSD > e.BudgetUSD {
		return CaseOutput{}, fmt.Errorf("case %s spent $%.4f of a $%.4f cap: budget breach is an incident, not a measurement", in.CaseID, out.CostUSD, e.BudgetUSD)
	}
	if strings.TrimSpace(out.Artifact) == "" {
		return CaseOutput{}, fmt.Errorf("case %s finished with an empty artifact: nothing to judge", in.CaseID)
	}
	return CaseOutput{Artifact: out.Artifact, CostMS: costMS, CostUSD: out.CostUSD}, nil
}

// GoalWorkflowRunner drives a probe through the real goal lifecycle: create a
// training goal pinned to the candidate version, activate it, wait for the goal
// to settle, then collect the run summaries as the artifact.
//
// It needs an assignee because a goal without an owner cannot run; the operator
// configures one training identity per deployment rather than letting each case
// pick its own.
type GoalWorkflowRunner struct {
	Goals        GoalRunnerGoals
	Store        *store.Store
	AssigneeType string
	AssigneeID   string
	Timeout      time.Duration
	PollEvery    time.Duration
}

// GoalRunnerGoals is the lifecycle seam GoalWorkflowRunner needs. It lets the
// workflow be tested without binding it to a particular storage-backed goal.
type GoalRunnerGoals interface {
	Create(ctx context.Context, g Goal) (*Goal, error)
	Activate(ctx context.Context, id string) (*Goal, error)
	Get(ctx context.Context, id string) (*Goal, error)
	Cancel(ctx context.Context, id string) (*Goal, error)
}

var terminalGoalStatuses = map[string]bool{"done": true, "failed": true, "cancelled": true}

// TrainingSourcePrefix marks probe goals. Everything after it is
// per-invocation uniqueness, not meaning.
const TrainingSourcePrefix = "rsi:training:"

// IsTrainingSourceRef reports whether a goal is an RSI probe.
func IsTrainingSourceRef(ref string) bool { return strings.HasPrefix(ref, TrainingSourcePrefix) }

func trainingSourceRef(req WorkflowRequest) string {
	// goal.source_ref is UNIQUE together with connection_id, so two probes of
	// the same version must not collide.
	return TrainingSourcePrefix + req.BlueprintVersionID + ":" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func (r *GoalWorkflowRunner) RunWorkflow(ctx context.Context, req WorkflowRequest) (WorkflowOutcome, error) {
	if r.Goals == nil || r.Store == nil {
		return WorkflowOutcome{}, errors.New("goal runner is not wired")
	}
	// A probe measures one squad's workflow, so that squad must own the goal it
	// creates. Only a legacy blueprint with no squad falls back to the
	// deployment-level identity (which then must be configured).
	assigneeType, assigneeID := r.AssigneeType, r.AssigneeID
	if squadID := strings.TrimSpace(req.SquadID); squadID != "" {
		assigneeType, assigneeID = "squad", squadID
	}
	if assigneeID == "" {
		return WorkflowOutcome{}, errors.New("goal runner has no training assignee")
	}
	description := req.Prompt
	if instruction := IterationFocusInstruction(req.IterationFocus); instruction != "" {
		description += "\n\n## 当前迭代轮次方向\n\n" + instruction +
			"\n\n先按这个方向调整做法，但不要降低任务本身的验收标准；通过率与 mandatory 约束仍然优先。"
	}
	goal, err := r.Goals.Create(ctx, Goal{
		Title:              req.Title,
		Description:        description,
		ProjectID:          req.ProjectID,
		BlueprintVersionID: req.BlueprintVersionID,
		AssigneeType:       assigneeType,
		AssigneeID:         assigneeID,
		BudgetUSD:          req.BudgetUSD,
		// SourceRef is the only free-text provenance column on a goal and the
		// board filters on it: this is what keeps probe goals out of the human
		// work list.
		SourceRef:        trainingSourceRef(req),
		ExecutionContext: GoalExecutionContextProbe,
	})
	if err != nil {
		return WorkflowOutcome{}, fmt.Errorf("create training goal: %w", err)
	}
	if _, err := r.Goals.Activate(ctx, goal.ID); err != nil {
		return WorkflowOutcome{}, fmt.Errorf("activate training goal %s: %w", goal.ID, err)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	every := r.PollEvery
	if every <= 0 {
		every = 2 * time.Second
	}
	budget := req.BudgetUSD
	deadline := time.Now().Add(timeout)
	start := time.Now()
	for {
		g, err := r.Goals.Get(ctx, goal.ID)
		if err != nil {
			return WorkflowOutcome{}, fmt.Errorf("poll training goal %s: %w", goal.ID, err)
		}
		if g.Status == "review" {
			// A human gate inside a probe would stall every training round.
			// Abandon it on a fresh context: the caller's cancel signal may
			// already be closed.
			r.abandon(goal.ID, "review gate")
			return WorkflowOutcome{}, fmt.Errorf("training goal %s stopped at a human review gate: probe versions must be hootl-clean", goal.ID)
		}
		if terminalGoalStatuses[g.Status] {
			artifact, runID, costUSD, err := r.collect(ctx, goal.ID)
			if err != nil {
				return WorkflowOutcome{}, err
			}
			if g.Status != "done" {
				return WorkflowOutcome{}, fmt.Errorf("training goal %s ended %s: %s", goal.ID, g.Status, strings.TrimSpace(artifact))
			}
			return WorkflowOutcome{Artifact: artifact, CostUSD: costUSD, CostMS: time.Since(start).Milliseconds(), GoalID: goal.ID, RunID: runID}, nil
		}
		if budget > 0 {
			_, _, currentCost, err := r.collect(ctx, goal.ID)
			if err == nil && currentCost > budget {
				r.abandon(goal.ID, fmt.Sprintf("budget breach: $%.4f exceeds $%.4f cap", currentCost, budget))
				return WorkflowOutcome{}, fmt.Errorf("training goal %s spent $%.4f of its $%.4f case cap", goal.ID, currentCost, budget)
			}
		}
		if time.Now().After(deadline) {
			r.abandon(goal.ID, fmt.Sprintf("timeout after %s in status %q", timeout, g.Status))
			return WorkflowOutcome{}, fmt.Errorf("training goal %s did not settle in %s (status %s)", goal.ID, timeout, g.Status)
		}
		select {
		case <-ctx.Done():
			r.abandon(goal.ID, fmt.Sprintf("request cancelled: %v", ctx.Err()))
			return WorkflowOutcome{}, ctx.Err()
		case <-time.After(every):
		}
	}
}

func (r *GoalWorkflowRunner) collect(ctx context.Context, goalID string) (artifact, runID string, costUSD float64, err error) {
	rows, err := r.Store.DB().QueryContext(ctx,
		`SELECT id, result_summary, COALESCE(session_id,''), COALESCE(cost_usd,0) FROM run WHERE goal_id=? ORDER BY rowid`, goalID)
	if err != nil {
		return "", "", 0, fmt.Errorf("collect training runs: %w", err)
	}
	defer rows.Close()
	var parts []string
	costBySession := map[string]float64{}
	for rows.Next() {
		var id, summary, sessionID string
		var runCost float64
		if err := rows.Scan(&id, &summary, &sessionID, &runCost); err != nil {
			return "", "", 0, fmt.Errorf("scan training run: %w", err)
		}
		if runCost <= 0 {
			if strings.TrimSpace(summary) == "" {
				continue
			}
			runID = id
			parts = append(parts, summary)
			continue
		}
		if sessionID == "" {
			sessionID = id
		}
		if runCost > costBySession[sessionID] {
			costBySession[sessionID] = runCost
		}
		if strings.TrimSpace(summary) == "" {
			continue
		}
		runID = id
		parts = append(parts, summary)
	}
	if err := rows.Err(); err != nil {
		return "", "", 0, fmt.Errorf("iterate training runs: %w", err)
	}
	var totalCost float64
	for _, sessionCost := range costBySession {
		totalCost += sessionCost
	}
	artifact = strings.Join(parts, "\n\n")
	if strings.TrimSpace(artifact) == "" {
		// A completed turn may have written its product only to a workdir
		// report, a declared artifact, or a goal comment (Issue #11). Read
		// the same fallback chain the judge uses instead of reporting an
		// empty artifact for a turn that actually produced something.
		out, ferr := CollectProbeOutput(ctx, r.Store, goalID)
		if ferr != nil {
			return "", "", totalCost, ferr
		}
		if !out.Empty() {
			artifact = out.Text
			if runID == "" {
				runID = out.RunID
			}
		}
	}
	return artifact, runID, totalCost, nil
}

func (r *GoalWorkflowRunner) abandon(goalID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := r.Goals.Cancel(ctx, goalID); err != nil {
		logging.Warnf("rsi: could not cancel abandoned training goal %s (%s): %v", goalID, reason, err)
		return
	}
	logging.Infof("rsi: cancelled abandoned training goal %s: %s", goalID, reason)
}
