package service

// Eval training loop — RSI-SCOPE-2026-12 P1 §3.6 / D12.
//
// One round = candidate workflow version vs baseline, measured on a frozen
// suite. The state machine is enforced by where rows are written, not by
// convention:
//
//	smoke (cheap, 3 probes, no ranking)  ──fail──▶ rejected   (NO full rows)
//	   │ pass
//	   ▼
//	full  (paired, every non-smoke case, both arms)  ──▶ admitted | rejected
//
// Two properties matter more than the plumbing:
//   - smoke only eliminates. It never compares two candidates, because three
//     probes are not enough to rank anything (rsi.max_patches_per_round=2 is
//     "1 main + 1 backup", not a tournament).
//   - admission is a conjunction of booleans (Admit). There is no score to
//     trade a failing mandatory point against.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// RoundConfig carries the knobs the design pins down. Zero values resolve to
// the defaults so a caller cannot accidentally run a 1-pair comparison.
type RoundConfig struct {
	SmokeCases    int     // rsi.smoke_cases, default 3
	MinPairs      int     // rsi.min_pairs, default 5
	EfficiencyTol float64 // cost tolerance before "not worse" fails, default 0.2
}

// resolved fills the defaults AND enforces the floors/ceilings. A client may
// pass a config, so an unbounded MinPairs is an attack on the admission rule:
// min_pairs=1 turns a single paired win into "significant", and a huge
// efficiency tolerance turns "no slower than 3x" into "no slower than 100x".
// The floor is the design's floor, not a default that can be negotiated down.
func (c RoundConfig) resolved() RoundConfig {
	if c.SmokeCases <= 0 {
		c.SmokeCases = 3
	}
	if c.SmokeCases > 10 {
		c.SmokeCases = 10
	}
	if c.MinPairs < 5 {
		c.MinPairs = 5
	}
	if c.MinPairs > 50 {
		c.MinPairs = 50
	}
	if c.EfficiencyTol <= 0 {
		c.EfficiencyTol = 0.2
	}
	if c.EfficiencyTol > 1 {
		c.EfficiencyTol = 1
	}
	return c
}

// EvalRound is one measured candidate. patch_status is the loop state:
// none → smoke → full → admitted|rejected.
type EvalRound struct {
	ID                 string  `json:"id"`
	SuiteID            string  `json:"suite_id"`
	SuiteVersion       int     `json:"suite_version"`
	RoundNo            int     `json:"round_no"`
	BaselineVersionID  string  `json:"baseline_version_id"`
	CandidateVersionID string  `json:"candidate_version_id"`
	PatchStatus        string  `json:"patch_status"`
	SmokeCases         int     `json:"smoke_cases"`
	SmokePassed        int     `json:"smoke_passed"`
	PairsWins          int     `json:"pairs_wins"`
	PairsLosses        int     `json:"pairs_losses"`
	PValue             float64 `json:"p_value"`
	VerdictJSON        string  `json:"verdict_json"`
	CreatedAt          string  `json:"created_at"`
}

// RoundInput is one round's evidence. Baseline and candidate are workflow
// version ids; the suite pins what is measured.
type RoundInput struct {
	SuiteID            string
	BaselineVersionID  string
	CandidateVersionID string
	RoundNo            int
	Config             RoundConfig
	Executor           CaseExecutor
	Judge              CaseJudge
}

