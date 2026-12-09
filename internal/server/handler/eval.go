package handler

// Evaluation-set HTTP surface (Phase E · P1). Read/write of suites, cases,
// points, constraints, runs; the two execution endpoints (validate a case,
// run a training round) require a configured executor + judge and answer 409
// with the exact missing setting when they are absent — a half-configured
// deployment must say what is missing, not pretend the endpoint does not exist.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Sinkear/workloop/internal/service"
)

func (h *Handlers) requireEval() (*service.EvalService, error) {
	if h.Eval == nil {
		return nil, fmt.Errorf("evaluation sets are not enabled on this daemon")
	}
	return h.Eval, nil
}

// currentEvalConfigs resolves the three training roles from app_settings on
// every request. Saving the quick configuration therefore takes effect
// immediately (no daemon restart). The static fields remain as a test/startup
// fallback when Settings is absent.
func (h *Handlers) currentEvalConfigs(ctx context.Context) (*service.TrainingConfig, *service.JudgeConfig, *service.ProposerConfig, bool) {
	var training *service.TrainingConfig
	var judge *service.JudgeConfig
	var proposer *service.ProposerConfig
	loaded := false
	if h.Settings == nil {
		training, judge, proposer = h.Training, h.Judge, h.Proposer
		loaded = training != nil || judge != nil || proposer != nil
	} else {
		t := service.LoadTrainingConfig(ctx, h.Settings)
		j := service.LoadJudgeConfig(ctx, h.Settings)
		p := service.LoadProposerConfig(ctx, h.Settings)
		training, judge, proposer = &t, &j, &p
		loaded = true
	}
	h.applyBuiltinEvalDefaults(ctx, training, judge, proposer)
	return training, judge, proposer, loaded
}

// applyBuiltinEvalDefaults falls back to the global builtin executor/judge/
// proposer when no explicit quick-setup identity is saved. The builtin agents
// are global singletons seeded at boot, so operators no longer have to pick
// three agents before opening an evaluation set. An explicit saved identity
// always wins; the fallback only fills empty slots.
func (h *Handlers) applyBuiltinEvalDefaults(ctx context.Context, training *service.TrainingConfig, judge *service.JudgeConfig, proposer *service.ProposerConfig) {
	if h.Agent == nil {
		return
	}
	if training != nil && training.AssigneeID == "" {
		if a, err := h.Agent.GetByBuiltinRole(ctx, service.BuiltinRoleExecutor); err == nil {
			training.AssigneeType = service.AssigneeTypeAgent
			training.AssigneeID = a.ID
		}
	}
	if judge != nil && judge.AssigneeID == "" {
		if a, err := h.Agent.GetByBuiltinRole(ctx, service.BuiltinRoleJudge); err == nil {
			judge.AssigneeType = service.AssigneeTypeAgent
			judge.AssigneeID = a.ID
		}
	}
	if proposer != nil && proposer.AssigneeID == "" {
		if a, err := h.Agent.GetByBuiltinRole(ctx, service.BuiltinRoleProposer); err == nil {
			proposer.AssigneeType = service.AssigneeTypeAgent
			proposer.AssigneeID = a.ID
		}
	}
}

func (h *Handlers) currentEvalRuntime(ctx context.Context) *service.EvalRuntime {
	if h.Settings == nil {
		return h.EvalExec
	}
	training, judge, proposer, _ := h.currentEvalConfigs(ctx)
	t := service.TrainingConfig{}
	if training != nil {
		t = *training
	}
	j := service.JudgeConfig{}
	if judge != nil {
		j = *judge
	}
	p := service.ProposerConfig{}
	if proposer != nil {
		p = *proposer
	}
	return service.BuildEvalRuntime(h.Goal, h.Store, t, j, p)
}

func (h *Handlers) requireEvalRuntime() (*service.EvalService, service.CaseExecutor, service.CaseJudge, error) {
	es, err := h.requireEval()
	if err != nil {
		return nil, nil, nil, err
	}
	rt := h.currentEvalRuntime(context.Background())
	if rt == nil || rt.Executor == nil {
		return nil, nil, nil, errEvalNotConfigured("an executor")
	}
	if rt.Judge == nil {
		return nil, nil, nil, errEvalNotConfigured("a judge")
	}
	return es, rt.Executor, rt.Judge, nil
}

// requireEvalJudge is the narrower gate for re-judging: it replays stored
// artifacts, so a live executor is not part of the dependency.
func (h *Handlers) requireEvalJudge() (*service.EvalService, service.CaseJudge, error) {
	es, err := h.requireEval()
	if err != nil {
		return nil, nil, err
	}
	rt := h.currentEvalRuntime(context.Background())
	if rt == nil || rt.Judge == nil {
		return nil, nil, errEvalNotConfigured("a judge")
	}
	return es, rt.Judge, nil
}

