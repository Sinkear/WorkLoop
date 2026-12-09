package service

// The eval job split is only worth anything if it holds under the conditions
// that broke the synchronous version: a double click, a client that walks away,
// and a restart that leaves a row lying about being "running". These tests pin
// exactly that — plus the frozen-suite rejection the in-transaction re-check
// still has to produce.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
)

// stubCaseAuthorInvoker is the authoring agent's test double. It can park a
// turn on a channel so a test can act while the "agent" is mid-turn.
type stubCaseAuthorInvoker struct {
	reply   string
	err     error
	block   chan struct{}
	entered chan struct{}
	once    sync.Once
	mu      sync.Mutex
	calls   int
}

func (s *stubCaseAuthorInvoker) InvokeProposer(ctx context.Context, _ string) (string, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if s.entered != nil {
		s.once.Do(func() { close(s.entered) })
	}
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if s.err != nil {
		return "", s.err
	}
	return s.reply, nil
}

func (s *stubCaseAuthorInvoker) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

const authoredOneCase = `{"summary":"covers the happy path","cases":[{"title":"job case","prompt":"do it","attachments":[],"domain_tags":[],"smoke":true,"holdout":false,"points":[{"kind":"functional","text":"artifact exists","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}]}`

func newEvalJobTestCluster(t *testing.T) (*EvalService, string) {
	t.Helper()
	st := newTestStore(t)
	es := NewEvalService(st, events.NewBus())
	dom := seedLevelDomain(t, st, "p-eval-job", AcceptanceHITL)
	for _, id := range []string{"bv-test", "bpv-1", "base"} {
		seedPinnedVersion(t, st, id)
	}
	return es, dom
}

