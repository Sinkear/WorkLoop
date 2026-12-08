package service

// Durable evaluation jobs.
//
// The evaluation page used to run every long task inside the HTTP request that
// asked for it: a POST /eval/suites/{id}/generate-cases sat on a full agent turn
// (default timeout 10 minutes). An outer gateway timed out first and answered
// with its own HTML 504 page, and — worse — the handler passed r.Context() down
// to the service, so closing the tab cancelled the turn and the drafted cases
// were never persisted (the suite stayed at 0 cases).
//
// An eval_job row is the fix for both halves: the HTTP handler only persists the
// intent and answers 202, a background worker runs the same service call on a
// context of its own (Background + job timeout), and the client polls
// GET /eval/jobs/{id} for stage/elapsed/result.
//
// Idempotency lives in the database, not in a mutex: uq_eval_job_active keeps at
// most one pending/running row per (suite, kind, subject). Submitting while one
// is in flight returns that job's id, so a double click cannot start a second
// turn, and a second daemon instance sees the same guard.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Job kinds: one per long-running endpoint. The value is stored verbatim in
// eval_job.kind and is part of the idempotency key.
const (
	// EvalJobGenerateCases authors a batch of case drafts from a direction.
	EvalJobGenerateCases = "generate_cases"
	// EvalJobRounds executes one training round (smoke → full → admission).
	EvalJobRounds = "rounds"
	// EvalJobRejudge replays stored artifacts through the judge.
	EvalJobRejudge = "rejudge"
	// EvalJobPropose asks the proposer for one patch and stages it.
	EvalJobPropose = "propose"
	// EvalJobValidate runs the two-sided check on one case.
	EvalJobValidate = "validate"
)

// Job states. pending → running → done|failed|rejected; interrupted is stamped
// by a later process over rows a previous one left behind.
const (
	EvalJobPending     = "pending"
	EvalJobRunning     = "running"
	EvalJobDone        = "done"
	EvalJobFailed      = "failed"
	EvalJobRejected    = "rejected"
	EvalJobInterrupted = "interrupted"
)

// EvalJobActiveSQL matches the states uq_eval_job_active covers. Kept next to
// the constants so the partial index and every "is there an active job?" query
// cannot drift apart.
const EvalJobActiveSQL = `('pending', 'running')`

// EvalJob is the wire + storage shape. result and payload are opaque JSON: the
// result of a job is exactly what the old synchronous endpoint returned, so the
// client decodes it with the type it already had.
type EvalJob struct {
	ID        string          `json:"id"`
	SuiteID   string          `json:"suite_id"`
	Kind      string          `json:"kind"`
	SubjectID string          `json:"subject_id"`
	State     string          `json:"state"`
	Stage     string          `json:"stage"`
	ElapsedMS int64           `json:"elapsed_ms"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error"`
	CreatedAt string          `json:"created_at"`
	UpdatedAt string          `json:"updated_at"`
}

// EvalJobInput is what a handler knows when it submits: which work, on what,
// and the request body the service call needs.
type EvalJobInput struct {
	SuiteID   string
	Kind      string
	SubjectID string
	Payload   any
}

// jobSelect is shared by GetJob and the submit path so the two cannot disagree
// about which columns exist.
const jobSelect = `SELECT id,suite_id,kind,subject_id,state,stage,elapsed_ms,payload,result,error,created_at,updated_at FROM eval_job`

func scanEvalJob(row interface{ Scan(...any) error }) (*EvalJob, error) {
	var j EvalJob
	var payload, result string
	if err := row.Scan(&j.ID, &j.SuiteID, &j.Kind, &j.SubjectID, &j.State, &j.Stage,
		&j.ElapsedMS, &payload, &result, &j.Error, &j.CreatedAt, &j.UpdatedAt); err != nil {
		return nil, err
	}
	if strings.TrimSpace(payload) != "" {
		j.Payload = json.RawMessage(payload)
	}
	if strings.TrimSpace(result) != "" {
		j.Result = json.RawMessage(result)
	}
	return &j, nil
}