type evalNotConfigured struct{ what string }

func (e evalNotConfigured) Error() string {
	return fmt.Sprintf("evaluation runs need %s configured (rsi.training_assignee_id / a judge provider); this daemon has none", e.what)
}

func errEvalNotConfigured(what string) error { return evalNotConfigured{what: what} }

func (h *Handlers) listEvalSuites(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	suites, err := es.ListSuites(r.Context(), r.URL.Query().Get("project_id"), r.URL.Query().Get("squad_id"))
	writeJSON(w, suites, err)
}

func (h *Handlers) createEvalSuite(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	var body service.EvalSuite
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid suite payload: %w", err))
		return
	}
	su, err := es.CreateSuite(r.Context(), body)
	writeJSON(w, su, err)
}

func (h *Handlers) getEvalSuite(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	ctx := r.Context()
	su, err := es.GetSuite(ctx, r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	cases, err := es.ListCases(ctx, su.ID)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"suite": su, "cases": cases}, nil)
}

func (h *Handlers) addEvalCase(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	var body service.EvalCase
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid case payload: %w", err))
		return
	}
	c, err := es.AddCase(r.Context(), r.PathValue("id"), body)
	writeJSON(w, c, err)
}

// generateEvalCases lets the configured case author (the proposer agent) draft a
// batch of probes from a human direction. The batch is validated and inserted
// atomically as drafts; validation/freezing remain human-triggered.
//
// Since Issue #10 this answers 202 + job_id instead of blocking on the agent
// turn: one authoring turn takes minutes, the gateway used to answer 504 first,
// and r.Context() meant a closed tab cancelled the turn and lost the drafted
// cases. Poll GET /eval/jobs/{id} for the result (the same CaseAuthorResult shape
// this endpoint used to return).
func (h *Handlers) generateEvalCases(w http.ResponseWriter, r *http.Request) {
	if _, err := h.requireEval(); err != nil {
		writeJSON(w, nil, err)
		return
	}
	rt := h.currentEvalRuntime(r.Context())
	if rt == nil || rt.Author == nil {
		writeErr(w, http.StatusConflict, fmt.Errorf(
			"agent case generation needs a case author: it reuses the proposer agent. Open 评测角色 → 快速配置 and set the proposer first."))
		return
	}
	var body service.CaseAuthorInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid generate-cases payload: %w", err))
		return
	}
	h.submitEvalJob(w, r, service.EvalJobInput{
		SuiteID: r.PathValue("id"), Kind: service.EvalJobGenerateCases, Payload: body})
}

// validateEvalCase runs the two-sided check. Two executor/judge passes over one
// case are also a long turn, so it is a job too; the poller returns
// {"case":..., "failures":...} exactly as the synchronous response did.
func (h *Handlers) validateEvalCase(w http.ResponseWriter, r *http.Request) {
	es, _, _, err := h.requireEvalRuntime()
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	caseID := r.PathValue("id")
	owner, err := es.SuiteOfCase(r.Context(), caseID)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	h.submitEvalJob(w, r, service.EvalJobInput{
		SuiteID: owner, Kind: service.EvalJobValidate, SubjectID: caseID})
}

func (h *Handlers) freezeEvalSuite(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	su, err := es.FreezeSuite(r.Context(), r.PathValue("id"))
	writeJSON(w, su, err)
}

func (h *Handlers) listEvalRuns(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, perr := parseInt(raw); perr == nil {
			limit = n
		}
	}
	runs, err := es.ListRuns(r.Context(), r.PathValue("id"), limit)
	writeJSON(w, runs, err)
}

// runEvalRound starts one training round: baseline vs candidate, paired on the
// suite's frozen cases. The bytes are a patch list? No — a round needs versions,
// so the body carries baseline/candidate version ids.
func (h *Handlers) runEvalRound(w http.ResponseWriter, r *http.Request) {
	if _, _, _, err := h.requireEvalRuntime(); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	// Decode into a plain wire shape: RoundInput carries interfaces, and
	// decoding JSON straight into it would either fail or let a client inject
	// an executor. Executors always come from the daemon's configuration; the
	// worker rebuilds RoundInput at execution time.
	var wire service.EvalRoundJobPayload
	if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid round payload: %w", err))
		return
	}
	h.submitEvalJob(w, r, service.EvalJobInput{
		SuiteID: r.PathValue("id"), Kind: service.EvalJobRounds, Payload: wire})
}

