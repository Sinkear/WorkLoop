package handler

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Sinkear/workloop/internal/service"
)

// Chat turn log (Issue #4, defect 1): the server-side, replayable record of a
// conversation's turns. Unlike chat_conversation.messages (an opaque client
// blob), these endpoints let any client — and QA — read what the runtime
// actually saw and can replay:
//
//	GET    /chat/conversations/{id}/turns?agent_id=&limit=   summary + window
//	POST   /chat/conversations/{id}/turns                    append one turn
//	GET    /chat/conversations/{id}/replay?agent_id=&limit=  prompt-assembly view
//	DELETE /chat/conversations/{id}/turns                    clear the log

func (h *Handlers) listChatTurns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("id"))
		return
	}
	limit := queryInt(r, "limit", 0)
	out, err := h.ChatTurns.Replay(r.Context(), id, r.URL.Query().Get("agent_id"), limit)
	writeJSON(w, out, err)
}

func (h *Handlers) appendChatTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("id"))
		return
	}
	var in service.ChatTurn
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	in.ConversationID = id
	seq, err := h.ChatTurns.Append(r.Context(), in)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"conversation_id": id, "seq": seq}, nil)
}

// getChatReplay is the explicit prompt-assembly view. It reuses the Replay
// service call but defaults to a smaller window (40 turns), which is the shape
// a continuation injects rather than the full 200-turn audit window.
func (h *Handlers) getChatReplay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("id"))
		return
	}
	limit := queryInt(r, "limit", 40)
	out, err := h.ChatTurns.Replay(r.Context(), id, r.URL.Query().Get("agent_id"), limit)
	writeJSON(w, out, err)
}

func (h *Handlers) deleteChatTurns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("id"))
		return
	}
	if err := h.ChatTurns.DeleteConversation(r.Context(), id); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func queryInt(r *http.Request, key string, fallback int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}
