package service

// Agent-authored eval cases. The human supplies the direction; the agent
// turns it into probes with rubrics. Generation is deliberately two-staged:
// the batch is validated as a whole, then inserted as drafts. Nothing is
// auto-validated or auto-frozen — the two-sided check and the human review
// still stand between generated text and a measurable case set.

import (
	"context"
	"fmt"
	"strings"

	"github.com/Sinkear/workloop/internal/logging"
)

const (
	defaultAuthoredCaseCount = 8
	maxAuthoredCaseCount     = 12
)

// CaseAuthorInput is the human half of generation: a direction, not a case
// list. It is deliberately independent of goal.iteration_focus: the focus is a
// property of a training round, while a suite outlives rounds.
type CaseAuthorInput struct {
	Direction string `json:"direction"`
	Count     int    `json:"count"`
}

// CaseAuthorResult keeps the agent's short rationale next to the persisted
// drafts so the UI can show what was generated and why.
type CaseAuthorResult struct {
	Summary string     `json:"summary"`
	Cases   []EvalCase `json:"cases"`
}

// AgentCaseAuthor reuses the proposer identity: both are asking-side agents
// that read a workflow and return structured data, never authority.
type AgentCaseAuthor struct {
	Invoker ProposerInvoker
}

// Generate runs one authoring turn.
func (a *AgentCaseAuthor) Generate(ctx context.Context, prompt string) (string, error) {
	if a == nil || a.Invoker == nil {
		return "", fmt.Errorf("case author is not configured")
	}
	return a.Invoker.InvokeProposer(ctx, prompt)
}

type authoredPoint struct {
	Kind         string `json:"kind"`
	Text         string `json:"text"`
	Mandatory    bool   `json:"mandatory"`
	CheckKind    string `json:"check_kind"`
	CheckRef     string `json:"check_ref"`
	EvidenceHint string `json:"evidence_hint"`
}

type authoredCase struct {
	Title       string          `json:"title"`
	Prompt      string          `json:"prompt"`
	Attachments []string        `json:"attachments"`
	DomainTags  []string        `json:"domain_tags"`
	Smoke       bool            `json:"smoke"`
	Holdout     bool            `json:"holdout"`
	Points      []authoredPoint `json:"points"`
}

type authoredBatch struct {
	Summary string         `json:"summary"`
	Cases   []authoredCase `json:"cases"`
}

// CaseAuthorPrompt gives the author exactly what it needs: the pinned spec,
// the developer's direction, existing titles (to avoid duplicates), and the
// closed rule vocabulary. It does not include prior rubrics or scores.
func CaseAuthorPrompt(suite *EvalSuite, versionLabel, specContent, direction string, count int, existingTitles []string) string {
	var b strings.Builder
	b.WriteString("You are authoring evaluation cases for ONE workflow. The developer gives the direction; you turn it into concrete, executable probes and per-point rubrics.\n\n")
	b.WriteString("Non-negotiable rules:\n")
	b.WriteString(fmt.Sprintf("- Produce exactly %d cases.\n", count))
	b.WriteString("- Each case must be a standalone task prompt the workflow executor can act on. It must not mention the rubric, the judge, or this authoring process.\n")
	b.WriteString("- Each case must have at least one mandatory functional point.\n")
	b.WriteString("- Each point must name the artifact evidence that proves it.\n")
	b.WriteString("- Prefer deterministic rule checks; use judge only where text matching cannot decide. There is no requirement to use any particular check kind per case.\n")
	b.WriteString("- point.kind is a closed enum: functional, constraint, efficiency.\n")
	b.WriteString("- point.check_kind is a closed enum: rule, judge, both.\n")
	b.WriteString("- Rule refs are a closed grammar: rule:nonempty, rule:contains=<text>, rule:absent=<text>, rule:regex=<pattern>. A rule-checked or both point MUST carry one of these; judge-only points may use an empty check_ref.\n")
	b.WriteString("- Mark 1-2 cases as smoke when possible; smoke cases are cheap elimination probes, not the whole suite.\n")
	b.WriteString("- Cover the developer's intent. Vary the surface (happy path, boundary, regression) only when the direction permits it; do not invent unrelated product behavior.\n")
	b.WriteString("- Output JSON only, exactly this shape (no markdown prose outside a fenced JSON block):\n")
	b.WriteString(`{"summary":"one paragraph on the coverage strategy","cases":[{"title":"...","prompt":"...","attachments":[],"domain_tags":[],"smoke":false,"holdout":false,"points":[{"kind":"functional","text":"...","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"..."}]}]}`)
	b.WriteString("\n\n## Developer direction\n\n")
	b.WriteString(direction)
	if len(existingTitles) > 0 {
		b.WriteString("\n\n## Existing case titles (do not duplicate)\n\n")
		for _, t := range existingTitles {
			b.WriteString("- " + t + "\n")
		}
	}
	b.WriteString("\n\n## Workflow version\n\n")
	b.WriteString(versionLabel)
	b.WriteString("\n\n## Pinned workflow spec (JSON)\n\n")
	b.WriteString(specContent)
	return b.String()
}