// RunRound executes smoke → full → admission for one candidate. It returns the
// persisted round plus the admission result (whose Reasons are the audit trail).
func (s *EvalService) RunRound(ctx context.Context, in RoundInput) (*EvalRound, AdmissionResult, error) {
	cfg := in.Config.resolved()
	var none AdmissionResult
	if in.Executor == nil || in.Judge == nil {
		return nil, none, NewValidationError("round needs both an executor and a judge")
	}
	su, err := s.GetSuite(ctx, in.SuiteID)
	if err != nil {
		return nil, none, err
	}
	if su.Status != SuiteFrozen {
		return nil, none, NewValidationError(fmt.Sprintf(
			"eval suite %s is %s: training measures a frozen version, not a draft", su.ID, su.Status))
	}
	// Executor, judge and the later proposer all read the same round direction.
	// Resolve it once here from the latest Loop task for this suite's workflow;
	// the evaluation page never asks the user to restate it on a suite.
	ctx = WithEvalDomain(ctx, su.ProjectID)
	ctx = WithIterationFocus(ctx, s.currentIterationFocus(ctx, su))
	// D8: the gate is answered before any execution, and it names every blocker.
	blocked, err := s.TrainingGate(ctx, su.ProjectID)
	if err != nil {
		return nil, none, err
	}
	if len(blocked) > 0 {
		return nil, none, &TrainingBlockedError{Constraints: blocked}
	}
	// The baseline is the version the suite pins. Letting a caller choose a
	// different one would measure the candidate against whatever baseline makes
	// it look best — the delta would stop meaning "better than the incumbent".
	if in.BaselineVersionID == "" {
		in.BaselineVersionID = su.BlueprintVersionID
	}
	if in.BaselineVersionID != su.BlueprintVersionID {
		return nil, none, NewValidationError(fmt.Sprintf(
			"baseline version %s is not the version this case set pins (%s): a round measures against its own baseline",
			in.BaselineVersionID, su.BlueprintVersionID))
	}
	if strings.TrimSpace(in.CandidateVersionID) == "" {
		return nil, none, NewFieldRequiredError("candidate_version_id")
	}
	candidate, err := s.blueprints.GetVersion(ctx, in.CandidateVersionID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, none, NewValidationError(fmt.Sprintf("candidate_version_id %q not found", in.CandidateVersionID))
		}
		return nil, none, fmt.Errorf("load candidate version: %w", err)
	}
	base, err := s.blueprints.GetVersion(ctx, in.BaselineVersionID)
	if err != nil {
		return nil, none, fmt.Errorf("load baseline version: %w", err)
	}
	if candidate.BlueprintID != base.BlueprintID {
		return nil, none, NewValidationError(fmt.Sprintf(
			"candidate version %s belongs to a different workflow (%s, expected %s)",
			in.CandidateVersionID, candidate.BlueprintID, base.BlueprintID))
	}
	cases, err := s.ListCases(ctx, su.ID)
	if err != nil {
		return nil, none, err
	}
	validated := make([]EvalCase, 0, len(cases))
	for _, c := range cases {
		if c.Status == CaseValidated {
			if !c.Holdout {
				validated = append(validated, c)
			}
		}
	}
	if len(validated) == 0 {
		return nil, none, NewValidationError("suite has no validated case — nothing to measure")
	}

	smokeSet, err := s.selectSmokeCases(ctx, su.ID, validated, cfg.SmokeCases, cfg.MinPairs)
	if err != nil {
		return nil, none, err
	}
	round, err := s.createRound(ctx, su, in)
	if err != nil {
		return nil, none, err
	}

	// --- smoke: elimination only, candidate arm only -----------------------
	smokePassed := 0
	var smokeFails []string
	for _, c := range smokeSet {
		run, passed, err := s.evalAndRecord(ctx, su, c, in.CandidateVersionID, PhaseSmoke, round, in.Executor, in.Judge)
		if err != nil {
			return nil, none, err
		}
		if passed {
			smokePassed++
		} else {
			smokeFails = append(smokeFails, fmt.Sprintf("%s (%s)", c.Title, run.Status))
		}
	}
	if smokePassed < len(smokeSet) || len(smokeFails) > 0 {
		// A8: a candidate that fails smoke produces smoke rows and NOTHING
		// else — no full runs, so its failure cannot leak into a paired claim.
		round.PatchStatus = "rejected"
		round.SmokeCases = len(smokeSet)
		round.SmokePassed = smokePassed
		round.VerdictJSON = mustJSON(map[string]any{
			"stage": "smoke",
			"reason": fmt.Sprintf("smoke failed on %d of %d case(s): %s",
				len(smokeSet)-smokePassed, len(smokeSet), strings.Join(smokeFails, ", ")),
		})
		if err := s.updateRound(ctx, round); err != nil {
			return nil, none, err
		}
		return round, AdmissionResult{Reasons: []string{"smoke stage failed"}}, nil
	}
	round.PatchStatus = "smoke"
	round.SmokeCases = len(smokeSet)
	round.SmokePassed = smokePassed
	if err := s.updateRound(ctx, round); err != nil {
		return nil, none, err
	}

	// --- full: paired comparison over every non-smoke case ------------------
	smokeIDs := map[string]bool{}
	for _, c := range smokeSet {
		smokeIDs[c.ID] = true
	}
	var paired []EvalCase
	for _, c := range validated {
		if !smokeIDs[c.ID] {
			paired = append(paired, c)
		}
	}
	result := AdmissionResult{}
	round.PatchStatus = "full"
	if len(paired) < cfg.MinPairs {
		round.PatchStatus = "rejected"
		result.Reasons = append(result.Reasons, fmt.Sprintf(
			"only %d non-smoke case(s) — a paired claim needs at least %d", len(paired), cfg.MinPairs))
		round.VerdictJSON = mustJSON(map[string]any{"stage": "full", "reasons": result.Reasons})
		if err := s.updateRound(ctx, round); err != nil {
			return nil, none, err
		}
		return round, result, nil
	}

	wins, losses, armErrors := 0, 0, 0
	regressed := false
	var baseCost, candCost float64
	var candidateVerdicts []PointVerdict
	var mandatory []PointVerdict
	var hasUsage bool
	for _, c := range paired {
		baseRun, basePassed, err := s.evalAndRecord(ctx, su, c, in.BaselineVersionID, PhaseFull, round, in.Executor, in.Judge)
		if err != nil {
			return nil, none, err
		}
		candRun, candPassed, err := s.evalAndRecord(ctx, su, c, in.CandidateVersionID, PhaseFull, round, in.Executor, in.Judge)
		if err != nil {
			return nil, none, err
		}
		baseCost += baseRun.CostUSD
		candCost += candRun.CostUSD
		hasUsage = hasUsage || baseRun.CostUSD > 0 || candRun.CostUSD > 0
		if baseRun.Status == RunError || candRun.Status == RunError {
			armErrors++
			continue
		}
		switch {
		case !basePassed && candPassed:
			wins++
		case basePassed && !candPassed:
			losses++
			if hasTag(c.DomainTags, "regression") {
				regressed = true
			}
		}
		candidateVerdicts = append(candidateVerdicts, verdictsOfRun(candRun)...)
		mandatory = append(mandatory, mandatoryOnly(c.Points, candRun)...)
	}
	significant, p := PairedSignTest(wins, losses, cfg.MinPairs)
	result = Admit(AdmissionInput{
		Verdicts:  candidateVerdicts,
		Mandatory: mandatory,
		RuleChecks: []RuleCheck{
			{Name: "no arm errored", Pass: armErrors == 0, Detail: fmt.Sprintf("%d error(s)", armErrors)},
		},
		RegressionOK: !regressed,
		EfficiencyOK: hasUsage && EfficiencyGate(baseCost, candCost, cfg.EfficiencyTol),
		CostKnown:    hasUsage,
		Significant:  significant,
	})
	if !hasUsage {
		result.Accepted = false
		for i, reason := range result.Reasons {
			if strings.Contains(reason, "efficiency gate failed") {
				result.Reasons[i] = "efficiency gate failed: no run usage was reported for either arm"
			}
		}
	}
	round.PairsWins = wins
	round.PairsLosses = losses
	round.PValue = p
	if result.Accepted {
		round.PatchStatus = "admitted"
	} else {
		round.PatchStatus = "rejected"
	}
	round.VerdictJSON = mustJSON(map[string]any{
		"stage": "full", "accepted": result.Accepted, "escalate": result.Escalate,
		"reasons": result.Reasons, "wins": wins, "losses": losses, "p": p,
	})
	if err := s.updateRound(ctx, round); err != nil {
		return nil, none, err
	}
	return round, result, nil
}

