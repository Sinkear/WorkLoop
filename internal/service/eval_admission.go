package service

// Admission (RSI-SCOPE-2026-12 P1 §3.5) and the judge contract (§3.4).
//
// The single most important property of this file: nothing in it consumes a
// score. Admission is a conjunction of booleans — rule checks, mandatory
// verdicts, regression, efficiency, significance. A weighted total is exactly
// how a model hides a failing mandatory point behind three easy ones, so the
// type system refuses to carry one.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Constraint is a project-level hard rule. enforced=0 means nobody computes
// it: training is refused rather than pretending the constraint holds.
type Constraint struct {
	ID        string `json:"id"`
	ProjectID  string `json:"project_id"`
	Text      string `json:"text"`
	CheckRef  string `json:"check_ref"`
	Enforced  bool   `json:"enforced"`
	Source    string `json:"source"`
	CreatedAt string `json:"created_at"`
}

// AddConstraint records a rule. System-sourced constraints default to
// unenforced: only a check_ref that something actually runs can flip it.
func (s *EvalService) AddConstraint(ctx context.Context, c Constraint) (*Constraint, error) {
	if c.ProjectID == "" {
		return nil, NewFieldRequiredError("project_id")
	}
	if strings.TrimSpace(c.Text) == "" {
		return nil, NewFieldRequiredError("text")
	}
	if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM domain WHERE id=?`, c.ProjectID, "domain"); err != nil {
		return nil, err
	}
	if c.Source == "" {
		c.Source = "user"
	}
	if c.Source != "user" && c.Source != "system" {
		return nil, NewValidationError("source must be user or system")
	}
	if c.Enforced && strings.TrimSpace(c.CheckRef) == "" {
		return nil, NewValidationError("enforced requires check_ref — a constraint nothing computes is not enforced")
	}
	if strings.TrimSpace(c.CheckRef) != "" {
		if problem := CheckRefProblem("", c.CheckRef); problem != "" {
			return nil, NewValidationError(fmt.Sprintf("constraint.check_ref %q: %s", c.CheckRef, problem))
		}
	}
	c.ID = newID()
	c.CreatedAt = nowRFC3339()
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO eval_constraint (id,project_id,text,check_ref,enforced,source,created_at) VALUES (?,?,?,?,?,?,?)`,
		c.ID, c.ProjectID, c.Text, c.CheckRef, c.Enforced, c.Source, c.CreatedAt); err != nil {
		return nil, fmt.Errorf("add constraint: %w", err)
	}
	return &c, nil
}

