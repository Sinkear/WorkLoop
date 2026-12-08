package service

// Conversational proposer: the asking-side agent reads the pinned workflow and
// returns a CLOSED-ENUM patch object. It never writes a version, never
// publishes, never edits files: the platform applies and validates the patch
// (V1–V6 then V7), and a human publishes. That separation is the whole point of
// the ask/judge split — the proposer's output is data, not authority.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// strictUnmarshal decodes one JSON value and rejects unknown fields, so a
// proposer that invents an op field is caught here rather than silently
// dropping it.
func strictUnmarshal(text string, v any) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing content after the JSON object")
	}
	return nil
}

// ProposerInvoker runs one asking turn. Kept separate from JudgeInvoker so the
// two identities cannot be swapped by accident at the wiring site.
type ProposerInvoker interface {
	InvokeProposer(ctx context.Context, prompt string) (string, error)
}

// AskPrompt is everything the proposer may see: the pinned workflow's spec
// graph, the failing case titles (not their rubrics — a proposer that optimises
// to the rubric overfits), and the closed op list.
func AskPrompt(suite *EvalSuite, specContent string, failingTitles []string, versionLabel, focus string) string {
	var b strings.Builder
	b.WriteString("You are proposing ONE change to a workflow, as a patch object. You do not apply it; the platform does.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Output JSON only: {\"ops\":[...],\"expected_effect\":\"...\",\"retest_plan\":\"...\"}\n")
	b.WriteString("- ops is a list of closed-enum operations: add_node, update_node, delete_node, add_edge, delete_edge.\n")
	b.WriteString("- node payload is {\"id\":\"...\",\"type\":\"task|condition|end\",\"title\":\"...\",\"task\":{\"assignee\":\"agent:<id>|squad:<id>\",\"brief\":\"...\"}} (task is required for task nodes).\n")
	b.WriteString("- edge payload is {\"source\":\"<node id>\",\"source_handle\":\"done|<condition case id>|else\",\"target\":\"<node id>\"}.\n")
	b.WriteString("- expected_effect must be falsifiable: name the observable change and the case it should fix.\n")
	b.WriteString("- retest_plan must name which cases to re-run and what would falsify the hypothesis.\n")
	b.WriteString("- Do not invent node ids; reuse existing ids for updates/removals. Do not remove gate nodes.\n")
	b.WriteString("- Keep the change minimal: this is one reviewed patch, not a rewrite.\n")
	if instruction := IterationFocusInstruction(focus); instruction != "" {
		b.WriteString("\n## Current iteration direction\n\n")
		b.WriteString(instruction + "\n")
		b.WriteString("The focus decides what to try first. It never relaxes a mandatory point, the judge, or the quality gate; passing the same cases by doing less work is not an improvement.\n")
	}
	b.WriteString("\n## Workflow version\n\n")
	b.WriteString(versionLabel)
	b.WriteString("\n\n## Current spec graph (JSON)\n\n")
	b.WriteString(specContent)
	if len(failingTitles) > 0 {
		b.WriteString("\n\n## Cases that are failing (titles only)\n\n")
		for _, t := range failingTitles {
			b.WriteString("- " + t + "\n")
		}
	}
	return b.String()
}

// AgentProposer turns an initial prompt into RSIPatch.
type AgentProposer struct {
	Invoker ProposerInvoker
}

// Propose asks for one patch. Parsing is strict: unknown fields, empty ops, or
// a missing expected_effect are errors, not "close enough".
func (p *AgentProposer) Propose(ctx context.Context, prompt string) (*RSIPatch, error) {
	if p.Invoker == nil {
		return nil, fmt.Errorf("proposer has no invoker configured")
	}
	text, err := p.Invoker.InvokeProposer(ctx, prompt)
	if err != nil {
		return nil, err
	}
	return ParsePatchJSON(text)
}

// ParsePatchJSON extracts and validates the patch object.
func ParsePatchJSON(text string) (*RSIPatch, error) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("proposer reply contains no JSON object: %q", truncateForError(text))
	}
	var patch RSIPatch
	if err := strictUnmarshal(text[start:end+1], &patch); err != nil {
		return nil, fmt.Errorf("proposer patch is not valid JSON for the closed schema: %w", err)
	}
	if len(patch.Ops) == 0 {
		return nil, NewValidationError("proposer patch has no ops")
	}
	if strings.TrimSpace(patch.ExpectedEffect) == "" {
		return nil, NewValidationError("proposer patch has no expected_effect: an effect nothing can falsify should not spend a round")
	}
	if strings.TrimSpace(patch.RetestPlan) == "" {
		return nil, NewValidationError("proposer patch has no retest_plan")
	}
	for _, op := range patch.Ops {
		switch op.Op {
		case "add_node", "update_node", "delete_node", "add_edge", "delete_edge":
		default:
			return nil, NewValidationError(fmt.Sprintf("proposer patch uses unknown op %q", op.Op))
		}
	}
	return &patch, nil
}

// ProposeAndStage is the one call the HTTP layer needs: ask, validate, stage as
// a draft version. A rejected patch never becomes a version.
func (s *EvalService) ProposeAndStage(ctx context.Context, suiteID, baseVersionID string, proposer *AgentProposer) (*StagedPatch, error) {
	su, err := s.GetSuite(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	if su.Status != SuiteFrozen {
		return nil, NewValidationError("a case set must be frozen before a proposal can target it")
	}
	// The asking goal is created inside the project, same as the judging one,
	// and inherits the current Loop round's direction. The evaluation page must
	// not expose a second focus selector: that made a round property look like a
	// property of the suite.
	focus := s.currentIterationFocus(ctx, su)
	ctx = WithEvalDomain(ctx, su.ProjectID)
	ctx = WithIterationFocus(ctx, focus)
	base, err := s.blueprints.GetVersion(ctx, baseVersionID)
	if err != nil {
		return nil, err
	}
	// Fail before paying for an agent turn: StageCandidate would reject this
	// anyway, but only after the proposer had already run.
	if base.ID != su.BlueprintVersionID {
		return nil, NewValidationError(fmt.Sprintf(
			"base version %s is not the version this case set pins (%s)", base.ID, su.BlueprintVersionID))
	}
	failing, err := s.failingCaseTitles(ctx, suiteID, baseVersionID)
	if err != nil {
		return nil, err
	}
	prompt := AskPrompt(su, base.Content, failing, fmt.Sprintf("%s v%d", su.BlueprintID, base.Version), focus)
	patch, err := proposer.Propose(ctx, prompt)
	if err != nil {
		return nil, err
	}
	return s.StageCandidate(ctx, suiteID, baseVersionID, *patch, PatchMain)
}

// failingCaseTitles lists cases whose latest full run at this version did not
// pass. Titles only: the proposer must not see the rubric.
func (s *EvalService) failingCaseTitles(ctx context.Context, suiteID, versionID string) ([]string, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT c.title FROM eval_case c
		 JOIN eval_run r ON r.case_id = c.id AND r.phase='full' AND r.blueprint_version_id=?
		 WHERE c.suite_id=? AND r.status!='pass'
		 ORDER BY c.title`, versionID, suiteID)
	if err != nil {
		return nil, fmt.Errorf("list failing cases: %w", err)
	}
	defer rows.Close()
	var titles []string
	seen := map[string]bool{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		if !seen[t] {
			seen[t] = true
			titles = append(titles, t)
		}
	}
	return titles, rows.Err()
}
