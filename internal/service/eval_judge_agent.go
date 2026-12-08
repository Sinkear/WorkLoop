package service

// ACP-style judge: the judging turn runs through the SAME agent pipeline as a
// workflow run (goal → dispatch → agent), instead of being an in-process LLM
// call. That choice follows the design's D7 isolation requirement: the judge is
// a different agent, in a clean context, which never sees the proposer's
// rationale, the previous scores, or the code that produced the artifact —
// only (case prompt, artifact, rubric points) and it must answer per point.
//
// The wire format is JudgeOutput: no score, no totals, no verdict on the whole
// artifact. Unknown is a legitimate answer and the admission layer treats it as
// fail (fail-closed).

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/store"
)

// JudgeInvoker runs one judging turn and returns the agent's final text. The
// real implementation drives a goal through the goal pipeline; tests inject a
// stub so the prompt contract and the parsing can be checked without an agent.
type JudgeInvoker interface {
	InvokeJudge(ctx context.Context, prompt string) (string, error)
}

// evalDomainKey carries the owning domain of the case being judged. The judge
// interface is deliberately narrow (no suite/domain plumbing), so the domain
// rides the context: a judging goal must be created inside the project it
// judges, otherwise a hootl project's judge would inherit the default hitl.
type evalDomainKey struct{}

// WithEvalDomain stamps the domain a judging turn belongs to.
func WithEvalDomain(ctx context.Context, projectID string) context.Context {
	if projectID == "" {
		return ctx
	}
	return context.WithValue(ctx, evalDomainKey{}, projectID)
}

// EvalDomainFrom reads the stamped domain.
func EvalDomainFrom(ctx context.Context) string {
	if v, ok := ctx.Value(evalDomainKey{}).(string); ok {
		return v
	}
	return ""
}

// JudgeSpec holds the identity a judging goal runs as.
type JudgeSpec struct {
	ProjectID     string
	AssigneeType string
	AssigneeID   string
	BudgetUSD    float64
	Timeout      time.Duration
}

// AgentJudge implements CaseJudge over an invoker.
type AgentJudge struct {
	Invoker JudgeInvoker
	Spec    JudgeSpec
	// Model is recorded in the prompt for reproducibility; the runtime picks
	// the actual model (judge and proposer may share a provider, but never a
	// session).
	Model string
}

// JudgePrompt renders the only thing the judge may see. Deliberately absent:
// the proposer's expected_effect/retest_plan, previous verdicts, prior scores,
// and the workflow diff. Present: the task the artifact was produced for, the
// artifact, and the rubric (id + kind + text + evidence hint).
func JudgePrompt(in CaseInput, artifact string, points []EvalPoint, model, focus string) string {
	var b strings.Builder
	b.WriteString("You are grading one artifact against a fixed rubric. You are not the author and you did not propose any change.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Judge each rubric point independently. Do not produce a total, a score, a grade, or an overall verdict.\n")
	b.WriteString("- For every point answer exactly one of: pass, fail, unknown.\n")
	b.WriteString("- unknown is correct when the artifact does not contain the evidence needed; never guess.\n")
	b.WriteString("- Every verdict needs at least one locatable evidence pointer (file:line, run id, log line, artifact path).\n")
	b.WriteString("- Output JSON only, exactly this shape:\n")
	b.WriteString(`{"points":[{"point_id":"...","verdict":"pass|fail|unknown","evidence":["file:12"],"note":""}]}`)
	if instruction := IterationFocusInstruction(focus); instruction != "" {
		b.WriteString("\n\n## Current iteration direction\n\n")
		b.WriteString(instruction)
		b.WriteString("\nUse it to decide where to look for evidence first. It must not change any rubric point, its threshold, or the pass/fail rule. A claim with no evidence stays unknown even when it aligns with this direction.\n")
	}
	b.WriteString("\n\n## Task the artifact was produced for\n\n")
	b.WriteString(in.Prompt)
	b.WriteString("\n\n## Artifact\n\n")
	b.WriteString(artifact)
	b.WriteString("\n\n## Rubric\n\n")
	for _, p := range points {
		b.WriteString(fmt.Sprintf("- id=%s kind=%s mandatory=%v\n  statement: %s\n  evidence hint: %s\n", p.ID, p.Kind, p.Mandatory, p.Text, p.EvidenceHint))
	}
	if model != "" {
		b.WriteString("\nGrader model: " + model + "\n")
	}
	return b.String()
}

