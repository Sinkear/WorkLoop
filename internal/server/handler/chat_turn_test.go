package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

// The turn log's HTTP contract (Issue #4): a client (or QA) can append a turn,
// read the replayed window + session anchor, and clear it.
func TestChatTurnEndpoints(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	h := &Handlers{ChatTurns: service.NewChatTurnService(st)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat/conversations/{id}/turns", h.appendChatTurn)
	mux.HandleFunc("GET /chat/conversations/{id}/turns", h.listChatTurns)
	mux.HandleFunc("GET /chat/conversations/{id}/replay", h.getChatReplay)
	mux.HandleFunc("DELETE /chat/conversations/{id}/turns", h.deleteChatTurns)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/chat/conversations/c1/turns", strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(`{"agent_id":"a1","session_id":"s1","role":"user","text":"第一轮"}`); rec.Code != http.StatusOK {
		t.Fatalf("append user: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"agent_id":"a1","session_id":"s1","role":"assistant","text":"好的"}`); rec.Code != http.StatusOK {
		t.Fatalf("append assistant: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"role":"summary","text":"差点被写成第二份摘要"}`); rec.Code == http.StatusOK {
		t.Fatal("client must not be able to append a summary row")
	}

	req := httptest.NewRequest(http.MethodGet, "/chat/conversations/c1/turns?agent_id=a1", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list turns: %d %s", rec.Code, rec.Body.String())
	}
	var replay service.ChatTurnReplay
	if err := json.Unmarshal(rec.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replay.Total != 2 || len(replay.Turns) != 2 {
		t.Fatalf("want 2 turns, got %+v", replay)
	}
	if replay.SessionID != "s1" {
		t.Fatalf("session anchor = %q, want s1", replay.SessionID)
	}
	if replay.Turns[0].ConversationID != "c1" {
		t.Fatalf("path id must scope the turn, got %+v", replay.Turns[0])
	}

	req = httptest.NewRequest(http.MethodGet, "/chat/conversations/c1/replay?agent_id=a1&limit=1", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode replay view: %v", err)
	}
	if len(replay.Turns) != 1 {
		t.Fatalf("limit=1 replay returned %d turns", len(replay.Turns))
	}

	req = httptest.NewRequest(http.MethodDelete, "/chat/conversations/c1/turns", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete turns: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/chat/conversations/c1/turns", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode after delete: %v", err)
	}
	if replay.Total != 0 || len(replay.Turns) != 0 {
		t.Fatalf("turn log not cleared: %+v", replay)
	}
}

// Deleting a conversation must clear its turn log too, or the deleted
// conversation resurfaces through the replay endpoint.
func TestDeleteChatConversationClearsTurns(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	turns := service.NewChatTurnService(st)
	if _, err := turns.Append(t.Context(), service.ChatTurn{
		ConversationID: "c9", Role: service.ChatTurnRoleUser, Text: "走之前说一句",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	history := service.NewChatHistoryService(st)
	if _, err := history.Save(t.Context(), service.ChatConversation{ChatConversationMeta: service.ChatConversationMeta{ID: "c9"}}); err != nil {
		t.Fatalf("save conversation: %v", err)
	}
	if err := history.Delete(t.Context(), "c9"); err != nil {
		t.Fatalf("delete conversation: %v", err)
	}
	rp, err := turns.Replay(t.Context(), "c9", "", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if rp.Total != 0 || len(rp.Turns) != 0 {
		t.Fatalf("deleted conversation still replayable: %+v", rp)
	}
}
