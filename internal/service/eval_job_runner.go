package service

// The worker half of the eval job split: submit a row, then run it on a context
// of its own.
//
// Everything downstream of here is the SAME service call the synchronous
// handlers used to make. What changes is the context: it is
// context.Background() + the job's own timeout, never r.Context(), so closing
// the tab (or the gateway hanging up on an HTTP/1.1 request) cannot cancel a
// turn that is already in flight. That is the actual data-loss fix — 504
// avoidance is only the visible half.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/logging"
)

// DefaultEvalJobTimeout is the ceiling for one job. It is deliberately larger
// than the agent turn timeout (judge/proposer default 10 minutes): the job has
// to be able to survive the turn it waits on and still write the outcome.
const DefaultEvalJobTimeout = 15 * time.Minute

// Stage labels are machine-readable and stable; the page localizes them.
const (
	EvalStageQueued     = "queued"
	EvalStageAuthoring  = "authoring"
	EvalStageRound      = "executing_round"
	EvalStageRejudge    = "rejudging"
	EvalStagePropose    = "proposing"
	EvalStageValidate   = "validating"
	EvalStagePersisting = "persisting"
	EvalStageDone       = "done"
	EvalStageFailed     = "failed"
	EvalStageRejected   = "rejected"
)

// EvalRoundJobPayload is the wire shape for kind=rounds. It is a plain struct:
// RoundInput carries interfaces, and decoding JSON straight into it would let a
// client inject an executor. The runner rebuilds RoundInput with the runtime
// resolved at execution time.
type EvalRoundJobPayload struct {
	BaselineVersionID  string      `json:"baseline_version_id"`
	CandidateVersionID string      `json:"candidate_version_id"`
	RoundNo            int         `json:"round_no"`
	Config             RoundConfig `json:"config"`
}

// EvalRejudgeJobPayload: which version to re-judge.
type EvalRejudgeJobPayload struct {
	VersionID string `json:"version_id"`
}

// EvalProposeJobPayload: which version the proposer starts from.
type EvalProposeJobPayload struct {
	BaseVersionID string `json:"base_version_id"`
}

// EvalJobRunner owns in-process execution. Runtime resolution is injected
// because only the HTTP layer knows how to build one from app_settings (and it
// must be resolved AT EXECUTION TIME, not at submit time: the roles can be
// reconfigured while a job waits).
type EvalJobRunner struct {
	es      *EvalService
	resolve func(context.Context) *EvalRuntime
	timeout time.Duration

	wg sync.WaitGroup
}

// NewEvalJobRunner builds the worker. resolve may be nil (then every job fails
// with a configuration error instead of panicking).
func NewEvalJobRunner(es *EvalService, resolve func(context.Context) *EvalRuntime) *EvalJobRunner {
	return &EvalJobRunner{es: es, resolve: resolve, timeout: DefaultEvalJobTimeout}
}

// Submit persists the job and, when no active job existed, starts the worker.
// It returns as soon as the row is readable — the HTTP handler answers 202 on
// that, which is what keeps the request inside the gateway's budget.
func (r *EvalJobRunner) Submit(ctx context.Context, in EvalJobInput) (*EvalJob, error) {
	job, created, err := r.es.SubmitJob(ctx, in)
	if err != nil {
		return nil, err
	}
	if !created {
		// Idempotent hit: the caller gets the in-flight job id and no second
		// agent turn is started.
		return job, nil
	}
	r.wg.Add(1)
	go r.run(job.ID)
	return job, nil
}

// Wait blocks until every in-flight job has finished. Used by tests (a
// goroutine is otherwise unobservable) and by a graceful shutdown.
func (r *EvalJobRunner) Wait() { r.wg.Wait() }

// failBeforeStart stamps a terminal state for a job that never reached the
// execution phase. Without it the row stays pending/running: the poller keeps
// asking for a state that cannot change any more, and only a daemon restart
// would ever resolve it. The write uses its own short background context — the
// failure may well be that the job context is already gone.
func (r *EvalJobRunner) failBeforeStart(jobID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.es.FinishJob(ctx, jobID, EvalJobFailed, EvalStageFailed, nil, reason); err != nil {
		logging.Warnf("eval job %s: stamp failed: %v", jobID, err)
	}
}

func (r *EvalJobRunner) run(jobID string) {
	defer r.wg.Done()
	// No request context here on purpose — this is the whole point.
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()

	job, err := r.es.GetJob(ctx, jobID)
	if err != nil {
		logging.Warnf("eval job %s: load: %v", jobID, err)
		r.failBeforeStart(jobID, fmt.Sprintf("could not load the job row: %v", err))
		return
	}
	won, err := r.es.ClaimJob(ctx, jobID, evalStageFor(job.Kind))
	if err != nil {
		logging.Warnf("eval job %s: claim: %v", jobID, err)
		r.failBeforeStart(jobID, fmt.Sprintf("could not claim the job: %v", err))
		return
	}
	if !won {
		return // another process owns it (multi-instance or a duplicate row)
	}

	start := time.Now()
	stopHeartbeat := r.heartbeat(jobID, start)

	result, runErr := r.execute(ctx, job)
	stopHeartbeat()

	state, stage, errText := EvalJobDone, EvalStageDone, ""
	switch {
	case runErr == nil:
	case isEvalJobRejection(runErr):
		// The suite changed under the worker (frozen/retired) — the work is not
		// a failure to retry as-is, it is a refusal to write into an immutable
		// version.
		state, stage, errText = EvalJobRejected, EvalStageRejected, runErr.Error()
	case ctx.Err() != nil:
		state, stage, errText = EvalJobFailed, EvalStageFailed,
			fmt.Sprintf("job exceeded its %s budget: %v", r.timeout, runErr)
	default:
		state, stage, errText = EvalJobFailed, EvalStageFailed, runErr.Error()
	}
	if err := r.es.FinishJob(context.Background(), jobID, state, stage, result, errText); err != nil {
		logging.Warnf("eval job %s: finish: %v", jobID, err)
		return
	}
	if err := r.es.SetJobElapsed(context.Background(), jobID, time.Since(start).Milliseconds()); err != nil {
		logging.Warnf("eval job %s: elapsed: %v", jobID, err)
	}
	if state == EvalJobDone {
		logging.Infof("eval job %s (%s) done in %s", jobID, job.Kind, time.Since(start).Round(time.Second))
	} else {
		logging.Warnf("eval job %s (%s) %s: %s", jobID, job.Kind, state, errText)
	}
}

