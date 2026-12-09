package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

// Phase E HTTP surface: authoring a case set works without an executor; the
// two execution endpoints answer 409 naming the missing half (a judge) instead
// of running a round whose qualitative points would be silently "unknown".
func TestEvalHTTPRoutes(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	bus := events.NewBus()
	domainSvc := service.NewDomainService(st, bus)
	dom, err := domainSvc.Create(ctx, service.Domain{
		Name: "eval-http", GitURL: "https://example.com/eval-http.git", GitIdentity: "t <t@t>",
	})
	if err != nil {
		t.Fatalf("seed domain: %v", err)
	}

	// CreateSuite now verifies the pinned version exists; plant it directly so
	// the HTTP test does not need a full workflow authoring round.
	now := "2026-01-01T00:00:00Z"
	if _, err := st.DB().Exec(`INSERT INTO blueprint (id,name,created_at) VALUES ('bp-1','bp-1',?)`, now); err != nil {
		t.Fatalf("seed blueprint: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO blueprint_version (id,blueprint_id,version,content,content_hash,status,created_at)
		VALUES ('bv-1','bp-1',1,'{"nodes":[],"edges":[]}','seed','published',?)`, now); err != nil {
		t.Fatalf("seed version: %v", err)
	}

	h := &Handlers{
		Eval:     service.NewEvalService(st, bus),
		Training: &service.TrainingConfig{AssigneeType: "agent", CaseBudget: 1},
	}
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

	rec := call(t, http.MethodPost, "/eval/suites",
		`{"project_id":"`+dom.ID+`","blueprint_version_id":"bv-1","source":"conversation"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create suite: %d %s", rec.Code, rec.Body.String())
	}
	var suite service.EvalSuite
	if err := json.Unmarshal(rec.Body.Bytes(), &suite); err != nil {
		t.Fatalf("decode suite: %v", err)
	}
	if suite.Version != 1 || suite.Status != service.SuiteDraft {
		t.Fatalf("suite = %+v", suite)
	}

	rec = call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/cases",
		`{"title":"rule only","prompt":"do the thing","points":[{"kind":"functional","text":"nonempty artifact","mandatory":true,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add case: %d %s", rec.Code, rec.Body.String())
	}

	rec = call(t, http.MethodGet, "/eval/suites/"+suite.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get suite: %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Suite service.EvalSuite  `json:"suite"`
		Cases []service.EvalCase `json:"cases"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Cases) != 1 || len(detail.Cases[0].Points) != 1 {
		t.Fatalf("detail = %+v", detail)
	}

	// Execution without a judge: 409, and the message names what is missing.
	rec = call(t, http.MethodPost, "/eval/cases/"+detail.Cases[0].ID+"/validate", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("validate without judge: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "judge") {
		t.Fatalf("409 must name the judge: %s", rec.Body.String())
	}

	rec = call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/rounds",
		`{"baseline_version_id":"v1","candidate_version_id":"v2"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("round without judge: %d %s", rec.Code, rec.Body.String())
	}

	// A rubric point with a shell command instead of a rule: 400 at write
	// time, not a mystery unknown at run time.
	rec = call(t, http.MethodPost, "/eval/suites/"+suite.ID+"/cases",
		`{"title":"bad ref","prompt":"x","points":[{"kind":"functional","text":"build","mandatory":true,"check_kind":"rule","check_ref":"go build ./...","evidence_hint":"log"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad rule ref: %d %s", rec.Code, rec.Body.String())
	}

	rec = call(t, http.MethodGet, "/eval/training", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("training status: %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	for _, part := range []string{"executor", "judge", "proposer"} {
		if status[part]["configured"] != false {
			t.Fatalf("%s should be unconfigured in this test: %+v", part, status)
		}
		if !strings.Contains(status[part]["reason"].(string), "set ") && !strings.Contains(status[part]["reason"].(string), "not loaded") {
			t.Fatalf("%s reason must name what to set: %+v", part, status[part])
		}
	}
}

func TestSaveTrainingConfigAllowsSharedAgent(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	now := "2026-01-01T00:00:00Z"
	if _, err := st.DB().Exec(`INSERT INTO runtime (id,name,created_at) VALUES ('rt-eval','rt-eval',?)`, now); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	for _, id := range []string{"a-exec", "a-judge", "a-prop"} {
		if _, err := st.DB().Exec(
			`INSERT INTO agent (id,name,runtime_id,created_at) VALUES (?,?, 'rt-eval',?)`,
			id, id, now); err != nil {
			t.Fatalf("seed agent %s: %v", id, err)
		}
	}

	bus := events.NewBus()
	h := &Handlers{
		Store:    st,
		Agent:    service.NewAgentService(st, bus),
		Goal:     service.NewGoalService(st, bus),
		Settings: service.NewSettingsService(st),
		Eval:     service.NewEvalService(st, bus),
	}
	mux := http.NewServeMux()
	h.Mount(mux)
	req := httptest.NewRequest(http.MethodPut, "/eval/training",
		strings.NewReader(`{"executor_agent_id":"a-exec","judge_agent_id":"a-exec","proposer_agent_id":"a-exec"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save shared agent config: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/eval/training", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("training status: %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	for _, role := range []string{"executor", "judge", "proposer"} {
		if status[role]["configured"] != true {
			t.Fatalf("%s should be configured after save: %+v", role, status[role])
		}
		if status[role]["assignee_id"] != "a-exec" {
			t.Fatalf("%s assignee = %+v", role, status[role])
		}
		if status[role]["assignee_name"] != "a-exec" {
			t.Fatalf("%s name = %+v", role, status[role])
		}
	}
}

// The eval page no longer asks the operator to pick three agents: when no
// explicit training identity is saved, the status resolves the global builtin
// roles so the page only has to gate on runtime readiness.
func TestTrainingStatusFallsBackToBuiltinRoles(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	now := "2026-01-01T00:00:00Z"
	if _, err := st.DB().Exec(`INSERT INTO runtime (id,name,created_at) VALUES ('rt-builtin','rt-builtin',?)`, now); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	builtin := map[string]string{
		service.BuiltinRoleExecutor: "ag-executor",
		service.BuiltinRoleJudge:    "ag-judge",
		service.BuiltinRoleProposer: "ag-proposer",
	}
	for role, id := range builtin {
		if _, err := st.DB().Exec(
			`INSERT INTO agent (id,name,builtin_role,runtime_id,max_concurrent,created_at)
			 VALUES (?,?,?,'rt-builtin',1,?)`, id, id, role, now); err != nil {
			t.Fatalf("seed builtin %s: %v", role, err)
		}
	}

	bus := events.NewBus()
	h := &Handlers{
		Agent:    service.NewAgentService(st, bus),
		Settings: service.NewSettingsService(st),
		Eval:     service.NewEvalService(st, bus),
	}
	mux := http.NewServeMux()
	h.Mount(mux)
	req := httptest.NewRequest(http.MethodGet, "/eval/training", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("training status: %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	for role, id := range builtin {
		got := status[role]
		if got["configured"] != true {
			t.Fatalf("%s must fall back to the builtin agent: %+v", role, got)
		}
		if got["assignee_id"] != id {
			t.Fatalf("%s assignee = %+v, want %s", role, got, id)
		}
		if got["runtime_id"] != "rt-builtin" {
			t.Fatalf("%s runtime = %+v, want rt-builtin", role, got)
		}
	}
}

func TestSaveTrainingConfigAcceptsSquadIdentity(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	now := "2026-01-01T00:00:00Z"
	if _, err := st.DB().Exec(`INSERT INTO runtime (id,name,created_at) VALUES ('rt-eval','rt-eval',?)`, now); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	for _, id := range []string{"a-judge", "a-prop"} {
		if _, err := st.DB().Exec(`INSERT INTO agent (id,name,runtime_id,created_at) VALUES (?,?, 'rt-eval',?)`, id, id, now); err != nil {
			t.Fatalf("seed agent %s: %v", id, err)
		}
	}
	if _, err := st.DB().Exec(`INSERT INTO squad (id,name,leader_id,created_at) VALUES ('sq-exec','sq-exec','a-judge',?)`, now); err != nil {
		t.Fatalf("seed squad: %v", err)
	}

	bus := events.NewBus()
	h := &Handlers{
		Store:    st,
		Agent:    service.NewAgentService(st, bus),
		Squad:    service.NewSquadService(st, bus),
		Settings: service.NewSettingsService(st),
		Eval:     service.NewEvalService(st, bus),
	}
	mux := http.NewServeMux()
	h.Mount(mux)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/eval/training", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := put(`{"executor_agent_id":"sq-exec","executor_assignee_type":"squad","judge_agent_id":"a-judge","proposer_agent_id":"a-prop"}`); rec.Code != http.StatusOK {
		t.Fatalf("save squad executor: %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]map[string]any
	req := httptest.NewRequest(http.MethodGet, "/eval/training", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status["executor"]["assignee_type"] != service.AssigneeTypeSquad || status["executor"]["assignee_id"] != "sq-exec" {
		t.Fatalf("executor identity = %+v, want squad/sq-exec", status["executor"])
	}
	if status["executor"]["assignee_name"] != "sq-exec" {
		t.Fatalf("squad assignee_name = %+v, want sq-exec", status["executor"])
	}
	if status["judge"]["assignee_type"] != service.AssigneeTypeAgent {
		t.Fatalf("omitted type must default to agent, got %+v", status["judge"])
	}

	if rec := put(`{"executor_agent_id":"a-judge","executor_assignee_type":"robot","judge_agent_id":"a-judge","proposer_agent_id":"a-prop"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid type must be 400, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := put(`{"executor_agent_id":"missing-squad","executor_assignee_type":"squad","judge_agent_id":"a-judge","proposer_agent_id":"a-prop"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown squad must be 400, got %d %s", rec.Code, rec.Body.String())
	}
}

type acceptJudge struct{}

func (acceptJudge) JudgeCase(_ context.Context, _ service.CaseInput, _ string, points []service.EvalPoint) ([]service.PointVerdict, error) {
	out := make([]service.PointVerdict, 0, len(points))
	for _, p := range points {
		out = append(out, service.PointVerdict{PointID: p.ID, Verdict: service.VerdictPass, Evidence: []string{"test"}})
	}
	return out, nil
}

// Re-judging replays stored artifacts, so a live executor is not part of its
// dependency: only a judge is required. A round still needs both.
func TestRejudgeNeedsOnlyAJudge(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	h := &Handlers{Eval: service.NewEvalService(st, events.NewBus()),
		EvalExec: &service.EvalRuntime{Judge: acceptJudge{}}}
	if _, judge, err := h.requireEvalJudge(); err != nil || judge == nil {
		t.Fatalf("rejudge must work with just a judge: %v", err)
	}
	if _, _, _, err := h.requireEvalRuntime(); err == nil {
		t.Fatal("a round still requires an executor")
	}
}
