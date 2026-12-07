package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Sinkear/workloop/internal/service"
)

// ── templates (GitCode YAML 模板：列表 / 详情 / 刷新 / apply) ──

// listTemplates returns the cached template metadata. ?type=squad|project
// filters (full kind strings also accepted; ” = all).
func (h *Handlers) listTemplates(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	out, err := h.Templates.List(r.Context(), r.URL.Query().Get("type"))
	writeJSON(w, out, err)
}

// getTemplate returns one template in full: metadata + raw YAML + JSON spec.
func (h *Handlers) getTemplate(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	out, err := h.Templates.Get(r.Context(), r.PathValue("kind"), r.PathValue("id"))
	writeJSON(w, out, err)
}

// getTemplateRepo reports the configured practice-library source. Empty
// git_url means "no source configured" — the practice library then shows its
// configure-your-source empty state instead of a fetch error.
func (h *Handlers) getTemplateRepo(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	cfg, err := h.Templates.RepoConfig(r.Context())
	writeJSON(w, cfg, err)
}

// putTemplateRepo saves the source ({git_url, branch}); the caller then
// POSTs /templates/refresh to pull the first snapshot.
func (h *Handlers) putTemplateRepo(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	var cfg service.TemplateRepoConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.Templates.SetRepoConfig(r.Context(), cfg); err != nil {
		writeJSON(w, nil, err)
		return
	}
	saved, err := h.Templates.RepoConfig(r.Context())
	writeJSON(w, saved, err)
}

// refreshTemplates force-refetches the template repo (body.token optional —
// private template repos need it; public repos pass nothing).
func (h *Handlers) refreshTemplates(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // empty body = public repo
	out, err := h.Templates.Refresh(r.Context(), body.Token)
	writeJSON(w, out, err)
}

// clearTemplateApplied removes a template's “已加入” badge without deleting
// the copy the apply created. It is the supported “revert the badge” path:
// the frontend disables apply while a badge exists, so without this the user
// is stuck when a legacy/derived badge points at a still-existing project.
func (h *Handlers) clearTemplateApplied(w http.ResponseWriter, r *http.Request) {
	if h.Templates == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template service not configured"))
		return
	}
	kind := r.PathValue("kind")
	id := r.PathValue("id")
	if err := h.Templates.ClearApplied(r.Context(), kind, id); err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "kind": kind, "id": id}, nil)
}

// applySquadTemplate applies a squad template: agents → squad → members.
func (h *Handlers) applySquadTemplate(w http.ResponseWriter, r *http.Request) {
	if h.TemplateApply == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template apply service not configured"))
		return
	}
	var ov service.ApplySquadOverrides
	if err := json.NewDecoder(r.Body).Decode(&ov); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.TemplateApply.ApplySquad(r.Context(), r.PathValue("id"), ov)
	writeJSON(w, out, err)
}

// applyProjectTemplate applies a project template: repo → domain → team →
// goals → schedules.
func (h *Handlers) applyProjectTemplate(w http.ResponseWriter, r *http.Request) {
	if h.TemplateApply == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template apply service not configured"))
		return
	}
	var ov service.ApplyProjectOverrides
	if err := json.NewDecoder(r.Body).Decode(&ov); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.TemplateApply.ApplyProject(r.Context(), r.PathValue("id"), ov)
	writeJSON(w, out, err)
}

// applyAgentTemplate applies an agent template: agent → same-named scratch
// domain → suggested goal prompt.
func (h *Handlers) applyAgentTemplate(w http.ResponseWriter, r *http.Request) {
	if h.TemplateApply == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template apply service not configured"))
		return
	}
	var ov service.ApplyAgentOverrides
	if err := json.NewDecoder(r.Body).Decode(&ov); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.TemplateApply.ApplyAgent(r.Context(), r.PathValue("id"), ov)
	writeJSON(w, out, err)
}

// applyWorkflowTemplate turns a workflow-template into a squad-owned blueprint:
// resolve the owning squad, rewrite agent:<name> placeholders to real ids,
// validate, create draft v1 and publish (optional, default true).
func (h *Handlers) applyWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	if h.TemplateApply == nil || h.Blueprint == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("template apply service not configured"))
		return
	}
	var ov service.ApplyWorkflowOverrides
	if err := json.NewDecoder(r.Body).Decode(&ov); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	svc := service.NewPracticeImportService(h.TemplateApply, h.Blueprint)
	out, err := svc.ApplyWorkflowTemplate(r.Context(), r.PathValue("id"), ov)
	writeJSON(w, out, err)
}

// ── practice package import (local JSON, no GitCode source required) ──

// previewTemplateImport validates a practice package and reports what an
// import would create, without writing anything.
func (h *Handlers) previewTemplateImport(w http.ResponseWriter, r *http.Request) {
	svc := h.practiceImportService(w)
	if svc == nil {
		return
	}
	req, ok := decodePracticeImportRequest(w, r)
	if !ok {
		return
	}
	out, err := svc.Preview(r.Context(), req)
	writeJSON(w, out, err)
}

// importTemplate imports copies of a practice package's contents.
func (h *Handlers) importTemplate(w http.ResponseWriter, r *http.Request) {
	svc := h.practiceImportService(w)
	if svc == nil {
		return
	}
	req, ok := decodePracticeImportRequest(w, r)
	if !ok {
		return
	}
	out, err := svc.Import(r.Context(), req)
	writeJSON(w, out, err)
}

func (h *Handlers) practiceImportService(w http.ResponseWriter) *service.PracticeImportService {
	if h.TemplateApply == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("实践库导入暂不可用：实践库服务未配置"))
		return nil
	}
	return service.NewPracticeImportService(h.TemplateApply, h.Blueprint)
}

func decodePracticeImportRequest(w http.ResponseWriter, r *http.Request) (service.PracticeImportRequest, bool) {
	var req service.PracticeImportRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, service.NewCodedError(service.CodeTemplateInvalid, "导入请求不是合法的 JSON："+err.Error()))
		return req, false
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, service.NewCodedError(service.CodeTemplateInvalid, "导入请求 JSON 结尾存在多余内容"))
		return req, false
	}
	return req, true
}