// SubmitJob persists the intent and returns the job to attach the worker to.
// The second return value is false when an active job already existed for the
// same (suite, kind, subject) — the caller must NOT start a second worker in
// that case.
func (s *EvalService) SubmitJob(ctx context.Context, in EvalJobInput) (*EvalJob, bool, error) {
	if strings.TrimSpace(in.SuiteID) == "" {
		return nil, false, NewFieldRequiredError("suite_id")
	}
	switch in.Kind {
	case EvalJobGenerateCases, EvalJobRounds, EvalJobRejudge, EvalJobPropose, EvalJobValidate:
	default:
		return nil, false, NewValidationError(fmt.Sprintf("unknown eval job kind %q", in.Kind))
	}
	payload := "{}"
	if in.Payload != nil {
		raw, err := json.Marshal(in.Payload)
		if err != nil {
			return nil, false, fmt.Errorf("encode eval job payload: %w", err)
		}
		payload = string(raw)
	}
	now := nowRFC3339()
	// INSERT OR IGNORE + the partial unique index is the whole idempotency
	// story: the loser of a double click inserts nothing and reads back the
	// winner's row below. The read-back is retried once because the winner can
	// also finish between the two statements: the row then leaves the partial
	// index, `ErrNoRows` comes back, and reporting that as a 500 would turn a
	// second click into an error instead of a job.
	insert := `INSERT OR IGNORE INTO eval_job (id,suite_id,kind,subject_id,state,stage,elapsed_ms,payload,result,error,created_at,updated_at)
		 VALUES (?,?,?,?,?,?,0,?,'','',?,?)`
	var job *EvalJob
	created := false
	for attempt := 0; attempt < 2; attempt++ {
		res, err := s.st.DB().ExecContext(ctx, insert,
			newID(), in.SuiteID, in.Kind, in.SubjectID, EvalJobPending, "", payload, now, now)
		if err != nil {
			return nil, false, fmt.Errorf("submit eval job: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, false, fmt.Errorf("submit eval job: %w", err)
		}
		created = affected > 0
		job, err = scanEvalJob(s.st.DB().QueryRowContext(ctx,
			jobSelect+` WHERE suite_id=? AND kind=? AND subject_id=? AND state IN `+EvalJobActiveSQL+
				` ORDER BY created_at, rowid LIMIT 1`,
			in.SuiteID, in.Kind, in.SubjectID))
		if errors.Is(err, sql.ErrNoRows) {
			continue // the active row finished mid-flight; insert again
		}
		if err != nil {
			return nil, false, fmt.Errorf("read back eval job: %w", err)
		}
		return job, created, nil
	}
	return nil, false, fmt.Errorf("submit eval job: no active row for %s/%s after retry", in.Kind, in.SubjectID)
}

// GetJob reads one job; ErrNotFound drives the 404 the poller needs.
func (s *EvalService) GetJob(ctx context.Context, id string) (*EvalJob, error) {
	job, err := scanEvalJob(s.st.DB().QueryRowContext(ctx, jobSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get eval job: %w", err)
	}
	return job, nil
}

// ClaimJob flips pending → running and reports whether this caller won. Two
// daemons racing on the same row therefore execute it once.
func (s *EvalService) ClaimJob(ctx context.Context, id, stage string) (bool, error) {
	res, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_job SET state=?, stage=?, updated_at=? WHERE id=? AND state=?`,
		EvalJobRunning, stage, nowRFC3339(), id, EvalJobPending)
	if err != nil {
		return false, fmt.Errorf("claim eval job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim eval job: %w", err)
	}
	return n > 0, nil
}

// SetJobElapsed records wall time spent so the poller can show progress even
// when no stage boundary has been crossed yet.
func (s *EvalService) SetJobElapsed(ctx context.Context, id string, ms int64) error {
	_, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_job SET elapsed_ms=?, updated_at=? WHERE id=?`, ms, nowRFC3339(), id)
	if err != nil {
		return fmt.Errorf("set eval job elapsed: %w", err)
	}
	return nil
}

// FinishJob writes the terminal state. result is marshalled as-is; a nil result
// stores an empty string so the client can tell "no payload" from "{}".
func (s *EvalService) FinishJob(ctx context.Context, id, state, stage string, result any, jobErr string) error {
	raw := ""
	if result != nil {
		b, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encode eval job result: %w", err)
		}
		raw = string(b)
	}
	_, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_job SET state=?, stage=?, result=?, error=?, updated_at=? WHERE id=?`,
		state, stage, raw, jobErr, nowRFC3339(), id)
	if err != nil {
		return fmt.Errorf("finish eval job: %w", err)
	}
	return nil
}

// RecoverInterruptedJobs stamps rows a previous process left behind. Called once
// at daemon start: a job row that says "running" after a restart is a lie, and
// saying so is the difference between "the page spins forever" and "the page
// tells the user to retry".
func (s *EvalService) RecoverInterruptedJobs(ctx context.Context) (int, error) {
	res, err := s.st.DB().ExecContext(ctx,
		`UPDATE eval_job SET state=?, stage=?, error=?, updated_at=? WHERE state IN `+EvalJobActiveSQL,
		EvalJobInterrupted, "interrupted",
		"daemon restarted while this job was in flight; nothing is running now — resubmit to retry",
		nowRFC3339())
	if err != nil {
		return 0, fmt.Errorf("recover interrupted eval jobs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("recover interrupted eval jobs: %w", err)
	}
	return int(n), nil
}

// SuiteOfCase resolves the owning suite for a case-scoped job. Validation is
// addressed by case id, while the idempotency key wants the suite.
func (s *EvalService) SuiteOfCase(ctx context.Context, caseID string) (string, error) {
	var suiteID string
	err := s.st.DB().QueryRowContext(ctx, `SELECT suite_id FROM eval_case WHERE id=?`, caseID).Scan(&suiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("resolve eval case suite: %w", err)
	}
	return suiteID, nil
}

// ListJobs returns a suite's recent jobs, newest first. The eval page uses it to
// pick up a turn that is still in flight after a reload: the job row is the
// durable progress record, so "leave the page and come back" needs a way to find
// the row again — a component-local job id would be lost on re-mount.
func (s *EvalService) ListJobs(ctx context.Context, suiteID, kind string, activeOnly bool, limit int) ([]EvalJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	query := jobSelect + ` WHERE suite_id=?`
	args := []any{suiteID}
	if kind != "" {
		query += ` AND kind=?`
		args = append(args, kind)
	}
	if activeOnly {
		query += ` AND state IN ` + EvalJobActiveSQL
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.st.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list eval jobs: %w", err)
	}
	defer rows.Close()
	out := []EvalJob{}
	for rows.Next() {
		job, err := scanEvalJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan eval job: %w", err)
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}
