package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// listGoalArtifacts returns the goal's frozen outputs (metadata only).
//
//	GET /goals/{id}/artifacts
func (h *Handlers) listGoalArtifacts(w http.ResponseWriter, r *http.Request) {
	if h.Artifacts == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("交付物服务未配置"))
		return
	}
	out, err := h.Artifacts.ListByGoal(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listRunArtifacts returns one run's frozen outputs (metadata only).
//
//	GET /runs/{id}/artifacts
func (h *Handlers) listRunArtifacts(w http.ResponseWriter, r *http.Request) {
	if h.Artifacts == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("交付物服务未配置"))
		return
	}
	out, err := h.Artifacts.ListByRun(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listProjectArtifacts returns the project's artifact catalog (all goals, or
// one goal via ?goal_id=). This is the project-level view over per-goal
// snapshots.
//
//	GET /projects/{id}/artifacts?goal_id=<optional>
func (h *Handlers) listProjectArtifacts(w http.ResponseWriter, r *http.Request) {
	if h.Artifacts == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("交付物服务未配置"))
		return
	}
	out, err := h.Artifacts.ListByProject(r.Context(), r.PathValue("id"), r.URL.Query().Get("goal_id"))
	writeJSON(w, out, err)
}

// getArtifact serves one immutable snapshot.
//
//	GET /artifacts/{id}            inline-safe preview
//	GET /artifacts/{id}?download=1 original bytes as attachment
func (h *Handlers) getArtifact(w http.ResponseWriter, r *http.Request) {
	if h.Artifacts == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("交付物服务未配置"))
		return
	}
	a, err := h.Artifacts.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	data, err := a.Decode()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	download := r.URL.Query().Get("download") == "1"
	contentType := safeArtifactContentType(a.MediaType, download)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Agent output is untrusted: even a same-origin HTML/SVG must not run
	// scripts in the platform's origin. Sandbox every inline response.
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("ETag", `"`+a.SHA256+`"`)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	name := a.Name
	if a.Path != "" {
		if i := strings.LastIndex(a.Path, "/"); i >= 0 {
			name = a.Path[i+1:]
		} else {
			name = a.Path
		}
	}
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	if name != "" {
		w.Header().Set("Content-Disposition", disposition+`; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// safeArtifactContentType only echoes raster images and plain text; HTML/SVG
// and unknown binaries are forced to text/plain or an attachment. The UI
// renders Markdown itself from the text, so raw content never needs a risky
// browser-executable type.
func safeArtifactContentType(mediaType string, download bool) string {
	if download {
		return "application/octet-stream"
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	switch {
	case mt == "image/png", mt == "image/jpeg", mt == "image/gif", mt == "image/webp", mt == "image/bmp":
		return mt
	case strings.HasPrefix(mt, "text/"), mt == "application/json", mt == "application/xml":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}