func draftSuiteForJob(t *testing.T, es *EvalService, projectID string) *EvalSuite {
	t.Helper()
	su, err := es.CreateSuite(context.Background(), EvalSuite{
		ProjectID: projectID, Source: "conversation", BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatalf("create suite: %v", err)
	}
	if su.Status != SuiteDraft {
		t.Fatalf("suite status = %q, want draft", su.Status)
	}
	return su
}

func newTestJobRunner(es *EvalService, invoker ProposerInvoker) *EvalJobRunner {
	runner := NewEvalJobRunner(es, func(context.Context) *EvalRuntime {
		return &EvalRuntime{Author: &AgentCaseAuthor{Invoker: invoker}}
	})
	runner.timeout = 10 * time.Second
	return runner
}

func TestEvalJobSubmitIsIdempotentWhileActive(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	invoker := &stubCaseAuthorInvoker{reply: authoredOneCase, block: make(chan struct{})}
	runner := newTestJobRunner(es, invoker)
	ctx := context.Background()

	first, err := runner.Submit(ctx, EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	second, err := runner.Submit(ctx, EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("double click started two turns: %s vs %s", first.ID, second.ID)
	}

	close(invoker.block)
	runner.Wait()

	job, err := es.GetJob(ctx, first.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.State != EvalJobDone {
		t.Fatalf("job state = %q (%s), want done", job.State, job.Error)
	}
	if invoker.CallCount() != 1 {
		t.Fatalf("author ran %d times, want exactly once", invoker.CallCount())
	}

	// A finished row leaves uq_eval_job_active, so a retry after done is a new
	// job instead of being silently swallowed.
	third, created, err := es.SubmitJob(ctx, EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "again", Count: 1}})
	if err != nil {
		t.Fatalf("submit after done: %v", err)
	}
	if !created || third.ID == first.ID {
		t.Fatalf("submit after done returned the finished job id %s (created=%v)", first.ID, created)
	}
}

func TestEvalJobSurvivesRequestContextCancellation(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	invoker := &stubCaseAuthorInvoker{reply: authoredOneCase, block: make(chan struct{}), entered: make(chan struct{})}
	runner := newTestJobRunner(es, invoker)

	// This context stands in for r.Context(): the client closes the tab right
	// after the 202, so the context is done before the agent turn finishes.
	reqCtx, cancel := context.WithCancel(context.Background())
	job, err := runner.Submit(reqCtx, EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-invoker.entered
	cancel() // tab closed

	close(invoker.block)
	runner.Wait()

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobDone {
		t.Fatalf("job state = %q (%s), want done after client disconnect", got.State, got.Error)
	}
	cases, err := es.ListCases(context.Background(), su.ID)
	if err != nil {
		t.Fatalf("list cases: %v", err)
	}
	if len(cases) != 1 {
		t.Fatalf("cases persisted = %d, want 1 — the turn must outlive the request", len(cases))
	}
}

func TestEvalJobRejectsWhenSuiteFrozenMidTurn(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	invoker := &stubCaseAuthorInvoker{reply: authoredOneCase, block: make(chan struct{}), entered: make(chan struct{})}
	runner := newTestJobRunner(es, invoker)

	job, err := runner.Submit(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-invoker.entered

	// Simulate the concurrent freeze: the worker re-reads the suite inside the
	// insert transaction and must refuse instead of writing into a version
	// that is now immutable.
	if _, err := es.st.DB().Exec(`UPDATE eval_suite SET status=? WHERE id=?`, SuiteFrozen, su.ID); err != nil {
		t.Fatalf("freeze suite: %v", err)
	}
	close(invoker.block)
	runner.Wait()

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobRejected {
		t.Fatalf("job state = %q (%s), want rejected", got.State, got.Error)
	}
	cases, err := es.ListCases(context.Background(), su.ID)
	if err != nil {
		t.Fatalf("list cases: %v", err)
	}
	if len(cases) != 0 {
		t.Fatalf("rejected job persisted %d case(s); it must write nothing", len(cases))
	}
}

func TestEvalJobFailsWithActionableErrorWhenAuthorMissing(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	runner := NewEvalJobRunner(es, func(context.Context) *EvalRuntime { return &EvalRuntime{} })
	job, err := runner.Submit(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	runner.Wait()

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobFailed {
		t.Fatalf("job state = %q, want failed", got.State)
	}
	if !strings.Contains(got.Error, "case author") {
		t.Fatalf("failure must name the missing role: %q", got.Error)
	}
}

func TestEvalJobRejectsUnknownKind(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)
	if _, _, err := es.SubmitJob(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: "teleport"}); err == nil || !errors.Is(err, ErrValidation) {
		t.Fatalf("unknown kind: got %v, want a validation error", err)
	}
}

func TestEvalJobRecoverInterrupted(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)
	ctx := context.Background()

	job, _, err := es.SubmitJob(ctx, EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "x", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	// The row a crashed process would leave behind.
	if _, err := es.st.DB().Exec(`UPDATE eval_job SET state=? WHERE id=?`, EvalJobRunning, job.ID); err != nil {
		t.Fatalf("stamp running: %v", err)
	}

	n, err := es.RecoverInterruptedJobs(ctx)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if n != 1 {
		t.Fatalf("recovered %d job(s), want 1", n)
	}
	got, err := es.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobInterrupted {
		t.Fatalf("job state = %q, want interrupted", got.State)
	}
	if !strings.Contains(got.Error, "resubmit") {
		t.Fatalf("interrupted job must tell the user to resubmit: %q", got.Error)
	}

	// Recovery is idempotent and leaves finished rows alone.
	again, err := es.RecoverInterruptedJobs(ctx)
	if err != nil {
		t.Fatalf("recover again: %v", err)
	}
	if again != 0 {
		t.Fatalf("second recovery touched %d row(s), want 0", again)
	}
}

func TestEvalJobResultCarriesTheServicePayload(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	invoker := &stubCaseAuthorInvoker{reply: authoredOneCase}
	runner := newTestJobRunner(es, invoker)
	job, err := runner.Submit(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	runner.Wait()

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.Stage != EvalStageDone {
		t.Fatalf("stage = %q, want done", got.Stage)
	}
	var result CaseAuthorResult
	if err := json.Unmarshal(got.Result, &result); err != nil {
		t.Fatalf("job result is not the CaseAuthorResult payload: %v (%s)", err, got.Result)
	}
	if len(result.Cases) != 1 || result.Summary == "" {
		t.Fatalf("job result = %+v", result)
	}
	// Elapsed is written even when the turn is fast: the poller shows progress,
	// not a stuck 0.
	if got.ElapsedMS < 0 {
		t.Fatalf("elapsed_ms = %d", got.ElapsedMS)
	}
}

// A rejection is a typed fact about the suite, not a word that happens to appear
// in an error string: an agent turn that fails while mentioning "rejected" is a
// failure the user can retry, and must not be reported as a frozen-suite refusal.
func TestEvalJobAgentFailureMentioningRejectedStaysFailed(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	invoker := &stubCaseAuthorInvoker{err: errors.New("upstream returned: rejected by the safety filter, retry later")}
	runner := newTestJobRunner(es, invoker)

	job, err := runner.Submit(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	runner.Wait()

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobFailed {
		t.Fatalf("job state = %q (%s), want failed — a turn error is not a suite-version conflict", got.State, got.Error)
	}
	if !strings.Contains(got.Error, "case author turn failed") {
		t.Fatalf("job error = %q, want the underlying turn failure", got.Error)
	}
}

// A worker that cannot even load or claim its row must still leave a terminal
// state behind: a pending/running row is exactly the "page spins forever" case a
// restart-recovery sweep was needed for.
func TestEvalJobWorkerCannotStartLeavesTerminalState(t *testing.T) {
	es, dom := newEvalJobTestCluster(t)
	su := draftSuiteForJob(t, es, dom)

	job, _, err := es.SubmitJob(context.Background(), EvalJobInput{
		SuiteID: su.ID, Kind: EvalJobGenerateCases, Payload: CaseAuthorInput{Direction: "cover it", Count: 1}})
	if err != nil {
		t.Fatalf("submit job row: %v", err)
	}

	runner := newTestJobRunner(es, &stubCaseAuthorInvoker{reply: authoredOneCase})
	runner.failBeforeStart(job.ID, "could not load the job row")

	got, err := es.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != EvalJobFailed || got.Stage != EvalStageFailed {
		t.Fatalf("job = %q/%q, want failed/failed", got.State, got.Stage)
	}
	if !strings.Contains(got.Error, "could not load the job row") {
		t.Fatalf("job error = %q, want the start failure reason", got.Error)
	}
}
