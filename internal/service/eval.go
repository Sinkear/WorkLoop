package service

// Eval suites — RSI-SCOPE-2026-12 P1 §3.1/§3.2.
//
// A suite is a VERSION, not a mutable container: freezing locks the case set
// behind a content hash (same construction as blueprint_version.content_hash).
// Any change opens version+1 as a new row, so a stored eval_run always points
// at the exact cases that produced it — "cross-version scores are not
// comparable" is then a fact the data enforces, not a convention.
//
// Generate-only-drafts is structural: this service refuses to touch a frozen
// suite, and a case only becomes selectable after the two-sided validation
// (reference implementation passes / degraded variant fails).

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// Suite/case/run status vocabularies. Kept as strings (the DB is the enum)
// so a future phase can add a state without a migration.
const (
	SuiteDraft   = "draft"
	SuiteFrozen  = "frozen"
	SuiteRetired = "retired"

	CaseDraft     = "draft"
	CaseValidated = "validated"
	CaseRejected  = "rejected"

	RunPass  = "pass"
	RunFail  = "fail"
	RunError = "error"

	PhaseSmoke = "smoke"
	PhaseFull  = "full"

	PointFunctional = "functional"
	PointConstraint = "constraint"
	PointEfficiency = "efficiency"

	CheckRule  = "rule"
	CheckJudge = "judge"
	CheckBoth  = "both"

	VerdictPass    = "pass"
	VerdictFail    = "fail"
	VerdictUnknown = "unknown"
)

// EvalSuite is one version of a case set.
type EvalSuite struct {
	ID                 string `json:"id"`
	ProjectID          string `json:"project_id"`
	SquadID            string `json:"squad_id"`
	BlueprintID        string `json:"blueprint_id"`
	BlueprintVersionID string `json:"blueprint_version_id"`
	Version            int    `json:"version"`
	Source             string `json:"source"`
	Status             string `json:"status"`
	CaseCount          int    `json:"case_count"`
	ContentHash        string `json:"content_hash"`
	CreatedAt          string `json:"created_at"`
	FrozenAt           string `json:"frozen_at"`
}

// EvalCase is one probe with its rubric.
type EvalCase struct {
	ID             string      `json:"id"`
	SuiteID        string      `json:"suite_id"`
	Title          string      `json:"title"`
	Prompt         string      `json:"prompt"`
	Attachments    []string    `json:"attachments"`
	DomainTags     []string    `json:"domain_tags"`
	Smoke          bool        `json:"smoke"`
	Holdout        bool        `json:"holdout"`
	Status         string      `json:"status"`
	ValidationJSON string      `json:"validation_json"`
	CreatedAt      string      `json:"created_at"`
	Points         []EvalPoint `json:"points"`
}

// EvalPoint is one checkable claim. EvidenceHint is required: without a place
// to look, a "point" is an opinion and cannot be reviewed.
type EvalPoint struct {
	ID           string `json:"id"`
	CaseID       string `json:"case_id"`
	Kind         string `json:"kind"`
	Text         string `json:"text"`
	Mandatory    bool   `json:"mandatory"`
	CheckKind    string `json:"check_kind"`
	CheckRef     string `json:"check_ref"`
	EvidenceHint string `json:"evidence_hint"`
}

// PointVerdict is the ONLY judgement shape the platform understands. There is
// deliberately no score and no total: a weighted sum would let a bad mandatory
// functional point hide behind three easy ones.
type PointVerdict struct {
	PointID  string   `json:"point_id"`
	Verdict  string   `json:"verdict"` // pass|fail|unknown
	Evidence []string `json:"evidence"`
	Note     string   `json:"note,omitempty"`
}

// JudgeOutput is the judge agent's wire format, JSON-schema-shaped: an object
// with one array and no aggregates.
type JudgeOutput struct {
	Points []PointVerdict `json:"points"`
}

// EvalRun is one case execution against one workflow version.
type EvalRun struct {
	ID                 string  `json:"id"`
	SuiteID            string  `json:"suite_id"`
	CaseID             string  `json:"case_id"`
	BlueprintVersionID string  `json:"blueprint_version_id"`
	Phase              string  `json:"phase"`
	RepeatIdx          int     `json:"repeat_idx"`
	RoundNo            int     `json:"round_no"`
	Seed               string  `json:"seed"`
	Status             string  `json:"status"`
	CostMS             int64   `json:"cost_ms"`
	CostUSD            float64 `json:"cost_usd"`
	ResultJSON         string  `json:"result_json"`
	JudgeJSON          string  `json:"judge_json"`
	CreatedAt          string  `json:"created_at"`
}