// evalAndRecord runs one arm and persists the row. passed is the platform's
// decision (all mandatory points pass, no unknown), never the runner's claim.
func (s *EvalService) evalAndRecord(ctx context.Context, su *EvalSuite, c EvalCase, versionID, phase string,
	round *EvalRound, ex CaseExecutor, judge CaseJudge) (*EvalRun, bool, error) {
	input := CaseInput{
		SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: versionID,
		SquadID: su.SquadID,
		Prompt:  c.Prompt, Attachments: c.Attachments, DomainTags: c.DomainTags,
	}
	// Baseline reuse: a published version's behaviour on a frozen case does
	// not change between rounds, so re-executing it would burn budget and
	// collide with the uniqueness constraint. Reuse the recorded row.
	if phase == PhaseFull {
		if prev, ok, err := s.reusableRun(ctx, su.ID, c.ID, versionID); err != nil {
			return nil, false, err
		} else if ok {
			passed, unknown := mandatoryVerdicts(c.Points, verdictsFromJSON(prev.JudgeJSON))
			return prev, passed && unknown == 0, nil
		}
	}
	out, err := ex.RunCase(ctx, input)
	if err != nil {
		return nil, false, fmt.Errorf("%s run for case %q (%s): %w", phase, c.Title, versionID, err)
	}
	judged, judgeErr := judge.JudgeCase(WithEvalDomain(ctx, su.ProjectID), input, out.Artifact, c.Points)
	// Rules are evaluated on the platform side and win over the judge; a
	// rule-checked point never depends on what the model says about itself.
	verdicts := mergedVerdicts(c.Points, out.Artifact, judged)
	status := RunPass
	passed, unknown := mandatoryVerdicts(c.Points, verdicts)
	if judgeErr != nil {
		status = RunError
		passed = false
	} else if !passed || unknown > 0 {
		status = RunFail
		passed = false
	}
	run, err := s.RecordRun(ctx, EvalRun{
		SuiteID: su.ID, CaseID: c.ID, BlueprintVersionID: versionID,
		Phase: phase, RepeatIdx: 0, Seed: versionID, Status: status,
		RoundNo: round.RoundNo, CostMS: out.CostMS, CostUSD: out.CostUSD,
		ResultJSON: out.Artifact, JudgeJSON: mustJSON(verdicts),
	})
	if err != nil {
		return nil, false, err
	}
	return run, passed, nil
}