// heartbeat keeps elapsed_ms moving while the turn runs, so the poller shows
// progress instead of a frozen 0. The returned stop is synchronous: it returns
// only after the ticker goroutine is gone, so the caller's final elapsed_ms
// write cannot be overwritten by a tick that was already in flight.
func (r *EvalJobRunner) heartbeat(jobID string, start time.Time) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				// Background on purpose: a slow UPDATE must not be cancelled by
				// the job's own timeout.
				_ = r.es.SetJobElapsed(context.Background(), jobID, time.Since(start).Milliseconds())
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func evalStageFor(kind string) string {
	switch kind {
	case EvalJobGenerateCases:
		return EvalStageAuthoring
	case EvalJobRounds:
		return EvalStageRound
	case EvalJobRejudge:
		return EvalStageRejudge
	case EvalJobPropose:
		return EvalStagePropose
	case EvalJobValidate:
		return EvalStageValidate
	}
	return EvalStageQueued
}

// execute dispatches to the exact service call the old synchronous handler made.
// The result is what that handler used to return, so the poller's `result` field
// is decoded with the same client types.
func (r *EvalJobRunner) execute(ctx context.Context, job *EvalJob) (any, error) {
	rt := (*EvalRuntime)(nil)
	if r.resolve != nil {
		rt = r.resolve(ctx)
	}
	switch job.Kind {
	case EvalJobGenerateCases:
		var in CaseAuthorInput
		if err := decodeEvalJobPayload(job.Payload, &in); err != nil {
			return nil, err
		}
		if rt == nil || rt.Author == nil {
			return nil, fmt.Errorf("agent case generation needs a case author: set the proposer role in 评测角色 → 快速配置 and resubmit")
		}
		return r.es.AuthorCases(ctx, job.SuiteID, in, rt.Author)

	case EvalJobRounds:
		var in EvalRoundJobPayload
		if err := decodeEvalJobPayload(job.Payload, &in); err != nil {
			return nil, err
		}
		if rt == nil || rt.Executor == nil || rt.Judge == nil {
			return nil, fmt.Errorf("a training round needs an executor and a judge configured")
		}
		round, admission, err := r.es.RunRound(ctx, RoundInput{
			SuiteID: job.SuiteID, BaselineVersionID: in.BaselineVersionID,
			CandidateVersionID: in.CandidateVersionID, RoundNo: in.RoundNo,
			Config: in.Config, Executor: rt.Executor, Judge: rt.Judge,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"round": round, "admission": admission}, nil

	case EvalJobRejudge:
		var in EvalRejudgeJobPayload
		if err := decodeEvalJobPayload(job.Payload, &in); err != nil {
			return nil, err
		}
		if rt == nil || rt.Judge == nil {
			return nil, fmt.Errorf("re-evaluating a suite needs a judge configured")
		}
		drift, checked, err := r.es.RejudgeSuite(ctx, job.SuiteID, in.VersionID, rt.Judge)
		if err != nil {
			return nil, err
		}
		return map[string]any{"drift": drift, "checked": checked}, nil

	case EvalJobPropose:
		var in EvalProposeJobPayload
		if err := decodeEvalJobPayload(job.Payload, &in); err != nil {
			return nil, err
		}
		if rt == nil || rt.Proposer == nil {
			return nil, fmt.Errorf("patch proposal needs a proposer configured")
		}
		if in.BaseVersionID == "" {
			return nil, NewFieldRequiredError("base_version_id")
		}
		return r.es.ProposeAndStage(ctx, job.SuiteID, in.BaseVersionID, rt.Proposer)

	case EvalJobValidate:
		if rt == nil || rt.Executor == nil || rt.Judge == nil {
			return nil, fmt.Errorf("validating a case needs an executor and a judge configured")
		}
		c, failures, err := r.es.ValidateCase(ctx, job.SubjectID, rt.Executor, rt.Judge)
		if err != nil {
			return nil, err
		}
		return map[string]any{"case": c, "failures": failures}, nil
	}
	return nil, fmt.Errorf("unknown eval job kind %q", job.Kind)
}

func decodeEvalJobPayload(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return NewFieldRequiredError("payload")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return NewValidationError(fmt.Sprintf("invalid eval job payload: %v", err))
	}
	return nil
}

// isEvalJobRejection recognizes a refusal to write into a suite that changed
// while the turn was running. The service marks those points with a typed
// ErrEvalSuiteChanged, so the job state mirrors the refusal instead of
// reporting a generic failure the user would retry pointlessly — and an agent
// turn that merely says "rejected" somewhere in its error text stays a failure.
func isEvalJobRejection(err error) bool {
	return errors.Is(err, ErrEvalSuiteChanged)
}