// CaseInput is everything the RUNNER is allowed to see about a probe. There
// is deliberately no Points field: the rubric must never reach the executor,
// otherwise the agent under test can read its own answer key (A7). Judges get
// the rubric through CaseJudge, which cannot execute anything.
type CaseInput struct {
	SuiteID            string
	CaseID             string
	BlueprintVersionID string
	// SquadID is the suite's owning squad. A probe measures that squad's
	// workflow, so the goal it creates must be owned by the squad too —
	// otherwise the workflow-ownership guard rejects the pin.
	SquadID     string
	Prompt      string
	Attachments []string
	DomainTags  []string
	Degraded    bool // only set by two-sided validation
}

// CaseOutput is the runner's artifact plus its cost ledger. Status is advisory:
// whether the case passed is decided by rule checks and the judge, never by the
// runner's own claim.
type CaseOutput struct {
	Artifact string
	CostMS   int64
	CostUSD  float64
}

// CaseExecutor runs a probe. It is the only thing that touches the workflow.
type CaseExecutor interface {
	RunCase(ctx context.Context, in CaseInput) (CaseOutput, error)
}

// CaseJudge reads an artifact against a rubric and returns per-point verdicts.
// It returns no score, no total, no verdict — see JudgeOutput.
type CaseJudge interface {
	JudgeCase(ctx context.Context, in CaseInput, artifact string, points []EvalPoint) ([]PointVerdict, error)
}

// EvalService owns suites, cases, points, constraints and run rows.
type EvalService struct {
	st         *store.Store
	bus        *events.Bus
	blueprints *BlueprintService
	suiteLocks sync.Map
}

// NewEvalService builds the service.
func NewEvalService(st *store.Store, bus *events.Bus) *EvalService {
	return &EvalService{st: st, bus: bus, blueprints: NewBlueprintService(st, bus)}
}

