package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// RSIPatch is the only thing a proposer agent may hand the platform: a closed
// set of structural edits plus two declarative claims. The agent never names a
// version, never chooses a base, never publishes. Everything that decides
// "which content becomes a version" stays on this side of the line.
//
// Ops are the same enum as blueprint proposals (add_node|update_node|
// delete_node|add_edge|delete_edge) — reusing applyBlueprintPatches is the
// whole point: one validator, one error vocabulary, no second dialect for
// machine-proposed edits to learn.
type RSIPatch struct {
	Ops            []BlueprintPatch `json:"ops"`
	ExpectedEffect string           `json:"expected_effect"`
	RetestPlan     string           `json:"retest_plan"`
}

// PatchRole distinguishes the main candidate from the single backup the
// design allows (rsi.max_patches_per_round, default 2 = 1 main + 1 backup).
type PatchRole string

const (
	PatchMain   PatchRole = "main"
	PatchBackup PatchRole = "backup"
)

// StagedPatch is a proposal that survived platform validation and now exists
// as a draft blueprint version. RejectedReason is set instead when it did not:
// staging never throws away the "why", because a silently dropped proposal is
// indistinguishable from a lost one.
type StagedPatch struct {
	Role           PatchRole `json:"role"`
	Ops            int       `json:"ops"`
	ExpectedEffect string    `json:"expected_effect"`
	RetestPlan     string    `json:"retest_plan"`
	VersionID      string    `json:"version_id,omitempty"`
	RejectedReason string    `json:"rejected_reason,omitempty"`
}

// errPatchRejected wraps a structural/validation refusal so callers can tell
// "the proposer was wrong" from "the platform broke".
var errPatchRejected = errors.New("patch rejected")

func patchRejected(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errPatchRejected, fmt.Sprintf(format, args...))
}