// reusableRun returns an existing full-phase row for this (suite, case,
// version). Only full rows are reusable: smoke exists to probe a *new*
// candidate, and a stored smoke row would defeat its purpose.
func (s *EvalService) reusableRun(ctx context.Context, suiteID, caseID, versionID string) (*EvalRun, bool, error) {
	r := &EvalRun{}
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,suite_id,case_id,blueprint_version_id,phase,repeat_idx,round_no,seed,status,cost_ms,cost_usd,result_json,judge_json,created_at
		 FROM eval_run WHERE suite_id=? AND case_id=? AND blueprint_version_id=? AND phase=? AND repeat_idx=0 AND status <> 'error'
		 ORDER BY round_no DESC, created_at DESC, rowid DESC LIMIT 1`,
		suiteID, caseID, versionID, PhaseFull).
		Scan(&r.ID, &r.SuiteID, &r.CaseID, &r.BlueprintVersionID, &r.Phase, &r.RepeatIdx, &r.RoundNo, &r.Seed, &r.Status,
			&r.CostMS, &r.CostUSD, &r.ResultJSON, &r.JudgeJSON, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load reusable run: %w", err)
	}
	return r, true, nil
}

// verdictsFromJSON decodes the stored judge payload; a corrupt payload yields
// nil, which mandatoryVerdicts treats as unknown — fail-closed, never pass.
func verdictsFromJSON(raw string) []PointVerdict {
	var vs []PointVerdict
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &vs); err != nil {
		return nil
	}
	return vs
}

// selectSmokeCases prefers probes whose latest run failed (the "recent
// failures first" rule), then cases explicitly flagged smoke, then the rest.
// Deterministic ties keep rounds reproducible.
func (s *EvalService) selectSmokeCases(ctx context.Context, suiteID string, cases []EvalCase, n, minPairs int) ([]EvalCase, error) {
	latest := map[string]string{}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT case_id,status FROM eval_run WHERE suite_id=? ORDER BY created_at`, suiteID)
	if err != nil {
		return nil, fmt.Errorf("load smoke history: %w", err)
	}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan smoke history: %w", err)
		}
		latest[id] = status
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sorted := append([]EvalCase(nil), cases...)
	sort.SliceStable(sorted, func(i, j int) bool {
		fi := latest[sorted[i].ID] != "" && latest[sorted[i].ID] != RunPass
		fj := latest[sorted[j].ID] != "" && latest[sorted[j].ID] != RunPass
		if fi != fj {
			return fi
		}
		if sorted[i].Smoke != sorted[j].Smoke {
			return sorted[i].Smoke
		}
		return sorted[i].ID < sorted[j].ID
	})
	if n > len(sorted) {
		n = len(sorted)
	}
	maxSmoke := len(sorted) - minPairs
	if maxSmoke < 0 {
		maxSmoke = 0
	}
	if n > maxSmoke {
		n = maxSmoke
	}
	return sorted[:n], nil
}

