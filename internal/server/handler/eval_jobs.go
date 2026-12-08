package handler

// HTTP surface for durable evaluation jobs.
//
// A long eval task (author 8 cases, run a training round, re-judge, propose,
// validate) can occupy a full agent turn — minutes, and the agent timeout is
// 10 minutes. Doing that inside the request meant the gateway answered its own
// HTML 504 page before the work finished, and r.Context() tied the turn to the
// connection so closing the tab threw the work away.
//
// The handlers here only persist the intent and answer 202 with the job id. The
// plan the runbook pinned: POST /eval/suites/{id}/jobs → 202 {job_id};
// GET /eval/jobs/{id} → state/stage/elapsed/result/error for the 3s poller.
// The four pre-existing long endpoints (/generate-cases, /rounds, /rejudge,
// /propose) and /eval/cases/{id}/validate are migrated onto the same path
// instead of staying synchronous.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Sinkear/workloop/internal/service"
)

// jobRunner returns the process-wide runner, building it on first use. It is
// lazily built rather than wired in New() because it needs the same runtime
// resolution the synchronous handlers used (`h.currentEvalRuntime`).
func (h *Handlers) jobRunner() *service.EvalJobRunner {
	// The nil check lives inside Once: reading h.Jobs outside it would race
	// with the goroutine that is building the runner.
	h.jobsOnce.Do(func() {
		if h.Jobs == nil && h.Eval != nil {
			h.Jobs = service.NewEvalJobRunner(h.Eval, func(ctx context.Context) *service.EvalRuntime {
				return h.currentEvalRuntime(ctx)
			})
		}
	})
	return h.Jobs
}

// evalJobAccepted is the 202 body. The client only needs the id, but echoing the
// state/kind lets a curl user see the submission landed without a second call.
type evalJobAccepted struct {
	JobID   string `json:"job_id"`
	SuiteID string `json:"suite_id"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
}

func (h *Handlers) submitEvalJob(w http.ResponseWriter, r *http.Request, in service.EvalJobInput) {
	runner := h.jobRunner()
	if runner == nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("evaluation sets are not enabled on this daemon"))
		return
	}
	job, err := runner.Submit(r.Context(), in)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(evalJobAccepted{
		JobID: job.ID, SuiteID: job.SuiteID, Kind: job.Kind, State: job.State,
	})
}

// submitEvalJobEndpoint is the generic entry: one shape for every kind.
//
//	POST /eval/suites/{id}/jobs
//	{"kind":"generate_cases|rounds|rejudge|propose|validate","input":{...},"case_id":"..."}
//
// `case_id` addresses kind=validate (a case, not a suite, is what gets checked).
func (h *Handlers) submitEvalJobEndpoint(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	var body struct {
		Kind   string          `json:"kind"`
		Input  json.RawMessage `json:"input"`
		CaseID string          `json:"case_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid job payload: %w", err))
		return
	}
	suiteID := r.PathValue("id")
	payload := body.Input
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}

	switch body.Kind {
	case service.EvalJobGenerateCases:
		// Authoring reuses the proposer identity; refuse before writing a row
		// so the page still gets the actionable 409 it had before.
		rt := h.currentEvalRuntime(r.Context())
		if rt == nil || rt.Author == nil {
			writeErr(w, http.StatusConflict, fmt.Errorf(
				"agent case generation needs a case author: it reuses the proposer agent. Open 评测角色 → 快速配置 and set the proposer first."))
			return
		}
		h.submitEvalJob(w, r, service.EvalJobInput{
			SuiteID: suiteID, Kind: body.Kind, Payload: payload})

	case service.EvalJobRounds:
		if _, _, _, err := h.requireEvalRuntime(); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		h.submitEvalJob(w, r, service.EvalJobInput{
			SuiteID: suiteID, Kind: body.Kind, Payload: payload})

	case service.EvalJobRejudge:
		if _, _, err := h.requireEvalJudge(); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		h.submitEvalJob(w, r, service.EvalJobInput{
			SuiteID: suiteID, Kind: body.Kind, Payload: payload})

	case service.EvalJobPropose:
		rt := h.currentEvalRuntime(r.Context())
		if rt == nil || rt.Proposer == nil {
			writeErr(w, http.StatusConflict, errEvalNotConfigured("a proposer"))
			return
		}
		h.submitEvalJob(w, r, service.EvalJobInput{
			SuiteID: suiteID, Kind: body.Kind, Payload: payload})

	case service.EvalJobValidate:
		if _, _, _, err := h.requireEvalRuntime(); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		caseID := strings.TrimSpace(body.CaseID)
		if caseID == "" {
			writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("case_id"))
			return
		}
		owner, err := es.SuiteOfCase(r.Context(), caseID)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		// The path suite must be the case's own suite: the idempotency key is
		// (suite, kind, subject), so a mismatched pair would park the job under
		// a suite the page never looks at — a job that runs invisibly.
		if owner != suiteID {
			writeErr(w, http.StatusBadRequest, service.NewValidationError(fmt.Sprintf(
				"case %s belongs to suite %s, not %s", caseID, owner, suiteID)))
			return
		}
		h.submitEvalJob(w, r, service.EvalJobInput{
			SuiteID: owner, Kind: body.Kind, SubjectID: caseID, Payload: payload})

	default:
		writeErr(w, http.StatusBadRequest, service.NewValidationError(
			fmt.Sprintf("kind must be one of generate_cases, rounds, rejudge, propose, validate (got %q)", body.Kind)))
	}
}

// listEvalJobs is how a reloaded page finds a turn that is still in flight.
func (h *Handlers) listEvalJobs(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	activeOnly := r.URL.Query().Get("state") == "active"
	jobs, err := es.ListJobs(r.Context(), r.PathValue("id"), r.URL.Query().Get("kind"), activeOnly, 20)
	writeJSON(w, jobs, err)
}

// getEvalJob is the poller. It reads the row, not the worker: state, stage, a
// moving elapsed_ms, and — once terminal — the same result payload the old
// synchronous endpoint returned.
func (h *Handlers) getEvalJob(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	job, err := es.GetJob(r.Context(), r.PathValue("id"))
	writeJSON(w, job, err)
}