func (s *EvalService) lockSuite(suiteID string) func() {
	locked, _ := s.suiteLocks.LoadOrStore(suiteID, &sync.Mutex{})
	lock := locked.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

// CreateSuite opens a new draft. Version 0 means "next version for this
// (domain, blueprint)" — the first is 1; a change after freezing opens 2.
//
// A suite follows the squad that owns its pinned workflow. Callers may pass
// squad_id explicitly (the UI does) to make the binding visible in the API;
// the server still derives it from the workflow and refuses a mismatch. When
// the caller omits project_id, a squad with exactly one project fills it in.
func (s *EvalService) CreateSuite(ctx context.Context, su EvalSuite) (*EvalSuite, error) {
	if su.Source == "" {
		su.Source = "conversation"
	}
	if su.Source != "conversation" && su.Source != "history" {
		return nil, NewValidationError("source must be conversation or history")
	}
	// Validating a cascade against "whatever is published now" would make the
	// same rubric pass today and fail tomorrow. A suite pins the version it is
	// built and measured against; a new version means a new suite version.
	if su.BlueprintVersionID == "" {
		return nil, NewFieldRequiredError("blueprint_version_id")
	}
	// The pin must exist (otherwise the suite is born dead) and, when a
	// blueprint id was given, belong to it. The version's own blueprint and
	// owning squad are derived so those columns cannot disagree.
	var pinnedBlueprint, pinnedSquad string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT bv.blueprint_id, COALESCE(b.squad_id,'')
		   FROM blueprint_version bv JOIN blueprint b ON b.id=bv.blueprint_id
		  WHERE bv.id=?`, su.BlueprintVersionID).Scan(&pinnedBlueprint, &pinnedSquad); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, NewValidationError(fmt.Sprintf("blueprint version %q does not exist", su.BlueprintVersionID))
		}
		return nil, fmt.Errorf("check blueprint version: %w", err)
	}
	if su.BlueprintID != "" && su.BlueprintID != pinnedBlueprint {
		return nil, NewValidationError(fmt.Sprintf(
			"blueprint version %s belongs to blueprint %s, not %s", su.BlueprintVersionID, pinnedBlueprint, su.BlueprintID))
	}
	su.BlueprintID = pinnedBlueprint
	if su.SquadID != "" && su.SquadID != pinnedSquad {
		if pinnedSquad == "" {
			return nil, NewValidationError(fmt.Sprintf(
				"blueprint %s has no owning squad; bind it to a squad before creating an eval suite", su.BlueprintID))
		}
		return nil, NewValidationError(fmt.Sprintf(
			"blueprint version %s belongs to squad %s, not %s", su.BlueprintVersionID, pinnedSquad, su.SquadID))
	}
	su.SquadID = pinnedSquad
	if su.SquadID != "" {
		if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM squad WHERE id=?`, su.SquadID, "squad"); err != nil {
			return nil, err
		}
	}
	if su.ProjectID == "" {
		dom, err := s.resolveSquadProject(ctx, su.SquadID)
		if err != nil {
			return nil, err
		}
		su.ProjectID = dom
	}
	if su.ProjectID == "" {
		return nil, NewFieldRequiredError("project_id")
	}
	if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM domain WHERE id=?`, su.ProjectID, "domain"); err != nil {
		return nil, err
	}
	if su.Version <= 0 {
		next, err := s.nextSuiteVersion(ctx, su.ProjectID, su.BlueprintID)
		if err != nil {
			return nil, err
		}
		su.Version = next
	}
	su.ID = newID()
	su.Status = SuiteDraft
	su.CaseCount = 0
	su.ContentHash = ""
	su.CreatedAt = nowRFC3339()
	// Version numbers are computed, not reserved: two concurrent creates can
	// pick the same one. Retry on the unique conflict instead of failing the
	// second caller (three attempts is far beyond any real contention).
	for attempt := 0; ; attempt++ {
		_, err := s.st.DB().ExecContext(ctx,
			`INSERT INTO eval_suite (id,project_id,squad_id,blueprint_id,blueprint_version_id,version,source,status,case_count,content_hash,created_at,frozen_at)
			 VALUES (?,?,?,?,?,?,?,?,0,'',?,'')`,
			su.ID, su.ProjectID, su.SquadID, su.BlueprintID, su.BlueprintVersionID, su.Version, su.Source, su.Status, su.CreatedAt)
		if err == nil {
			return &su, nil
		}
		if attempt >= 2 || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, fmt.Errorf("create eval suite: %w", err)
		}
		next, nerr := s.nextSuiteVersion(ctx, su.ProjectID, su.BlueprintID)
		if nerr != nil {
			return nil, nerr
		}
		su.Version = next
	}
}

// resolveSquadProject returns the squad's project when the membership is
// unambiguous. Zero or multiple projects require the caller to choose.
func (s *EvalService) resolveSquadProject(ctx context.Context, squadID string) (string, error) {
	if squadID == "" {
		return "", nil
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT project_id FROM project_squad WHERE squad_id=? ORDER BY created_at LIMIT 2`, squadID)
	if err != nil {
		return "", fmt.Errorf("resolve squad project: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(out) == 1 {
		return out[0], nil
	}
	return "", nil
}

// GetSuite loads a suite with its cases (drafts included, points attached).
func (s *EvalService) GetSuite(ctx context.Context, id string) (*EvalSuite, error) {
	var su EvalSuite
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,project_id,squad_id,blueprint_id,blueprint_version_id,version,source,status,case_count,content_hash,created_at,frozen_at
		 FROM eval_suite WHERE id=?`, id).Scan(
		&su.ID, &su.ProjectID, &su.SquadID, &su.BlueprintID, &su.BlueprintVersionID, &su.Version, &su.Source, &su.Status,
		&su.CaseCount, &su.ContentHash, &su.CreatedAt, &su.FrozenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get eval suite: %w", err)
	}
	return &su, nil
}

// ListSuites returns suites newest first. Empty filters mean "all", matching
// the eval page's default view (no project/squad gate). squadID is the primary
// grouping axis; projectID remains an optional project filter.
func (s *EvalService) ListSuites(ctx context.Context, projectID, squadID string) ([]EvalSuite, error) {
	q := `SELECT id,project_id,squad_id,blueprint_id,blueprint_version_id,version,source,status,case_count,content_hash,created_at,frozen_at
	        FROM eval_suite`
	args := []any{}
	var where []string
	if projectID != "" {
		where = append(where, "project_id=?")
		args = append(args, projectID)
	}
	if squadID != "" {
		where = append(where, "squad_id=?")
		args = append(args, squadID)
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC, version DESC`
	rows, err := s.st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list eval suites: %w", err)
	}
	defer rows.Close()
	out := []EvalSuite{}
	for rows.Next() {
		var su EvalSuite
		if err := rows.Scan(&su.ID, &su.ProjectID, &su.SquadID, &su.BlueprintID, &su.BlueprintVersionID, &su.Version, &su.Source,
			&su.Status, &su.CaseCount, &su.ContentHash, &su.CreatedAt, &su.FrozenAt); err != nil {
			return nil, fmt.Errorf("scan eval suite: %w", err)
		}
		out = append(out, su)
	}
	return out, rows.Err()
}

