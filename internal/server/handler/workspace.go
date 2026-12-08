package handler

import (
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sinkear/workloop/internal/service"
)

// getGoalWorkspace lists one directory of a scratch goal's sandbox;
// materials/ and assets/ inside it are links to the project-level versions.
//
//	GET /goals/{id}/workspace?path=<relative dir>
func (h *Handlers) getGoalWorkspace(w http.ResponseWriter, r *http.Request) {
	if h.Workspace == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("工作区服务未配置"))
		return
	}
	listing, err := h.Workspace.ListGoal(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"), 500)
	if errors.Is(err, service.ErrWorkspaceUnsupported) {
		writeErr(w, http.StatusNotFound, errors.New("工作区视图目前只支持无仓库项目；代码项目请在工作流 / 变更里查看"))
		return
	}
	writeJSON(w, listing, err)
}

// getGoalWorkspaceFile serves one sandbox file.
//
//	GET /goals/{id}/workspace/file?path=<relative file>&download=1
func (h *Handlers) getGoalWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	if h.Workspace == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("工作区服务未配置"))
		return
	}
	file, err := h.Workspace.ReadGoalFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"), 2<<20)
	if errors.Is(err, service.ErrWorkspaceUnsupported) {
		writeErr(w, http.StatusNotFound, errors.New("工作区视图目前只支持无仓库项目；代码项目请在工作流 / 变更里查看"))
		return
	}
	serveWorkspaceFile(w, r, file, err)
}

// getProjectWorkspace lists one directory of a scratch project's root:
// materials/ (pinned inputs), assets/ (promoted versions) and goals/.
//
//	GET /projects/{id}/workspace?path=<relative dir>
func (h *Handlers) getProjectWorkspace(w http.ResponseWriter, r *http.Request) {
	if h.Workspace == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("工作区服务未配置"))
		return
	}
	listing, err := h.Workspace.ListProject(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"), 500)
	if errors.Is(err, service.ErrWorkspaceUnsupported) {
		writeErr(w, http.StatusNotFound, errors.New("项目工作区目前只支持无仓库项目；代码项目请在工作流 / 变更里查看"))
		return
	}
	writeJSON(w, listing, err)
}

// getProjectWorkspaceFile serves one project-level file (materials/assets).
//
//	GET /projects/{id}/workspace/file?path=<relative file>&download=1
func (h *Handlers) getProjectWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	if h.Workspace == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("工作区服务未配置"))
		return
	}
	file, err := h.Workspace.ReadProjectFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"), 2<<20)
	if errors.Is(err, service.ErrWorkspaceUnsupported) {
		writeErr(w, http.StatusNotFound, errors.New("项目工作区目前只支持无仓库项目；代码项目请在工作流 / 变更里查看"))
		return
	}
	serveWorkspaceFile(w, r, file, err)
}

func serveWorkspaceFile(w http.ResponseWriter, r *http.Request, file *service.WorkspaceFile, err error) {
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	download := r.URL.Query().Get("download") == "1"
	w.Header().Set("Content-Type", safeArtifactContentType(file.ContentType, download))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Agent output is untrusted: sandbox inline responses so an HTML/SVG file
	// cannot run scripts in the platform's origin.
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	name := file.Path
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if disp := workspaceDisposition(disposition, name); disp != "" {
		w.Header().Set("Content-Disposition", disp)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(file.Data)))
	_, _ = w.Write(file.Data)
}

// workspaceDisposition encodes an untrusted filename safely. Control chars and
// quotes/backslashes are dropped; RFC 2231 non-ASCII encoding comes from mime.
func workspaceDisposition(kind, name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		return kind
	}
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind
}