// ListConstraints returns a project's constraints, newest first.
func (s *EvalService) ListConstraints(ctx context.Context, projectID string) ([]Constraint, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,project_id,text,check_ref,enforced,source,created_at FROM eval_constraint WHERE project_id=? ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list constraints: %w", err)
	}
	defer rows.Close()
	out := []Constraint{}
	for rows.Next() {
		var c Constraint
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.Text, &c.CheckRef, &c.Enforced, &c.Source, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan constraint: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetConstraintEnforced flips the enforcement bit. Enforcing requires a
// check_ref that the CI fixture run can actually execute.
func (s *EvalService) SetConstraintEnforced(ctx context.Context, id string, enforced bool) (*Constraint, error) {
	var c Constraint
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,project_id,text,check_ref,enforced,source,created_at FROM eval_constraint WHERE id=?`, id).Scan(
		&c.ID, &c.ProjectID, &c.Text, &c.CheckRef, &c.Enforced, &c.Source, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load constraint: %w", err)
	}
	if enforced && strings.TrimSpace(c.CheckRef) == "" {
		return nil, NewValidationError("cannot enforce a constraint without check_ref")
	}
	if strings.TrimSpace(c.CheckRef) != "" {
		if problem := CheckRefProblem("", c.CheckRef); problem != "" {
			return nil, NewValidationError(fmt.Sprintf("constraint.check_ref %q: %s", c.CheckRef, problem))
		}
	}
	if _, err := s.st.DB().ExecContext(ctx, `UPDATE eval_constraint SET enforced=? WHERE id=?`, enforced, id); err != nil {
		return nil, fmt.Errorf("update constraint: %w", err)
	}
	c.Enforced = enforced
	return &c, nil
}

// TrainingGate answers "may this project open an RSI training session?" It
// returns the unenforced constraints (empty = allowed). Per D8 the answer is
// computed at declaration time, not discovered mid-round.
func (s *EvalService) TrainingGate(ctx context.Context, projectID string) ([]Constraint, error) {
	all, err := s.ListConstraints(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var blocked []Constraint
	for _, c := range all {
		if !c.Enforced {
			blocked = append(blocked, c)
		}
	}
	return blocked, nil
}

// ErrTrainingBlocked is returned by the training entry point when unenforced
// constraints exist. The message names every blocker: a vague refusal teaches
// the user nothing.
type TrainingBlockedError struct {
	Constraints []Constraint
}

func (e *TrainingBlockedError) Error() string {
	parts := make([]string, 0, len(e.Constraints))
	for _, c := range e.Constraints {
		parts = append(parts, fmt.Sprintf("%q (check_ref=%q)", c.Text, c.CheckRef))
	}
	return "training refused: the project has unenforced constraint(s): " + strings.Join(parts, "; ") +
		" — bind a check and mark them enforced, or remove them"
}

// AdmissionInput is the whole evidence for one decision. Note what is absent:
// any numeric score, any per-arm total, any weighting knob.
type AdmissionInput struct {
	RuleChecks    []RuleCheck    // deterministic checks run by the platform
	Verdicts      []PointVerdict // merged rule+judge verdicts for the candidate
	Mandatory     []PointVerdict // the subset that must all pass (functional, mandatory)
	RegressionOK  bool
	EfficiencyOK  bool
	CostKnown     bool
	Significant   bool
	Unenforced    []string // constraint ids that nothing computes
	NovelRejected int      // proposals rejected for novelty in this round (reported, not gated)
}

// RuleCheck is one deterministic gate result.
type RuleCheck struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// AdmissionResult is the verdict plus the reasons a human can audit.
type AdmissionResult struct {
	Accepted      bool     `json:"accepted"`
	Escalate      bool     `json:"escalate"` // unknown verdicts or unenforced constraints
	UnknownCount  int      `json:"unknown_count"`
	Reasons       []string `json:"reasons"` // every failed condition, in fixed order
	RejectedNovel int      `json:"rejected_novel"`
	// CostKnown reports whether either measured arm reported usage. A false
	// value is an explicit "unknown" outcome, never a silent efficiency pass.
	CostKnown    bool `json:"cost_known"`
	EfficiencyOK bool `json:"efficiency_ok"`
}

// Admit applies the four conditions as a conjunction. No condition can be
// traded against another: a huge efficiency win cannot buy a failing
// mandatory functional point, because that is precisely the trade a score
// would allow.
func Admit(in AdmissionInput) AdmissionResult {
	var reasons []string
	for _, rc := range in.RuleChecks {
		if !rc.Pass {
			reasons = append(reasons, fmt.Sprintf("rule check %q failed: %s", rc.Name, rc.Detail))
		}
	}
	unknownIDs := map[string]bool{}
	verdictsByID := map[string]PointVerdict{}
	for _, v := range in.Verdicts {
		verdictsByID[v.PointID] = v
	}
	for _, v := range in.Mandatory {
		merged, ok := verdictsByID[v.PointID]
		if !ok {
			merged = PointVerdict{PointID: v.PointID, Verdict: VerdictUnknown, Note: "mandatory verdict missing"}
		}
		if merged.Verdict == VerdictPass && v.Verdict != VerdictPass && v.Verdict != "" {
			merged.Verdict = v.Verdict
			merged.PointID = v.PointID
		}
		switch merged.Verdict {
		case VerdictPass:
		case VerdictFail:
			reasons = append(reasons, fmt.Sprintf("mandatory point %s failed", merged.PointID))
		case VerdictUnknown, "":
			unknownIDs[merged.PointID] = true
			reasons = append(reasons, fmt.Sprintf("mandatory point %s is unknown (treated as fail)", merged.PointID))
		default:
			unknownIDs[merged.PointID] = true
			reasons = append(reasons, fmt.Sprintf("mandatory point %s has an unrecognised verdict %q (treated as fail)", merged.PointID, merged.Verdict))
		}
	}
	// Count unknowns by point across the merged evidence. Mandatory and
	// Verdicts often describe the same point; unknown non-mandatory points are
	// still escalation signals.
	for pointID, v := range verdictsByID {
		if v.Verdict == VerdictUnknown || v.Verdict == "" {
			unknownIDs[pointID] = true
		}
	}
	unknown := len(unknownIDs)
	if !in.RegressionOK {
		reasons = append(reasons, "regression suite regressed")
	}
	if !in.EfficiencyOK {
		reasons = append(reasons, "efficiency gate failed (cost grew beyond the noise band)")
	}
	if !in.Significant {
		reasons = append(reasons, "paired comparison is not significant")
	}
	out := AdmissionResult{
		Accepted:      len(reasons) == 0 && len(in.Unenforced) == 0,
		UnknownCount:  unknown,
		Reasons:       append([]string{}, reasons...),
		RejectedNovel: in.NovelRejected,
		CostKnown:     in.CostKnown,
		EfficiencyOK:  in.EfficiencyOK,
	}
	if len(in.Unenforced) > 0 {
		out.Reasons = append(out.Reasons, fmt.Sprintf("%d constraint(s) are unenforced — training must be refused, not accepted", len(in.Unenforced)))
	}
	out.Escalate = unknown > 0 || len(in.Unenforced) > 0
	return out
}

// EfficiencyGate implements condition 2: candidate cost may not exceed the
// baseline by more than tol (default 20%). The tolerance is an explicit
// constant so the "not worse" claim has a number behind it.
func EfficiencyGate(baseline, candidate float64, tol float64) bool {
	if tol <= 0 {
		tol = 0.2
	}
	if baseline <= 0 {
		return false // no baseline usage is unknown evidence, not proof of efficiency
	}
	return candidate <= baseline*(1+tol)
}

// ParseJudgeOutput decodes and validates the judge wire format. Anything the
// schema does not allow is an error: an unparseable judge is not a "pass".
func ParseJudgeOutput(raw string) (JudgeOutput, error) {
	var out JudgeOutput
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return JudgeOutput{}, fmt.Errorf("judge output is not valid JSON for the schema: %w", err)
	}
	if len(out.Points) == 0 {
		return JudgeOutput{}, fmt.Errorf("judge output has no points")
	}
	for _, p := range out.Points {
		if strings.TrimSpace(p.PointID) == "" {
			return JudgeOutput{}, fmt.Errorf("judge output has a point with no point_id")
		}
		switch p.Verdict {
		case VerdictPass, VerdictFail, VerdictUnknown:
		default:
			return JudgeOutput{}, fmt.Errorf("judge verdict %q must be pass, fail or unknown", p.Verdict)
		}
		if len(p.Evidence) == 0 {
			return JudgeOutput{}, fmt.Errorf("judge point %s has no evidence — an unevidenced verdict is not reviewable", p.PointID)
		}
	}
	return out, nil
}

// MergeVerdicts combines deterministic rule results with judge verdicts for
// the same point. check_kind decides precedence: rule wins where the platform
// computed it (a judge never overrides deterministic evidence); both requires
// rule pass AND judge pass; judge-only takes the judge. A missing verdict is
// unknown — fail-closed.
func MergeVerdicts(points []EvalPoint, rule map[string]bool, judged []PointVerdict) []PointVerdict {
	byPoint := map[string]PointVerdict{}
	for _, v := range judged {
		byPoint[v.PointID] = v
	}
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		j := byPoint[p.ID]
		switch p.CheckKind {
		case CheckRule, "":
			if pass, ok := rule[p.ID]; ok {
				out = append(out, PointVerdict{PointID: p.ID, Verdict: verdictOf(pass), Evidence: []string{"rule:" + p.CheckRef}})
			} else {
				out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictUnknown, Note: "rule result missing"})
			}
		case CheckJudge:
			if j.Verdict == "" {
				j = PointVerdict{PointID: p.ID, Verdict: VerdictUnknown, Note: "judge verdict missing"}
			}
			out = append(out, j)
		case CheckBoth:
			rp, ok := rule[p.ID]
			if !ok {
				out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictUnknown, Note: "rule result missing"})
				continue
			}
			if !rp {
				out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictFail, Evidence: []string{"rule:" + p.CheckRef}})
				continue
			}
			if j.Verdict == "" {
				out = append(out, PointVerdict{PointID: p.ID, Verdict: VerdictUnknown, Note: "rule passed but judge verdict missing"})
				continue
			}
			out = append(out, j)
		}
	}
	return out
}

func verdictOf(pass bool) string {
	if pass {
		return VerdictPass
	}
	return VerdictFail
}

// mandatoryVerdicts reports whether every mandatory point passed and how many
// unknowns the run produced (unknown counts as a failure for the boolean).
func mandatoryVerdicts(points []EvalPoint, verdicts []PointVerdict) (bool, int) {
	byPoint := map[string]PointVerdict{}
	for _, v := range verdicts {
		byPoint[v.PointID] = v
	}
	unknown := 0
	ok := true
	for _, p := range points {
		if !p.Mandatory {
			continue
		}
		v := byPoint[p.ID]
		switch v.Verdict {
		case VerdictPass:
		case VerdictUnknown, "":
			unknown++
			ok = false
		default:
			ok = false
		}
	}
	return ok, unknown
}

// PairedSignTest is the existing §12.5 semantics made explicit: count
// candidate-vs-baseline pairs where the candidate wins or loses, then a
// one-sided exact binomial (the hypothesis is "candidate is better"). Ties are ignored (they carry no directional
// evidence). Requires at least minPairs non-tied pairs; below that it cannot
// claim significance.
func PairedSignTest(wins, losses, minPairs int) (significant bool, p float64) {
	n := wins + losses
	if n < minPairs || n == 0 || wins+losses == 0 {
		return false, 1
	}
	// ONE-SIDED: the claim is directional ("the candidate improved"), so
	// P(X >= wins) is the right tail. A two-sided test would make the design's
	// own minimum (5 pairs, best case 5-0 → 0.0625) permanently unable to
	// pass, which would be a test that can never accept anything.
	if wins <= losses {
		return false, 1
	}
	tail := 0.0
	for i := wins; i <= n; i++ {
		tail += binomProb(n, i)
	}
	p = math.Min(1, tail)
	return p < 0.05, p
}

func binomProb(n, k int) float64 {
	// log-space to stay stable for larger pair counts
	return math.Exp(logChoose(n, k) - float64(n)*math.Log(2))
}

func logChoose(n, k int) float64 {
	if k < 0 || k > n {
		return math.Inf(-1)
	}
	sum := 0.0
	for i := 1; i <= k; i++ {
		sum += math.Log(float64(n-k+i)) - math.Log(float64(i))
	}
	return sum
}