// InvokeProposer lets the same goal-backed invoker serve the asking side; the
// prompts differ, the transport does not.
func (g *GoalJudgeInvoker) InvokeProposer(ctx context.Context, prompt string) (string, error) {
	return g.InvokeJudge(ctx, prompt)
}

// JudgeCase runs one judging turn and parses the answer. A parse failure is an
// error (the round must be rejected as an error, not silently admitted).
func (j *AgentJudge) JudgeCase(ctx context.Context, in CaseInput, artifact string, points []EvalPoint) ([]PointVerdict, error) {
	if j.Invoker == nil {
		return nil, fmt.Errorf("judge has no invoker configured")
	}
	if strings.TrimSpace(artifact) == "" {
		return nil, fmt.Errorf("judge received an empty artifact for case %s: nothing to grade", in.CaseID)
	}
	prompt := JudgePrompt(in, artifact, points, j.Model, IterationFocusFrom(ctx))
	text, err := j.Invoker.InvokeJudge(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("judge turn failed: %w", err)
	}
	out, err := ParseJudgeJSON(text)
	if err != nil {
		return nil, err
	}
	// Only rubric points are allowed back; a judge that invents an id is
	// answering a different question.
	known := make(map[string]bool, len(points))
	for _, p := range points {
		known[p.ID] = true
	}
	for _, v := range out.Points {
		if !known[v.PointID] {
			return nil, fmt.Errorf("judge returned verdict for unknown point %q", v.PointID)
		}
	}
	return out.Points, nil
}

// ParseJudgeJSON extracts the judge's JSON object from a free-form reply and
// validates it with the same strict parser the admission layer uses.
//
// A fenced block is preferred over a brace scan: agents like to append an
// example after their answer, and "first { to last }" would swallow it. The
// brace scan stays as the fallback for replies with no fence at all.
func ParseJudgeJSON(text string) (JudgeOutput, error) {
	if body, ok := fencedJSON(text); ok {
		return ParseJudgeOutput(body)
	}
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return JudgeOutput{}, fmt.Errorf("judge reply contains no JSON object: %q", truncateForError(text))
	}
	return ParseJudgeOutput(text[start : end+1])
}

// fencedJSON returns the contents of the first ```json (or plain ```) fence that
// holds a JSON object.
func fencedJSON(text string) (string, bool) {
	for _, marker := range []string{"```json", "```JSON", "```"} {
		idx := strings.Index(text, marker)
		if idx < 0 {
			continue
		}
		rest := text[idx+len(marker):]
		if nl := strings.Index(rest, "\n"); nl >= 0 && strings.TrimSpace(rest[:nl]) == "" {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			body := strings.TrimSpace(rest[:end])
			if strings.HasPrefix(body, "{") {
				return body, true
			}
		}
	}
	return "", false
}

func truncateForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// ── goal-backed invoker ───────────────────────────────────────────────────

// GoalJudgeInvoker drives one judging goal through the normal goal pipeline.
// It is the production path: the judging turn is dispatched to an agent on its
// machine exactly like a workflow run, so auth, model routing and capacity are
// the platform's existing ones.
type GoalJudgeInvoker struct {
	Goals      *GoalService
	Store      *store.Store
	Spec       JudgeSpec
	PollEvery  time.Duration
	SourcePref string
	// Title is the goal title shown on the board ("rsi:judge" when empty).
	// Proposals share this transport but must not look like judging turns.
	Title string
}

// domainFor resolves which project a judging goal belongs to. The context stamp
// (per case) wins over the configured default: one judge configuration serves
// cases from many projects, and a hootl project's judge must not inherit the
// platform's default hitl.
func domainFor(ctx context.Context, fallback string) string {
	if d := EvalDomainFrom(ctx); d != "" {
		return d
	}
	return fallback
}