func (h *Handlers) rejudgeEvalSuite(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireEvalJudge(); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	var body service.EvalRejudgeJobPayload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid rejudge payload: %w", err))
		return
	}
	h.submitEvalJob(w, r, service.EvalJobInput{
		SuiteID: r.PathValue("id"), Kind: service.EvalJobRejudge, Payload: body})
}

func (h *Handlers) listEvalConstraints(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	cs, err := es.ListConstraints(r.Context(), r.URL.Query().Get("project_id"))
	writeJSON(w, cs, err)
}

func (h *Handlers) addEvalConstraint(w http.ResponseWriter, r *http.Request) {
	es, err := h.requireEval()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	var body service.Constraint
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid constraint payload: %w", err))
		return
	}
	c, err := es.AddConstraint(r.Context(), body)
	writeJSON(w, c, err)
}

// proposeEvalPatch asks the configured proposer for ONE patch and stages it as
// a draft version. The proposer's reply is data; the platform validates it
// (V1–V6, V7) and a human still publishes.
func (h *Handlers) proposeEvalPatch(w http.ResponseWriter, r *http.Request) {
	if _, err := h.requireEval(); err != nil {
		writeJSON(w, nil, err)
		return
	}
	rt := h.currentEvalRuntime(r.Context())
	if rt == nil || rt.Proposer == nil {
		writeErr(w, http.StatusConflict, errEvalNotConfigured("a proposer"))
		return
	}
	var body struct {
		BaseVersionID string `json:"base_version_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid propose payload: %w", err))
		return
	}
	if body.BaseVersionID == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("base_version_id is required"))
		return
	}
	h.submitEvalJob(w, r, service.EvalJobInput{
		SuiteID: r.PathValue("id"), Kind: service.EvalJobPropose,
		Payload: service.EvalProposeJobPayload{BaseVersionID: body.BaseVersionID}})
}

func (h *Handlers) trainingStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, h.evalTrainingStatus(r.Context()), nil)
}

func (h *Handlers) evalTrainingStatus(ctx context.Context) map[string]any {
	out := map[string]any{}
	training, judge, proposer, loaded := h.currentEvalConfigs(ctx)
	if !loaded || training == nil {
		out["executor"] = map[string]any{"configured": false, "reason": "training config is not loaded"}
	} else {
		name := h.roleName(ctx, training.AssigneeType, training.AssigneeID)
		out["executor"] = map[string]any{
			"configured":    training.Configured(),
			"reason":        training.MissingReason(),
			"budget_usd":    training.CaseBudget,
			"assignee_type": training.AssigneeType,
			"assignee_id":   training.AssigneeID,
			"assignee_name": name,
			"runtime_id":    h.roleRuntimeID(ctx, training.AssigneeType, training.AssigneeID),
		}
	}
	if !loaded || judge == nil {
		out["judge"] = map[string]any{"configured": false, "reason": "judge config is not loaded"}
	} else {
		out["judge"] = map[string]any{
			"configured": judge.Configured(), "reason": judge.MissingReason(),
			"budget_usd": judge.BudgetUSD, "timeout_seconds": judge.Timeout.Seconds(),
			"assignee_type": judge.AssigneeType, "assignee_id": judge.AssigneeID,
			"assignee_name": h.roleName(ctx, judge.AssigneeType, judge.AssigneeID),
			"runtime_id":    h.roleRuntimeID(ctx, judge.AssigneeType, judge.AssigneeID),
		}
	}
	if !loaded || proposer == nil {
		out["proposer"] = map[string]any{"configured": false, "reason": "proposer config is not loaded"}
	} else {
		out["proposer"] = map[string]any{
			"configured": proposer.Configured(), "reason": proposer.MissingReason(),
			"budget_usd": proposer.BudgetUSD, "timeout_seconds": proposer.Timeout.Seconds(),
			"assignee_type": proposer.AssigneeType, "assignee_id": proposer.AssigneeID,
			"assignee_name": h.roleName(ctx, proposer.AssigneeType, proposer.AssigneeID),
			"runtime_id":    h.roleRuntimeID(ctx, proposer.AssigneeType, proposer.AssigneeID),
		}
	}
	return out
}

// roleRuntimeID resolves an agent-backed eval role's runtime. Squad roles
// resolve through their leader elsewhere, so this returns "" for them rather
// than asserting a runtime the UI cannot verify here.
func (h *Handlers) roleRuntimeID(ctx context.Context, assigneeType, id string) string {
	if id == "" || strings.TrimSpace(assigneeType) == service.AssigneeTypeSquad || h.Agent == nil {
		return ""
	}
	a, err := h.Agent.Get(ctx, id)
	if err != nil {
		return ""
	}
	return a.RuntimeID
}

// roleName resolves an eval role's display name. The id is an agent or squad
// depending on assignee_type (the legacy default is agent). A missing target
// resolves to "" so the status endpoint still renders the id.
func (h *Handlers) roleName(ctx context.Context, assigneeType, id string) string {
	if id == "" {
		return ""
	}
	if strings.TrimSpace(assigneeType) == service.AssigneeTypeSquad {
		if h.Squad == nil {
			return ""
		}
		sq, err := h.Squad.Get(ctx, id)
		if err != nil {
			return ""
		}
		return sq.Name
	}
	return h.agentName(ctx, id)
}

func (h *Handlers) agentName(ctx context.Context, id string) string {
	if id == "" || h.Agent == nil {
		return ""
	}
	a, err := h.Agent.Get(ctx, id)
	if err != nil {
		return ""
	}
	return a.Name
}

// saveTrainingConfig is the quick-setup path: all three role ids are required,
// but they are deliberately allowed to be the same agent. The UI recommends
// distinct identities (proposer == judge becomes self-grading), while the
// platform no longer hard-rejects a shared agent.
func (h *Handlers) saveTrainingConfig(w http.ResponseWriter, r *http.Request) {
	if h.Settings == nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("settings are not configured"))
		return
	}
	if h.Agent == nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("agent service is not configured"))
		return
	}
	var body struct {
		ExecutorAgentID      string `json:"executor_agent_id"`
		JudgeAgentID         string `json:"judge_agent_id"`
		ProposerAgentID      string `json:"proposer_agent_id"`
		ExecutorAssigneeType string `json:"executor_assignee_type"`
		JudgeAssigneeType    string `json:"judge_assignee_type"`
		ProposerAssigneeType string `json:"proposer_assignee_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid training config payload: %w", err))
		return
	}
	// A role's identity may be an agent (legacy default) or a squad. The type is
	// optional: an old client that sends only ids keeps the agent contract.
	roles := []struct {
		idField, typeField string
		id, rawType        string
	}{
		{"executor_agent_id", "executor_assignee_type", body.ExecutorAgentID, body.ExecutorAssigneeType},
		{"judge_agent_id", "judge_assignee_type", body.JudgeAgentID, body.JudgeAssigneeType},
		{"proposer_agent_id", "proposer_assignee_type", body.ProposerAgentID, body.ProposerAssigneeType},
	}
	types := make([]string, len(roles))
	for i, role := range roles {
		id := strings.TrimSpace(role.id)
		if id == "" {
			writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError(role.idField))
			return
		}
		typ, ok := service.NormalizeAssigneeType(role.rawType)
		if !ok {
			writeErr(w, http.StatusBadRequest, service.NewValidationError(fmt.Sprintf("%s must be %q or %q", role.typeField, service.AssigneeTypeAgent, service.AssigneeTypeSquad)))
			return
		}
		switch typ {
		case service.AssigneeTypeSquad:
			if h.Squad == nil {
				writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("squad service is not configured"))
				return
			}
			if _, err := h.Squad.Get(r.Context(), id); err != nil {
				writeErr(w, http.StatusBadRequest, service.NewValidationError(fmt.Sprintf("%s references an unknown squad", role.idField)))
				return
			}
		default:
			if _, err := h.Agent.Get(r.Context(), id); err != nil {
				writeErr(w, http.StatusBadRequest, service.NewValidationError(fmt.Sprintf("%s references an unknown agent", role.idField)))
				return
			}
		}
		types[i] = typ
	}
	for _, kv := range [][2]string{
		{service.TrainingAssigneeTypeSetting, types[0]},
		{service.TrainingAssigneeIDSetting, strings.TrimSpace(body.ExecutorAgentID)},
		{service.JudgeAssigneeTypeSetting, types[1]},
		{service.JudgeAssigneeIDSetting, strings.TrimSpace(body.JudgeAgentID)},
		{service.ProposerAssigneeTypeSetting, types[2]},
		{service.ProposerAssigneeIDSetting, strings.TrimSpace(body.ProposerAgentID)},
	} {
		if err := h.Settings.Set(r.Context(), kv[0], kv[1]); err != nil {
			writeJSON(w, nil, err)
			return
		}
	}
	writeJSON(w, h.evalTrainingStatus(r.Context()), nil)
}

// parseInt avoids importing strconv twice in this file's callers.
func parseInt(s string) (int, error) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, err
	}
	return n, nil
}
