package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Sinkear/workloop/internal/service"
)

// promoteAssetRequest is the human promotion of one frozen goal artifact into
// the project's durable assets.
type promoteAssetRequest struct {
	ArtifactID string `json:"artifact_id"`
	Path       string `json:"path"`
	Note       string `json:"note,omitempty"`
}

// promoteProjectAsset copies an artifact into a new immutable asset version
// and makes it current.
//
//	POST /projects/{id}/assets/promote
func (h *Handlers) promoteProjectAsset(w http.ResponseWriter, r *http.Request) {
	if h.Assets == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("项目资产服务未配置"))
		return
	}
	var req promoteAssetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	version, err := h.Assets.Promote(r.Context(), r.PathValue("id"), req.ArtifactID, req.Path, req.Note)
	if errors.Is(err, service.ErrWorkspaceUnsupported) {
		writeErr(w, http.StatusNotFound, errors.New("项目资产只支持无仓库项目"))
		return
	}
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"version": version}, nil)
}

// listProjectAssetVersions returns the promotion history.
//
//	GET /projects/{id}/assets/versions
func (h *Handlers) listProjectAssetVersions(w http.ResponseWriter, r *http.Request) {
	if h.Assets == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("项目资产服务未配置"))
		return
	}
	out, err := h.Assets.ListVersions(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}
