package handler

import (
	"net/http"
	"strconv"
)

// trainingLifecycle returns the per-goal training loop (suite → task →
// analysis → findings → admission → next round) for the Loop 工作台 training
// tab. Read-only: decisions still happen on the training detail page.
func (h *Handlers) trainingLifecycle(w http.ResponseWriter, r *http.Request) {
	if h.RSI == nil {
		writeJSON(w, map[string]any{"loops": []any{}}, nil)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	out, err := h.RSI.Lifecycle(r.Context(), r.URL.Query().Get("project_id"), days)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"loops": out}, nil)
}