// StageCandidate validates one patch against the suite's pinned version and,
// on success, materialises it as a draft version. Nothing is published: the
// draft is the subject a training round compares, and a human still owns the
// release (D5).
func (s *EvalService) StageCandidate(ctx context.Context, suiteID, baseVersionID string, patch RSIPatch, role PatchRole) (*StagedPatch, error) {
	if role != PatchMain && role != PatchBackup {
		return nil, NewValidationError(`role must be "main" or "backup"`)
	}
	if len(patch.Ops) == 0 {
		return nil, patchRejected("a patch carries at least one op")
	}
	if strings.TrimSpace(patch.ExpectedEffect) == "" {
		return nil, patchRejected("expected_effect is required — a patch without a claimed effect cannot be falsified")
	}
	if strings.TrimSpace(patch.RetestPlan) == "" {
		return nil, patchRejected("retest_plan is required — say which cases would show the effect")
	}

	su, err := s.GetSuite(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	if su.Status != SuiteFrozen {
		return nil, NewValidationError("a case set must be frozen before patches can be staged against it")
	}
	base, err := s.blueprints.getVersion(ctx, baseVersionID)
	if err != nil {
		return nil, err
	}
	if base.Status != "published" {
		return nil, NewValidationError("base version must be published — draft-on-draft edits are not a comparable subject")
	}
	// The suite pins what "the current workflow" means. Staging against any
	// other version would compare a candidate to a baseline nobody measured.
	if su.BlueprintVersionID != "" && base.ID != su.BlueprintVersionID {
		return nil, patchRejected("base version %s is not the version this case set pins (%s)", shortID(base.ID), shortID(su.BlueprintVersionID))
	}

	content, g, err := s.blueprints.patchedContent(ctx, base, patch.Ops)
	if err != nil {
		return nil, patchRejected("%v", err)
	}
	// V7: the acceptance level is the project's, and it is checked at the same
	// moment the patch becomes a version — a hootl project cannot be handed a
	// gate-bearing candidate by a well-meaning proposer.
	level, _, err := effectiveDomainLevel(ctx, s.st.DB(), su.ProjectID)
	if err != nil {
		return nil, err
	}
	if problems := ValidateAgainstAcceptance(g, level); len(problems) > 0 {
		return nil, patchRejected("%s", strings.Join(problems, "; "))
	}

	draft, err := s.blueprints.NewDraft(ctx, base.BlueprintID, fmt.Sprintf("rsi: %s patch staged from %s", role, shortID(base.ID)))
	if err != nil {
		return nil, err
	}
	if _, err := s.blueprints.UpdateDraft(ctx, draft.ID, content); err != nil {
		// A half-created draft is worse than none: delete it so the version
		// numbering has no holes with unknown content.
		if derr := s.blueprints.DeleteVersion(ctx, draft.ID); derr != nil {
			return nil, fmt.Errorf("%v (and cleanup of draft %s failed: %v)", err, shortID(draft.ID), derr)
		}
		return nil, patchRejected("%v", err)
	}
	return &StagedPatch{
		Role:           role,
		Ops:            len(patch.Ops),
		ExpectedEffect: patch.ExpectedEffect,
		RetestPlan:     patch.RetestPlan,
		VersionID:      draft.ID,
	}, nil
}

// StageCandidates applies the round's budget rule: at most rsi.max_patches_per_round
// candidates (default 2), one main plus at most one backup. The main must
// validate or the round cannot start — a backup exists to rescue a round whose
// main is *rejected by admission*, never to paper over a structurally illegal
// proposal.
func (s *EvalService) StageCandidates(ctx context.Context, suiteID, baseVersionID string, patches []RSIPatch) ([]StagedPatch, error) {
	limit := s.maxPatchesPerRound(ctx)
	if len(patches) == 0 {
		return nil, NewValidationError("at least one patch is required")
	}
	if len(patches) > limit {
		// Truncation is deliberate and visible: dropping the tail beats
		// pretending every proposal was tried.
		patches = patches[:limit]
	}
	out := make([]StagedPatch, 0, len(patches))
	for i, p := range patches {
		role := PatchMain
		if i > 0 {
			role = PatchBackup
		}
		staged, err := s.StageCandidate(ctx, suiteID, baseVersionID, p, role)
		if err != nil {
			if role == PatchMain {
				return nil, err
			}
			out = append(out, StagedPatch{
				Role:           role,
				Ops:            len(p.Ops),
				ExpectedEffect: p.ExpectedEffect,
				RetestPlan:     p.RetestPlan,
				RejectedReason: err.Error(),
			})
			continue
		}
		out = append(out, *staged)
	}
	return out, nil
}

// maxPatchesPerRound reads rsi.max_patches_per_round (1-3). Anything outside
// the range falls back to the design default instead of honouring a typo: a
// mis-set 0 must not silently disable backups, and 99 must not turn a round
// into a sweep.
func (s *EvalService) maxPatchesPerRound(ctx context.Context) int {
	const designDefault = 2
	var raw string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT value FROM app_settings WHERE key='rsi.max_patches_per_round'`).Scan(&raw); err != nil {
		return designDefault
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 3 {
		return designDefault
	}
	return n
}

// PatchRoundInput is one round driven by proposer patches: the platform stages
// them, then measures the main candidate and — only if admission rejects it —
// the backup.
type PatchRoundInput struct {
	SuiteID           string
	BaseVersionID     string // published version the patches apply to (defaults to the suite's pin)
	BaselineVersionID string // measured baseline (defaults to BaseVersionID)
	Patches           []RSIPatch
	Config            RoundConfig
	Executor          CaseExecutor
	Judge             CaseJudge
}

// PatchRoundOutcome is the whole round, including the backup decision trail.
type PatchRoundOutcome struct {
	Staged        []StagedPatch
	BaselineID    string
	Main          *EvalRound
	MainResult    AdmissionResult
	Backup        *EvalRound
	BackupResult  AdmissionResult
	AdmittedPatch PatchRole
}

// RunStagedRound measures one already-staged candidate. Exposed separately so
// callers that manage their own staging (or resume a stored draft) do not have
// to re-run the proposer.
func (s *EvalService) RunStagedRound(ctx context.Context, suiteID, baselineVersionID string, staged StagedPatch, cfg RoundConfig, ex CaseExecutor, judge CaseJudge) (*EvalRound, AdmissionResult, error) {
	if staged.VersionID == "" {
		return nil, AdmissionResult{}, NewValidationError("cannot run a staged patch that has no version id")
	}
	return s.RunRound(ctx, RoundInput{
		SuiteID:            suiteID,
		BaselineVersionID:  baselineVersionID,
		CandidateVersionID: staged.VersionID,
		Config:             cfg,
		Executor:           ex,
		Judge:              judge,
	})
}

// RunPatchRound stages the proposer's patches and runs the round with the
// design's rescue rule: the backup is measured only when the main candidate was
// structurally valid but lost at admission. A main that fails validation is a
// proposer error, not a failed experiment, and it does not burn a backup run.
func (s *EvalService) RunPatchRound(ctx context.Context, in PatchRoundInput) (*PatchRoundOutcome, error) {
	if in.Executor == nil || in.Judge == nil {
		return nil, NewValidationError("round needs both an executor and a judge")
	}
	su, err := s.GetSuite(ctx, in.SuiteID)
	if err != nil {
		return nil, err
	}
	baseID := in.BaseVersionID
	if baseID == "" {
		baseID = su.BlueprintVersionID
	}
	if baseID == "" {
		return nil, NewValidationError("the case set does not pin a workflow version; pass base_version_id")
	}
	baseline := in.BaselineVersionID
	if baseline == "" {
		baseline = baseID
	}
	staged, err := s.StageCandidates(ctx, in.SuiteID, baseID, in.Patches)
	if err != nil {
		return nil, err
	}
	out := &PatchRoundOutcome{Staged: staged, BaselineID: baseline}
	main := staged[0]
	if main.VersionID == "" {
		return nil, NewValidationError(fmt.Sprintf("the main patch was refused: %s", main.RejectedReason))
	}
	out.Main, out.MainResult, err = s.RunStagedRound(ctx, in.SuiteID, baseline, main, in.Config, in.Executor, in.Judge)
	if err != nil {
		return nil, err
	}
	if out.MainResult.Accepted {
		out.AdmittedPatch = PatchMain
		return out, nil
	}
	if len(staged) < 2 || staged[1].VersionID == "" {
		return out, nil
	}
	out.Backup, out.BackupResult, err = s.RunStagedRound(ctx, in.SuiteID, baseline, staged[1], in.Config, in.Executor, in.Judge)
	if err != nil {
		return nil, err
	}
	if out.BackupResult.Accepted {
		out.AdmittedPatch = PatchBackup
	}
	return out, nil
}