func (s *EvalService) createRound(ctx context.Context, su *EvalSuite, in RoundInput) (*EvalRound, error) {
	roundNo := in.RoundNo
	if roundNo <= 0 {
		var max sql.NullInt64
		if err := s.st.DB().QueryRowContext(ctx,
			`SELECT MAX(round_no) FROM eval_round WHERE suite_id=?`, su.ID).Scan(&max); err != nil {
			return nil, fmt.Errorf("next round number: %w", err)
		}
		roundNo = int(max.Int64) + 1
	}
	r := &EvalRound{
		ID: newID(), SuiteID: su.ID, SuiteVersion: su.Version, RoundNo: roundNo,
		BaselineVersionID: in.BaselineVersionID, CandidateVersionID: in.CandidateVersionID,
		PatchStatus: "none", PValue: 1, VerdictJSON: "{}", CreatedAt: nowRFC3339(),
	}
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO eval_round (id,suite_id,suite_version,round_no,baseline_version_id,candidate_version_id,
		 patch_status,smoke_cases,smoke_passed,pairs_wins,pairs_losses,p_value,verdict_json,created_at)
		 VALUES (?,?,?,?,?,?,?,0,0,0,0,1,'{}',?)`,
		r.ID, r.SuiteID, r.SuiteVersion, r.RoundNo, r.BaselineVersionID, r.CandidateVersionID,
		r.PatchStatus, r.CreatedAt); err != nil {
		return nil, fmt.Errorf("create eval round: %w", err)
	}
	return r, nil
}

func (s *EvalService) updateRound(ctx context.Context, r *EvalRound) error {
	_, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_round SET patch_status=?, smoke_cases=?, smoke_passed=?, pairs_wins=?, pairs_losses=?,
		 p_value=?, verdict_json=? WHERE id=?`,
		r.PatchStatus, r.SmokeCases, r.SmokePassed, r.PairsWins, r.PairsLosses, r.PValue, r.VerdictJSON, r.ID)
	if err != nil {
		return fmt.Errorf("update eval round: %w", err)
	}
	return nil
}

// GetRound loads one round.
func (s *EvalService) GetRound(ctx context.Context, id string) (*EvalRound, error) {
	var r EvalRound
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,suite_id,suite_version,round_no,baseline_version_id,candidate_version_id,patch_status,
		 smoke_cases,smoke_passed,pairs_wins,pairs_losses,p_value,verdict_json,created_at
		 FROM eval_round WHERE id=?`, id).Scan(
		&r.ID, &r.SuiteID, &r.SuiteVersion, &r.RoundNo, &r.BaselineVersionID, &r.CandidateVersionID,
		&r.PatchStatus, &r.SmokeCases, &r.SmokePassed, &r.PairsWins, &r.PairsLosses, &r.PValue,
		&r.VerdictJSON, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get eval round: %w", err)
	}
	return &r, nil
}

// ListRounds returns a suite's rounds, newest first.
func (s *EvalService) ListRounds(ctx context.Context, suiteID string) ([]EvalRound, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,suite_id,suite_version,round_no,baseline_version_id,candidate_version_id,patch_status,
		 smoke_cases,smoke_passed,pairs_wins,pairs_losses,p_value,verdict_json,created_at
		 FROM eval_round WHERE suite_id=? ORDER BY round_no DESC`, suiteID)
	if err != nil {
		return nil, fmt.Errorf("list eval rounds: %w", err)
	}
	defer rows.Close()
	out := []EvalRound{}
	for rows.Next() {
		var r EvalRound
		if err := rows.Scan(&r.ID, &r.SuiteID, &r.SuiteVersion, &r.RoundNo, &r.BaselineVersionID,
			&r.CandidateVersionID, &r.PatchStatus, &r.SmokeCases, &r.SmokePassed, &r.PairsWins,
			&r.PairsLosses, &r.PValue, &r.VerdictJSON, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan eval round: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func verdictsOfRun(r *EvalRun) []PointVerdict {
	var out []PointVerdict
	if r == nil || r.JudgeJSON == "" {
		return out
	}
	_ = json.Unmarshal([]byte(r.JudgeJSON), &out)
	return out
}

func mandatoryOnly(points []EvalPoint, r *EvalRun) []PointVerdict {
	byPoint := map[string]PointVerdict{}
	for _, v := range verdictsOfRun(r) {
		byPoint[v.PointID] = v
	}
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		if p.Mandatory {
			v, ok := byPoint[p.ID]
			if !ok {
				v = PointVerdict{PointID: p.ID, Verdict: VerdictUnknown, Note: "judge verdict missing"}
			}
			out = append(out, v)
		}
	}
	return out
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