// ParseCaseAuthorJSON extracts and strictly decodes the author's reply.
func ParseCaseAuthorJSON(text string) (*authoredBatch, error) {
	body := text
	if fenced, ok := fencedJSON(text); ok {
		body = fenced
	} else {
		start := strings.Index(text, "{")
		end := strings.LastIndex(text, "}")
		if start < 0 || end <= start {
			return nil, fmt.Errorf("case author reply contains no JSON object: %q", truncateForError(text))
		}
		body = text[start : end+1]
	}
	var out authoredBatch
	if err := strictUnmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("case author reply is not valid JSON for the closed schema: %w", err)
	}
	return &out, nil
}

// AuthorCases runs the author and persists the whole batch in one transaction.
// Any invalid case fails the batch: a partially generated suite is worse than no
// suite, because it hides which probes were never reviewed.
//
// It deliberately does NOT hold the in-process suite lock across the agent turn:
// the turn now runs as an eval_job, and the durable guard for "one authoring turn
// per suite at a time" is uq_eval_job_active (see eval_job.go). Holding a mutex
// across a multi-minute turn would also serialize every other suite operation on
// the same daemon. The concurrent-freeze race is still closed where it matters —
// the transaction re-reads the suite status immediately before inserting, so a
// suite frozen during the turn rejects the batch instead of receiving cases it
// can no longer edit.
func (s *EvalService) AuthorCases(ctx context.Context, suiteID string, in CaseAuthorInput, author *AgentCaseAuthor) (*CaseAuthorResult, error) {
	if author == nil || author.Invoker == nil {
		return nil, NewValidationError("case author is not configured: set the proposer role first")
	}
	su, err := s.requireDraftSuite(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	// Authoring creates a probe inside the suite's project, just like a judging
	// or proposing turn. Without this stamp the goal-backed invoker cannot
	// choose a domain and fails before the agent ever sees the prompt.
	ctx = WithEvalDomain(ctx, su.ProjectID)
	direction := strings.TrimSpace(in.Direction)
	if direction == "" {
		return nil, NewFieldRequiredError("direction")
	}
	count := in.Count
	if count == 0 {
		count = defaultAuthoredCaseCount
	}
	if count < 1 || count > maxAuthoredCaseCount {
		return nil, NewValidationError(fmt.Sprintf("count must be between 1 and %d", maxAuthoredCaseCount))
	}
	version, err := s.blueprints.GetVersion(ctx, su.BlueprintVersionID)
	if err != nil {
		return nil, err
	}
	existing, err := s.caseTitles(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	prompt := CaseAuthorPrompt(su, fmt.Sprintf("%s v%d", su.BlueprintID, version.Version),
		version.Content, direction, count, existing)
	reply, err := author.Generate(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("case author turn failed: %w", err)
	}
	batch, err := ParseCaseAuthorJSON(reply)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(batch.Summary) == "" {
		return nil, NewValidationError("case author reply has no summary")
	}
	if len(batch.Cases) != count {
		return nil, NewValidationError(fmt.Sprintf("case author returned %d cases, expected %d", len(batch.Cases), count))
	}
	cases, err := validateAuthoredCases(batch.Cases, count, existing)
	if err != nil {
		return nil, err
	}
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("save authored cases: %w", err)
	}
	defer tx.Rollback()
	var draftStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM eval_suite WHERE id=?`, suiteID).Scan(&draftStatus); err != nil {
		return nil, fmt.Errorf("re-check eval suite before saving authored cases: %w", err)
	}
	if draftStatus != SuiteDraft {
		return nil, NewSuiteChangedError(fmt.Sprintf("eval suite %s became %s while cases were being authored: rejected", suiteID, draftStatus))
	}
	saved := make([]EvalCase, 0, len(cases))
	for _, c := range cases {
		added, err := addCaseTx(ctx, tx, suiteID, c)
		if err != nil {
			return nil, err
		}
		saved = append(saved, added)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("save authored cases: %w", err)
	}
	logging.Infof("eval: author %d draft case(s) for suite %s", len(saved), su.ID)
	return &CaseAuthorResult{Summary: batch.Summary, Cases: saved}, nil
}

func (s *EvalService) caseTitles(ctx context.Context, suiteID string) ([]string, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT title FROM eval_case WHERE suite_id=? ORDER BY created_at, id`, suiteID)
	if err != nil {
		return nil, fmt.Errorf("list existing case titles: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func validateAuthoredCases(raw []authoredCase, expected int, existing []string) ([]EvalCase, error) {
	if len(raw) != expected {
		return nil, NewValidationError(fmt.Sprintf("case author returned %d cases, expected %d", len(raw), expected))
	}
	seen := map[string]bool{}
	for _, t := range existing {
		seen[strings.ToLower(strings.TrimSpace(t))] = true
	}
	out := make([]EvalCase, 0, len(raw))
	for i, ac := range raw {
		label := fmt.Sprintf("case #%d", i+1)
		title := strings.TrimSpace(ac.Title)
		if title == "" {
			return nil, NewValidationError(label + " has no title")
		}
		key := strings.ToLower(title)
		if seen[key] {
			return nil, NewValidationError(fmt.Sprintf("%s title %q duplicates an existing or earlier case", label, title))
		}
		seen[key] = true
		if len(ac.Points) == 0 {
			return nil, NewValidationError(label + " has no rubric points")
		}
		hasMandatoryFunctional := false
		points := make([]EvalPoint, 0, len(ac.Points))
		for j, p := range ac.Points {
			plabel := fmt.Sprintf("%s point #%d", label, j+1)
			switch p.CheckKind {
			case CheckRule, CheckJudge, CheckBoth:
			default:
				return nil, NewValidationError(plabel + ": check_kind must be rule, judge, or both")
			}
			ep := EvalPoint{
				Kind: p.Kind, Text: p.Text, Mandatory: p.Mandatory,
				CheckKind: p.CheckKind, CheckRef: p.CheckRef, EvidenceHint: p.EvidenceHint,
			}
			if err := validatePoint(ep); err != nil {
				return nil, NewValidationError(fmt.Sprintf("%s: %v", plabel, err))
			}
			if p.Mandatory && p.Kind == PointFunctional {
				hasMandatoryFunctional = true
			}
			points = append(points, ep)
		}
		if !hasMandatoryFunctional {
			return nil, NewValidationError(label + " has no mandatory functional point — every probe needs a hard pass/fail claim")
		}
		ec := EvalCase{
			Title: title, Prompt: strings.TrimSpace(ac.Prompt),
			Attachments: ac.Attachments, DomainTags: ac.DomainTags,
			Smoke: ac.Smoke, Holdout: ac.Holdout, Points: points,
		}
		if err := validateNewCase(ec); err != nil {
			return nil, NewValidationError(fmt.Sprintf("%s: %v", label, err))
		}
		out = append(out, ec)
	}
	return out, nil
}