// InvokeJudge creates the judging goal, activates it, waits for a terminal
// state, and returns the concatenated run summaries.
func (g *GoalJudgeInvoker) InvokeJudge(ctx context.Context, prompt string) (string, error) {
	if g.Goals == nil {
		return "", fmt.Errorf("judge invoker has no goal service")
	}
	timeout := g.Spec.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	domain := domainFor(ctx, g.Spec.ProjectID)
	if domain == "" {
		return "", fmt.Errorf("judging turn has no project: a judging goal must be created inside the project it judges")
	}
	title := g.Title
	if title == "" {
		title = "rsi:judge"
	}
	goal, err := g.Goals.Create(ctx, Goal{
		Title:            title,
		Description:      prompt,
		ProjectID:         domain,
		AssigneeType:     g.Spec.AssigneeType,
		AssigneeID:       g.Spec.AssigneeID,
		BudgetUSD:        g.Spec.BudgetUSD,
		SourceRef:        judgeSourceRef(),
		Status:           "backlog",
		ExecutionContext: GoalExecutionContextProbe,
	})
	if err != nil {
		return "", fmt.Errorf("create judging goal: %w", err)
	}
	if _, err := g.Goals.Activate(ctx, goal.ID); err != nil {
		return "", fmt.Errorf("activate judging goal: %w", err)
	}

	poll := g.PollEvery
	if poll <= 0 {
		poll = 2 * time.Second
	}
	var lastStatus string
	for {
		cur, err := g.Goals.Get(ctx, goal.ID)
		if err != nil {
			return "", fmt.Errorf("read judging goal: %w", err)
		}
		lastStatus = cur.Status
		switch cur.Status {
		case "done":
			text, err := g.collect(ctx, goal.ID)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(text) == "" {
				return "", fmt.Errorf("judging goal %s finished with no output", goal.ID)
			}
			return text, nil
		case "failed":
			return "", fmt.Errorf("judging goal %s failed: %s", goal.ID, cur.ReviewRequest)
		case "cancelled":
			return "", fmt.Errorf("judging goal %s was cancelled", goal.ID)
		case "review":
			g.abandon(goal.ID)
			return "", fmt.Errorf("judging goal %s stopped at a human review gate: a judge must not need a human", goal.ID)
		}
		select {
		case <-ctx.Done():
			g.abandon(goal.ID)
			return "", fmt.Errorf("judging goal %s timed out in state %q: %w", goal.ID, lastStatus, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// abandon cancels a judging goal that will never be read. Without it a timeout
// leaves an active goal burning budget and holding a queue slot; the caller has
// already given up, so the goal must be cancelled with a fresh context (the
// round's context is usually the one that expired).
func (g *GoalJudgeInvoker) abandon(goalID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := g.Goals.Cancel(ctx, goalID); err != nil {
		logging.Warnf("rsi: could not cancel abandoned judging goal %s: %v", goalID, err)
	}
}

func (g *GoalJudgeInvoker) collect(ctx context.Context, goalID string) (string, error) {
	rows, err := g.Store.DB().QueryContext(ctx,
		`SELECT result_summary FROM run WHERE goal_id=? ORDER BY created_at`, goalID)
	if err != nil {
		return "", fmt.Errorf("list judging runs: %w", err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", fmt.Errorf("scan judging run: %w", err)
		}
		if strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n"), rows.Err()
}

// judgeSourceRef marks a judging goal so it is distinguishable from training
// probes and production work in the queue and in tracing. It carries a nonce
// because goal.source_ref is unique per connection.
func judgeSourceRef() string {
	return fmt.Sprintf("rsi:judge:%d", time.Now().UnixNano())
}

// IsJudgeSourceRef reports whether a goal is a judging turn.
func IsJudgeSourceRef(ref string) bool { return strings.HasPrefix(ref, "rsi:judge:") }

// IsProbeExecutionContext reports whether a persisted goal is a platform
// probe (workflow probe, judge or proposer). This is the single predicate
// shared by queue isolation, auto-approval and training lifecycle filters.
func IsProbeExecutionContext(context string) bool { return context == GoalExecutionContextProbe }