// ListCases returns a suite's cases with points, in creation order.
func (s *EvalService) ListCases(ctx context.Context, suiteID string) ([]EvalCase, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,suite_id,title,prompt,attachments_json,domain_tags_json,smoke,holdout,status,validation_json,created_at
		 FROM eval_case WHERE suite_id=? ORDER BY created_at, id`, suiteID)
	if err != nil {
		return nil, fmt.Errorf("list eval cases: %w", err)
	}
	var out []EvalCase
	for rows.Next() {
		var c EvalCase
		var att, tags string
		if err := rows.Scan(&c.ID, &c.SuiteID, &c.Title, &c.Prompt, &att, &tags,
			&c.Smoke, &c.Holdout, &c.Status, &c.ValidationJSON, &c.CreatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan eval case: %w", err)
		}
		json.Unmarshal([]byte(att), &c.Attachments)
		json.Unmarshal([]byte(tags), &c.DomainTags)
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		pts, err := s.listPoints(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Points = pts
	}
	return out, nil
}

func (s *EvalService) listPoints(ctx context.Context, caseID string) ([]EvalPoint, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,case_id,kind,text,mandatory,check_kind,check_ref,evidence_hint
		 FROM eval_point WHERE case_id=? ORDER BY id`, caseID)
	if err != nil {
		return nil, fmt.Errorf("list eval points: %w", err)
	}
	defer rows.Close()
	out := []EvalPoint{}
	for rows.Next() {
		var p EvalPoint
		if err := rows.Scan(&p.ID, &p.CaseID, &p.Kind, &p.Text, &p.Mandatory, &p.CheckKind, &p.CheckRef, &p.EvidenceHint); err != nil {
			return nil, fmt.Errorf("scan eval point: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *EvalService) requireDraftSuite(ctx context.Context, suiteID string) (*EvalSuite, error) {
	su, err := s.GetSuite(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	if su.Status != SuiteDraft {
		return nil, NewSuiteChangedError(fmt.Sprintf(
			"eval suite %s is %s and immutable: a frozen suite is a version — open version %d instead of editing it",
			su.ID, su.Status, su.Version+1))
	}
	return su, nil
}

// AddCase appends a draft case (with points) to a draft suite. A case is born
// draft/unvalidated: only ValidateCase can promote it.
func (s *EvalService) AddCase(ctx context.Context, suiteID string, c EvalCase) (*EvalCase, error) {
	unlock := s.lockSuite(suiteID)
	defer unlock()
	if _, err := s.requireDraftSuite(ctx, suiteID); err != nil {
		return nil, err
	}
	if err := validateNewCase(c); err != nil {
		return nil, err
	}
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("add eval case: %w", err)
	}
	defer tx.Rollback()
	added, err := addCaseTx(ctx, tx, suiteID, c)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &added, nil
}

// validateNewCase is the write contract shared by manual and agent-authored
// cases: a probe with no rubric, an unparseable rule ref, or an empty evidence
// hint never reaches the database.
func validateNewCase(c EvalCase) error {
	if strings.TrimSpace(c.Title) == "" {
		return NewFieldRequiredError("title")
	}
	if strings.TrimSpace(c.Prompt) == "" {
		return NewFieldRequiredError("prompt")
	}
	if len(c.Points) == 0 {
		return NewValidationError("an eval case needs at least one point — a probe with no rubric cannot fail")
	}
	for _, p := range c.Points {
		if err := validatePoint(p); err != nil {
			return err
		}
	}
	return nil
}

func addCaseTx(ctx context.Context, tx *sql.Tx, suiteID string, c EvalCase) (EvalCase, error) {
	c.ID = newID()
	c.SuiteID = suiteID
	c.Status = CaseDraft
	c.ValidationJSON = "{}"
	c.CreatedAt = nowRFC3339()
	att, _ := json.Marshal(nonNil(c.Attachments))
	tags, _ := json.Marshal(nonNil(c.DomainTags))
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO eval_case (id,suite_id,title,prompt,attachments_json,domain_tags_json,smoke,holdout,status,validation_json,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.SuiteID, c.Title, c.Prompt, string(att), string(tags), c.Smoke, c.Holdout,
		c.Status, c.ValidationJSON, c.CreatedAt); err != nil {
		return EvalCase{}, fmt.Errorf("add eval case: %w", err)
	}
	for i := range c.Points {
		p := &c.Points[i]
		p.ID = newID()
		p.CaseID = c.ID
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO eval_point (id,case_id,kind,text,mandatory,check_kind,check_ref,evidence_hint)
			 VALUES (?,?,?,?,?,?,?,?)`,
			p.ID, p.CaseID, p.Kind, p.Text, p.Mandatory, p.CheckKind, p.CheckRef, p.EvidenceHint); err != nil {
			return EvalCase{}, fmt.Errorf("add eval point: %w", err)
		}
	}
	return c, nil
}

func validatePoint(p EvalPoint) error {
	switch p.Kind {
	case PointFunctional, PointConstraint, PointEfficiency:
	default:
		return NewValidationError("point.kind must be functional, constraint or efficiency")
	}
	switch p.CheckKind {
	case "":
	case CheckRule, CheckJudge, CheckBoth:
	default:
		return NewValidationError("point.check_kind must be rule, judge or both")
	}
	if strings.TrimSpace(p.Text) == "" {
		return NewValidationError("point.text is required — the judge is asked exactly this")
	}
	if strings.TrimSpace(p.EvidenceHint) == "" {
		return NewValidationError("point.evidence_hint is required — a point with no place to look cannot be reviewed")
	}
	if p.CheckKind == CheckRule || p.CheckKind == CheckBoth || p.CheckKind == "" {
		if strings.TrimSpace(p.CheckRef) == "" {
			return NewValidationError("point.check_ref is required for rule-checked points")
		}
		// Parse now, not mid-round: a rubric that cannot be evaluated is a
		// rubric bug, and discovering it after paying for a run is worse.
		if problem := CheckRefProblem(p.CheckKind, p.CheckRef); problem != "" {
			return NewValidationError(fmt.Sprintf("point.check_ref %q: %s", p.CheckRef, problem))
		}
	}
	return nil
}

// CaseFailure is one reason a two-sided validation rejected a case.
type CaseFailure struct {
	CaseID string   `json:"case_id"`
	Reason string   `json:"reason"`
	Detail []string `json:"detail"`
}

// ValidateCase runs the two-sided check: the reference implementation must
// satisfy every mandatory point, and the degraded variant must fail at least
// one mandatory point. A rubric that accepts both, or one that fails only a
// non-mandatory point, is not measuring anything that admission will enforce,
// so the case is rejected (kept with the reason, never silently dropped).
func (s *EvalService) ValidateCase(ctx context.Context, caseID string, ex CaseExecutor, judge CaseJudge) (*EvalCase, []CaseFailure, error) {
	var c EvalCase
	var att, tags sql.NullString
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,suite_id,title,prompt,attachments_json,domain_tags_json,smoke,holdout,status,validation_json,created_at
		 FROM eval_case WHERE id=?`, caseID).Scan(
		&c.ID, &c.SuiteID, &c.Title, &c.Prompt, &att, &tags, &c.Smoke, &c.Holdout,
		&c.Status, &c.ValidationJSON, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get eval case: %w", err)
	}
	unlock := s.lockSuite(c.SuiteID)
	defer unlock()
	su, err := s.GetSuite(ctx, c.SuiteID)
	if err != nil {
		return nil, nil, err
	}
	// The suite's project must travel with the evaluation calls: executor and
	// judge both create goals inside it, and a missing stamp would default them
	// to hitl (or fail outright).
	ctx = WithEvalDomain(ctx, su.ProjectID)
	if su.Status != SuiteDraft {
		return nil, nil, NewValidationError(fmt.Sprintf("eval suite %s is %s: cases cannot be re-validated inside a frozen version", su.ID, su.Status))
	}
	pts, err := s.listPoints(ctx, c.ID)
	if err != nil {
		return nil, nil, err
	}
	c.Points = pts

	base := CaseInput{
		SuiteID: c.SuiteID, CaseID: c.ID, BlueprintVersionID: su.BlueprintVersionID,
		SquadID: su.SquadID,
		Prompt:  c.Prompt, Attachments: c.Attachments, DomainTags: c.DomainTags,
	}
	ref, err := ex.RunCase(ctx, base)
	if err != nil {
		return nil, nil, fmt.Errorf("reference run for case %s: %w", c.ID, err)
	}
	judgeCtx := WithEvalDomain(ctx, su.ProjectID)
	refJudged, err := judge.JudgeCase(judgeCtx, base, ref.Artifact, pts)
	if err != nil {
		return nil, nil, fmt.Errorf("reference judge for case %s: %w", c.ID, err)
	}
	refVerdicts := mergedVerdicts(pts, ref.Artifact, refJudged)
	deg := base
	deg.Degraded = true
	bad, err := ex.RunCase(ctx, deg)
	if err != nil {
		return nil, nil, fmt.Errorf("degraded run for case %s: %w", c.ID, err)
	}
	badJudged, err := judge.JudgeCase(judgeCtx, deg, bad.Artifact, pts)
	if err != nil {
		return nil, nil, fmt.Errorf("degraded judge for case %s: %w", c.ID, err)
	}
	badVerdicts := mergedVerdicts(pts, bad.Artifact, badJudged)

	mandatoryOK, unknown := mandatoryVerdicts(pts, refVerdicts)
	var reasons []string
	if !mandatoryOK {
		reasons = append(reasons, "reference implementation does not satisfy every mandatory point")
	}
	if unknown > 0 {
		reasons = append(reasons, fmt.Sprintf("reference run produced %d unknown verdict(s)", unknown))
	}
	discriminated := false
	for _, v := range badVerdicts {
		for _, p := range pts {
			if p.Mandatory && p.ID == v.PointID && v.Verdict == VerdictFail {
				discriminated = true
			}
		}
	}
	if !discriminated {
		reasons = append(reasons, "degraded variant still passes every mandatory point — the rubric does not discriminate")
	}

	validation, _ := json.Marshal(map[string]any{
		"reference": map[string]any{"pass": mandatoryOK && unknown == 0, "verdicts": refVerdicts, "cost_ms": ref.CostMS},
		"degraded":  map[string]any{"fails": discriminated, "verdicts": badVerdicts, "cost_ms": bad.CostMS},
		"reason":    strings.Join(reasons, "; "),
	})
	if len(reasons) == 0 {
		c.Status = CaseValidated
	} else {
		c.Status = CaseRejected
	}
	c.ValidationJSON = string(validation)
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("record case validation: %w", err)
	}
	defer tx.Rollback()
	var freshStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM eval_suite WHERE id=?`, su.ID).Scan(&freshStatus); err != nil {
		return nil, nil, fmt.Errorf("re-check eval suite before validation write: %w", err)
	}
	if freshStatus != SuiteDraft {
		return nil, nil, NewSuiteChangedError(fmt.Sprintf(
			"eval suite %s became %s while case %s was validating: rejected — the frozen suite is immutable",
			su.ID, freshStatus, c.ID))
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE eval_case SET status=?, validation_json=? WHERE id=?`,
		c.Status, c.ValidationJSON, c.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("record case validation: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return nil, nil, fmt.Errorf("record case validation: case %s no longer exists", c.ID)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("record case validation: %w", err)
	}
	if len(reasons) == 0 {
		return &c, nil, nil
	}
	return &c, []CaseFailure{{CaseID: c.ID, Reason: strings.Join(reasons, "; ")}}, nil
}

// FreezeSuite locks a draft and stamps the content hash. Requirements are the
// platform's promise that a frozen suite is usable: enough validated non-
// holdout cases for a paired round, every validated case has a point, and at
// least one mandatory functional point exists somewhere (otherwise "all
// mandatory points pass" would be vacuously true).
func (s *EvalService) FreezeSuite(ctx context.Context, suiteID string) (*EvalSuite, error) {
	unlock := s.lockSuite(suiteID)
	defer unlock()
	su, err := s.requireDraftSuite(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	cases, err := s.ListCases(ctx, suiteID)
	if err != nil {
		return nil, err
	}
	var validated int
	paired := 0
	mandatory := 0
	for _, c := range cases {
		if c.Status != CaseValidated {
			continue
		}
		validated++
		if !c.Holdout {
			paired++
		}
		if len(c.Points) == 0 {
			return nil, NewValidationError(fmt.Sprintf("validated case %s has no points", c.ID))
		}
		for _, p := range c.Points {
			if p.Mandatory && p.Kind == PointFunctional {
				mandatory++
			}
		}
	}
	if validated == 0 {
		return nil, NewValidationError("cannot freeze: no case has passed the two-sided validation yet")
	}
	if mandatory == 0 {
		return nil, NewValidationError("cannot freeze: no mandatory functional point exists — every admission would pass by default")
	}
	if paired < (RoundConfig{}).resolved().MinPairs {
		return nil, NewValidationError(fmt.Sprintf(
			"cannot freeze: only %d validated non-holdout case(s) — a paired round needs at least %d",
			paired, (RoundConfig{}).resolved().MinPairs))
	}
	hash, err := suiteContentHash(cases)
	if err != nil {
		return nil, err
	}
	// Content, not row identity, decides "is this a new version": freezing a
	// byte-identical set again would invalidate every comparable historical
	// score (A10) and force a pointless baseline re-run. Point at the existing
	// version instead of minting a new one.
	var sameID string
	var sameVersion int
	err = s.st.DB().QueryRowContext(ctx,
		`SELECT id, version FROM eval_suite
		 WHERE project_id=? AND blueprint_id=? AND content_hash=? AND status=? AND id<>? LIMIT 1`,
		su.ProjectID, su.BlueprintID, hash, SuiteFrozen, su.ID).Scan(&sameID, &sameVersion)
	if err == nil {
		return nil, NewValidationError(fmt.Sprintf(
			"this case set is byte-identical to v%d (%s) — reuse that version instead of freezing a new one",
			sameVersion, sameID))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("look up identical eval content: %w", err)
	}
	// Rejected cases are kept on the row (their reasons stay visible) but they
	// are not part of the effective set: case_count counts validated only.
	n := validated
	result, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_suite SET status=?, case_count=?, content_hash=?, frozen_at=? WHERE id=? AND status=?`,
		SuiteFrozen, n, hash, nowRFC3339(), su.ID, SuiteDraft)
	if err != nil {
		return nil, fmt.Errorf("freeze eval suite: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return nil, NewValidationError(fmt.Sprintf("eval suite %s is no longer draft: freezing failed without mutating an immutable version", su.ID))
	}
	return s.GetSuite(ctx, su.ID)
}

// suiteContentHash is the identity of the EXECUTABLE CONTENT of a case set,
// not of its rows: ids and timestamps are excluded, attachments and tags are
// included (they change what the runner receives). Two suites that generate
// byte-identical probes produce the same hash even though every row id is
// fresh — that is what lets FreezeSuite refuse a pointless new version and
// lets a baseline cache be keyed by content instead of by row.
//
// Only validated cases are covered (rejected ones never enter a frozen set).
// Every list is sorted with a total order so insertion order cannot leak into
// the hash.
func suiteContentHash(cases []EvalCase) (string, error) {
	type pointHash struct {
		Kind      string `json:"kind"`
		Text      string `json:"text"`
		Mandatory bool   `json:"mandatory"`
		CheckKind string `json:"check_kind"`
		CheckRef  string `json:"check_ref"`
		Evidence  string `json:"evidence_hint"`
	}
	type caseHash struct {
		Title       string      `json:"title"`
		Prompt      string      `json:"prompt"`
		Attachments []string    `json:"attachments"`
		Tags        []string    `json:"tags"`
		Smoke       bool        `json:"smoke"`
		Holdout     bool        `json:"holdout"`
		Points      []pointHash `json:"points"`
	}
	kept := make([]EvalCase, 0, len(cases))
	for _, c := range cases {
		if c.Status == CaseValidated {
			kept = append(kept, c)
		}
	}
	out := make([]caseHash, 0, len(kept))
	for _, c := range kept {
		pts := append([]EvalPoint(nil), c.Points...)
		sort.Slice(pts, func(i, j int) bool {
			a, b := pts[i], pts[j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			if a.Text != b.Text {
				return a.Text < b.Text
			}
			if a.CheckKind != b.CheckKind {
				return a.CheckKind < b.CheckKind
			}
			if a.CheckRef != b.CheckRef {
				return a.CheckRef < b.CheckRef
			}
			// Mandatory must be part of the order: two points identical except
			// for this flag otherwise compare false both ways, leaving the sort
			// order (and therefore the hash) dependent on insertion order.
			if a.Mandatory != b.Mandatory {
				return !a.Mandatory
			}
			return a.EvidenceHint < b.EvidenceHint
		})
		ph := make([]pointHash, 0, len(pts))
		for _, p := range pts {
			ph = append(ph, pointHash{p.Kind, p.Text, p.Mandatory, p.CheckKind, p.CheckRef, p.EvidenceHint})
		}
		out = append(out, caseHash{
			Title: c.Title, Prompt: c.Prompt,
			Attachments: nonNil(c.Attachments), Tags: nonNil(c.DomainTags),
			Smoke: c.Smoke, Holdout: c.Holdout, Points: ph,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Title != b.Title {
			return a.Title < b.Title
		}
		if a.Prompt != b.Prompt {
			return a.Prompt < b.Prompt
		}
		// Same title+prompt: fall through to the serialized case so the order
		// stays total (two genuinely different cases must not hash the same
		// just because their titles match).
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		return string(ab) < string(bb)
	})
	blob, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("hash eval content: %w", err)
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:]), nil
}

// RecordRun persists one execution row. The unique index makes the paired
// design enforceable: the same (suite, case, version, phase, repeat) cannot be
// run twice, so a "significant improvement" claim can always be traced to one
// deterministic row per arm.
func (s *EvalService) RecordRun(ctx context.Context, r EvalRun) (*EvalRun, error) {
	su, err := s.GetSuite(ctx, r.SuiteID)
	if err != nil {
		return nil, err
	}
	if su.Status != SuiteFrozen {
		return nil, NewValidationError(fmt.Sprintf("eval suite %s is %s: scores may only be recorded against a frozen version", su.ID, su.Status))
	}
	switch r.Phase {
	case PhaseSmoke, PhaseFull:
	default:
		return nil, NewValidationError("phase must be smoke or full")
	}
	switch r.Status {
	case RunPass, RunFail, RunError:
	default:
		return nil, NewValidationError("status must be pass, fail or error")
	}
	r.ID = newID()
	r.CreatedAt = nowRFC3339()
	_, err = s.st.DB().ExecContext(ctx,
		`INSERT INTO eval_run (id,suite_id,case_id,blueprint_version_id,phase,repeat_idx,round_no,seed,status,cost_ms,cost_usd,result_json,judge_json,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.SuiteID, r.CaseID, r.BlueprintVersionID, r.Phase, r.RepeatIdx, r.RoundNo, r.Seed,
		r.Status, r.CostMS, r.CostUSD, r.ResultJSON, r.JudgeJSON, r.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("record eval run: %w", err)
	}
	return &r, nil
}

// ListRuns returns a suite's runs, newest first (bounded).
func (s *EvalService) ListRuns(ctx context.Context, suiteID string, limit int) ([]EvalRun, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,suite_id,case_id,blueprint_version_id,phase,repeat_idx,round_no,seed,status,cost_ms,cost_usd,result_json,judge_json,created_at
		 FROM eval_run WHERE suite_id=? ORDER BY created_at DESC LIMIT ?`, suiteID, limit)
	if err != nil {
		return nil, fmt.Errorf("list eval runs: %w", err)
	}
	defer rows.Close()
	out := []EvalRun{}
	for rows.Next() {
		var r EvalRun
		if err := rows.Scan(&r.ID, &r.SuiteID, &r.CaseID, &r.BlueprintVersionID, &r.Phase,
			&r.RepeatIdx, &r.RoundNo, &r.Seed, &r.Status, &r.CostMS, &r.CostUSD, &r.ResultJSON, &r.JudgeJSON, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan eval run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// nextSuiteVersion returns the next free version of a case-set family.
func (s *EvalService) nextSuiteVersion(ctx context.Context, projectID, blueprintID string) (int, error) {
	var max sql.NullInt64
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT MAX(version) FROM eval_suite WHERE project_id=? AND blueprint_id=?`,
		projectID, blueprintID).Scan(&max); err != nil {
		return 0, fmt.Errorf("next suite version: %w", err)
	}
	return int(max.Int64) + 1, nil
}
