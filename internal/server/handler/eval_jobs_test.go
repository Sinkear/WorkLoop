package handler

// HTTP-level contract of the eval job split (Issue #10):
//   - the long endpoints answer 202 immediately (the gateway sees a fast
//     response instead of a 504 page);
//   - the poller reports stage/elapsed/result;
//   - a second click while a turn is in flight returns the SAME job id;
//   - the turn survives the request context being cancelled (closed tab);
//   - a row a previous process left "running" is visible as interrupted.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

type handlerAuthorInvoker struct {
	reply   string
	block   chan struct{}
	entered chan struct{}
}

func (h *handlerAuthorInvoker) InvokeProposer(ctx context.Context, _ string) (string, error) {
	if h.entered != nil {
		select {
		case h.entered <- struct{}{}:
		default:
		}
	}
	if h.block != nil {
		select {
		case <-h.block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return h.reply, nil
}

const handlerAuthoredBatch = `{"summary":"covers the happy path","cases":[{"title":"job case","prompt":"do it","attachments":[],"domain_tags":[],"smoke":true,"holdout":false,"points":[{"kind":"functional","text":"artifact exists","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}]}`

type handlerEvalCluster struct {
	h    *Handlers
	st   *store.Store
	mux  *http.ServeMux
	call func(t *testing.T, method, path, body string) *httptest.ResponseRecorder
}

func newHandlerEvalCluster(t *testing.T, runtimeService *service.EvalRuntime) *handlerEvalCluster {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	bus := events.NewBus()
	domainSvc := service.NewDomainService(st, bus)
	if _, err := domainSvc.Create(ctx, service.Domain{
		Name: "eval-jobs", GitURL: "https://example.com/eval-jobs.git", GitIdentity: "t <t@t>",
	}); err != nil {
		t.Fatalf("seed domain: %v", err)
	}
	now := "2026-01-01T00:00:00Z"
	if _, err := st.DB().Exec(`INSERT INTO blueprint (id,name,created_at) VALUES ('bp-j','bp-j',?)`, now); err != nil {
		t.Fatalf("seed blueprint: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO blueprint_version (id,blueprint_id,version,content,content_hash,status,created_at)
		VALUES ('bv-j','bp-j',1,'{"nodes":[],"edges":[]}','seed','published',?)`, now); err != nil {
		t.Fatalf("seed version: %v", err)
	}

	h := &Handlers{Eval: service.NewEvalService(st, bus), EvalExec: runtimeService}
	mux := http.NewServeMux()
	h.Mount(mux)
	call := func(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	return &handlerEvalCluster{h: h, st: st, mux: mux, call: call}
}

func (c *handlerEvalCluster) createSuite(t *testing.T) service.EvalSuite {
	t.Helper()
	rec := c.call(t, http.MethodPost, "/eval/suites",
		`{"project_id":"`+c.projectID(t)+`","blueprint_version_id":"bv-j","source":"conversation"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create suite: %d %s", rec.Code, rec.Body.String())
	}
	var suite service.EvalSuite
	if err := json.Unmarshal(rec.Body.Bytes(), &suite); err != nil {
		t.Fatalf("decode suite: %v", err)
	}
	return suite
}

func (c *handlerEvalCluster) projectID(t *testing.T) string {
	t.Helper()
	rows, err := c.st.DB().Query(`SELECT id FROM domain LIMIT 1`)
	if err != nil {
		t.Fatalf("query domain: %v", err)
	}
	defer rows.Close()
	var id string
	if rows.Next() {
		_ = rows.Scan(&id)
	}
	if id == "" {
		t.Fatalf("no domain seeded")
	}
	return id
}

type jobBody struct {
	ID     string          `json:"id"`
	JobID  string          `json:"job_id"`
	Kind   string          `json:"kind"`
	State  string          `json:"state"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
	Stage  string          `json:"stage"`
}

func terminalJobState(state string) bool {
	switch state {
	case "done", "failed", "rejected", "interrupted":
		return true
	}
	return false
}

func (c *handlerEvalCluster) waitJob(t *testing.T, jobID string) jobBody {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rec := c.call(t, http.MethodGet, "/eval/jobs/"+jobID, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("poll job %s: %d %s", jobID, rec.Code, rec.Body.String())
		}
		var job jobBody
		if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
			t.Fatalf("decode job: %v", err)
		}
		if terminalJobState(job.State) {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach a terminal state", jobID)
	return jobBody{}
}

func TestEvalGenerateCasesAnswers202ThenCompletes(t *testing.T) {
	invoker := &handlerAuthorInvoker{reply: handlerAuthoredBatch}
	c := newHandlerEvalCluster(t, &service.EvalRuntime{
		Author: &service.AgentCaseAuthor{Invoker: invoker},
	})
	suite := c.createSuite(t)

	start := time.Now()
	rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/generate-cases",
		`{"direction":"cover the happy path","count":1}`)
	elapsed := time.Since(start)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("generate-cases: %d %s, want 202", rec.Code, rec.Body.String())
	}
	if elapsed > time.Second {
		t.Fatalf("202 took %s — the whole point is answering inside the gateway budget", elapsed)
	}
	var accepted jobBody
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode accepted: %v", err)
	}
	if accepted.JobID == "" || accepted.Kind != service.EvalJobGenerateCases {
		t.Fatalf("accepted = %+v", accepted)
	}

	job := c.waitJob(t, accepted.JobID)
	if job.State != service.EvalJobDone {
		t.Fatalf("job state = %q (%s)", job.State, job.Error)
	}

	// The drafted case really landed: this is the data loss the issue reported.
	rec = c.call(t, http.MethodGet, "/eval/suites/"+suite.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get suite: %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Cases []service.EvalCase `json:"cases"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Cases) != 1 {
		t.Fatalf("cases = %d, want 1 persisted draft", len(detail.Cases))
	}
	var result service.CaseAuthorResult
	if err := json.Unmarshal(job.Result, &result); err != nil {
		t.Fatalf("job result: %v (%s)", err, job.Result)
	}
	if len(result.Cases) != 1 {
		t.Fatalf("job result cases = %d", len(result.Cases))
	}
}

func TestEvalGenerateCasesDoubleClickReturnsSameJob(t *testing.T) {
	invoker := &handlerAuthorInvoker{
		reply:   handlerAuthoredBatch,
		block:   make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
	c := newHandlerEvalCluster(t, &service.EvalRuntime{
		Author: &service.AgentCaseAuthor{Invoker: invoker},
	})
	suite := c.createSuite(t)

	post := func() string {
		rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/jobs",
			`{"kind":"generate_cases","input":{"direction":"cover it","count":1}}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
		}
		var accepted jobBody
		if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
			t.Fatalf("decode accepted: %v", err)
		}
		return accepted.JobID
	}

	first := post()
	<-invoker.entered
	second := post()
	if first != second {
		t.Fatalf("double click created two jobs: %s vs %s", first, second)
	}

	close(invoker.block)
	job := c.waitJob(t, first)
	if job.State != service.EvalJobDone {
		t.Fatalf("job state = %q (%s)", job.State, job.Error)
	}
}

func TestEvalJobSurvivesCanceledRequest(t *testing.T) {
	invoker := &handlerAuthorInvoker{
		reply:   handlerAuthoredBatch,
		block:   make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
	c := newHandlerEvalCluster(t, &service.EvalRuntime{
		Author: &service.AgentCaseAuthor{Invoker: invoker},
	})
	suite := c.createSuite(t)

	// The request context stands in for the browser connection: it is cancelled
	// while the agent turn is still running (closed tab). If the worker used
	// r.Context() the turn would die here and no case would ever be written.
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/eval/suites/"+suite.ID+"/generate-cases",
		strings.NewReader(`{"direction":"cover it","count":1}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		c.mux.ServeHTTP(rec, req)
		close(served)
	}()

	// Wait until the 202 path has persisted the job row and the worker is inside
	// the turn, then hang up.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var rows int
		if err := c.st.DB().QueryRow(`SELECT COUNT(*) FROM eval_job`).Scan(&rows); err != nil {
			t.Fatalf("count jobs: %v", err)
		}
		if rows > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job row was never written")
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-invoker.entered
	cancel()

	<-served
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	var accepted jobBody
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode accepted: %v", err)
	}

	close(invoker.block)
	job := c.waitJob(t, accepted.JobID)
	if job.State != service.EvalJobDone {
		t.Fatalf("job state = %q (%s) — the turn must outlive the request", job.State, job.Error)
	}
	rec = c.call(t, http.MethodGet, "/eval/suites/"+suite.ID, "")
	var detail struct {
		Cases []service.EvalCase `json:"cases"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if len(detail.Cases) != 1 {
		t.Fatalf("cases = %d, want the drafted case persisted despite the disconnect", len(detail.Cases))
	}
}

func TestEvalJobsSurfaceInterruptedRows(t *testing.T) {
	c := newHandlerEvalCluster(t, &service.EvalRuntime{})
	suite := c.createSuite(t)

	job, _, err := c.h.Eval.SubmitJob(context.Background(), service.EvalJobInput{
		SuiteID: suite.ID, Kind: service.EvalJobGenerateCases})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	// What a process that died mid-turn would leave behind.
	if _, err := c.st.DB().Exec(`UPDATE eval_job SET state='running' WHERE id=?`, job.ID); err != nil {
		t.Fatalf("stamp running: %v", err)
	}
	if _, err := c.h.Eval.RecoverInterruptedJobs(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}

	rec := c.call(t, http.MethodGet, "/eval/jobs/"+job.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get job: %d %s", rec.Code, rec.Body.String())
	}
	var got jobBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if got.State != service.EvalJobInterrupted {
		t.Fatalf("job state = %q, want interrupted", got.State)
	}
	if !strings.Contains(got.Error, "resubmit") {
		t.Fatalf("interrupted job must tell the user to resubmit: %q", got.Error)
	}
}

func TestEvalJobsRejectUnknownKind(t *testing.T) {
	c := newHandlerEvalCluster(t, &service.EvalRuntime{})
	suite := c.createSuite(t)
	rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/jobs", `{"kind":"teleport"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown kind: %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestEvalJobLookupUnknownIs404(t *testing.T) {
	c := newHandlerEvalCluster(t, &service.EvalRuntime{})
	rec := c.call(t, http.MethodGet, "/eval/jobs/nope", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown job: %d %s, want 404", rec.Code, rec.Body.String())
	}
}

// The two execution endpoints must keep refusing before a job row is written:
// a 409 that names the missing half is more useful than a job that fails later.
func TestEvalLongEndpointsStillGateOnConfiguration(t *testing.T) {
	c := newHandlerEvalCluster(t, nil)
	suite := c.createSuite(t)

	rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/rounds",
		`{"candidate_version_id":"v2"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rounds without executor/judge: %d %s", rec.Code, rec.Body.String())
	}
	rec = c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/generate-cases",
		`{"direction":"x","count":1}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("generate-cases without author: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() == "" || !strings.Contains(rec.Body.String(), "proposer") {
		t.Fatalf("409 must name the proposer role: %s", rec.Body.String())
	}
}

// handlerJudge plays the two-sided check: the reference artifact passes every
// point, the degraded variant fails the mandatory one. Without that split a
// rubric "validates" nothing, and the case job would legitimately be rejected.
type handlerJudge struct{}

func (handlerJudge) RunCase(_ context.Context, in service.CaseInput) (service.CaseOutput, error) {
	return service.CaseOutput{Artifact: "artifact:" + in.CaseID, CostMS: 1}, nil
}

func (handlerJudge) JudgeCase(_ context.Context, in service.CaseInput, artifact string, points []service.EvalPoint) ([]service.PointVerdict, error) {
	out := make([]service.PointVerdict, 0, len(points))
	for i, p := range points {
		verdict := service.VerdictPass
		if in.Degraded && i == 0 {
			verdict = service.VerdictFail
		}
		out = append(out, service.PointVerdict{PointID: p.ID, Verdict: verdict, Evidence: []string{artifact}})
	}
	return out, nil
}

// Every long endpoint answers 202 once its role is configured: the migration is
// not "generate-cases only" — rounds, rejudge, propose and validate are on the
// same job path.
func TestEvalLongEndpointsAnswer202WhenConfigured(t *testing.T) {
	author := &handlerAuthorInvoker{reply: handlerAuthoredBatch}
	runtimeService := &service.EvalRuntime{
		Executor: handlerJudge{},
		Judge:    handlerJudge{},
		Author:   &service.AgentCaseAuthor{Invoker: author},
		Proposer: &service.AgentProposer{Invoker: author},
	}
	c := newHandlerEvalCluster(t, runtimeService)
	suite := c.createSuite(t)

	submit := func(kind, path, body string) string {
		t.Helper()
		rec := c.call(t, http.MethodPost, path, body)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s, want 202", kind, rec.Code, rec.Body.String())
		}
		var accepted jobBody
		if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
			t.Fatalf("%s accepted: %v", kind, err)
		}
		if accepted.JobID == "" || accepted.Kind != kind {
			t.Fatalf("%s accepted = %+v", kind, accepted)
		}
		return accepted.JobID
	}

	var jobs []string
	jobs = append(jobs, submit(service.EvalJobRounds, "/eval/suites/"+suite.ID+"/rounds",
		`{"baseline_version_id":"bv-j","candidate_version_id":"bv-j"}`))
	jobs = append(jobs, submit(service.EvalJobRejudge, "/eval/suites/"+suite.ID+"/rejudge", `{"version_id":"bv-j"}`))
	jobs = append(jobs, submit(service.EvalJobPropose, "/eval/suites/"+suite.ID+"/propose", `{"base_version_id":"bv-j"}`))
	jobs = append(jobs, submit(service.EvalJobGenerateCases, "/eval/suites/"+suite.ID+"/generate-cases",
		`{"direction":"cover it","count":1}`))

	// A case-scoped job needs a real case: add one, then validate it through the
	// job path. The suite idempotency key is resolved from the case row.
	rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/cases",
		`{"title":"job case","prompt":"do it","points":[{"kind":"functional","text":"artifact exists","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add case: %d %s", rec.Code, rec.Body.String())
	}
	var added service.EvalCase
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil {
		t.Fatalf("decode case: %v", err)
	}
	jobs = append(jobs, submit(service.EvalJobValidate, "/eval/cases/"+added.ID+"/validate", ""))
	for _, id := range jobs {
		_ = c.waitJob(t, id)
	}

	// The case job is the one whose outcome must be a real verdict, not a config
	// error: the two-sided check ran and the case was promoted.
	job := c.waitJob(t, jobs[len(jobs)-1])
	if job.State != service.EvalJobDone {
		t.Fatalf("validate job state = %q (%s)", job.State, job.Error)
	}
}

// A reloaded page finds the in-flight turn through the suite's job list: the
// durable row is the progress record, not the component's local state.
func TestEvalJobsListFindsInFlightTurn(t *testing.T) {
	invoker := &handlerAuthorInvoker{
		reply:   handlerAuthoredBatch,
		block:   make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
	c := newHandlerEvalCluster(t, &service.EvalRuntime{
		Author: &service.AgentCaseAuthor{Invoker: invoker},
	})
	suite := c.createSuite(t)

	rec := c.call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/generate-cases",
		`{"direction":"cover it","count":1}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	var accepted jobBody
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode accepted: %v", err)
	}
	<-invoker.entered

	list := func(query string) []jobBody {
		t.Helper()
		rec := c.call(t, http.MethodGet, "/eval/suites/"+suite.ID+"/jobs"+query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list jobs: %d %s", rec.Code, rec.Body.String())
		}
		var jobs []jobBody
		if err := json.Unmarshal(rec.Body.Bytes(), &jobs); err != nil {
			t.Fatalf("decode jobs: %v", err)
		}
		return jobs
	}

	active := list("?kind=generate_cases&state=active")
	if len(active) != 1 || active[0].ID != accepted.JobID {
		t.Fatalf("active jobs = %+v, want the in-flight job %s", active, accepted.JobID)
	}

	close(invoker.block)
	if job := c.waitJob(t, accepted.JobID); job.State != service.EvalJobDone {
		t.Fatalf("job state = %q (%s)", job.State, job.Error)
	}

	if left := list("?kind=generate_cases&state=active"); len(left) != 0 {
		t.Fatalf("active jobs after done = %+v, want none", left)
	}
	if all := list("?kind=generate_cases"); len(all) != 1 || all[0].ID != accepted.JobID {
		t.Fatalf("jobs = %+v, want the finished row", all)
	}
}

// The suite-scoped job route must not accept a case that belongs to a different
// suite: the idempotency key is (suite, kind, subject) and the page polls the
// suite it has open, so the job would run where nobody can see it.
func TestEvalJobValidateRejectsCaseFromAnotherSuite(t *testing.T) {
	c := newHandlerEvalCluster(t, &service.EvalRuntime{Executor: handlerJudge{}, Judge: handlerJudge{}})
	owner := c.createSuite(t)
	other := c.createSuite(t)

	rec := c.call(t, http.MethodPost, "/eval/suites/"+owner.ID+"/cases",
		`{"title":"job case","prompt":"do it","points":[{"kind":"functional","text":"artifact exists","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add case: %d %s", rec.Code, rec.Body.String())
	}
	var added service.EvalCase
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil {
		t.Fatalf("decode case: %v", err)
	}

	rec = c.call(t, http.MethodPost, "/eval/suites/"+other.ID+"/jobs",
		`{"kind":"validate","case_id":"`+added.ID+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched suite: %d %s, want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "belongs to suite") {
		t.Fatalf("400 must say which suite owns the case: %s", rec.Body.String())
	}

	// The case-scoped route still works: it resolves the owner from the row.
	rec = c.call(t, http.MethodPost, "/eval/cases/"+added.ID+"/validate", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("case-scoped validate: %d %s, want 202", rec.Code, rec.Body.String())
	}
}
