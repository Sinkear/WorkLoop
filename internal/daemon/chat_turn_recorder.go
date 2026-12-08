package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/service"
)

// chatTurnRecorder is the per-chat, read-only copy of the ACP stream that the
// daemon persists into chat_turn (Issue #4, defect 1).
//
// The relay itself stays pass-through: frames are NEVER rewritten or dropped
// because of this recorder. It only derives two things from frames that already
// pass through — the user's turn (web→machine session/prompt) and the agent's
// reply text (machine→daemon session/update agent_message chunks) — and writes
// them at the turn boundary (the prompt's JSON-RPC response, the next prompt,
// or the chat closing). Recording failures are logged at WARN and never block
// the user's turn; a chat without a conversation id records nothing, which
// keeps the legacy pass-through behavior for clients that do not send one.
type chatTurnRecorder struct {
	svc            *service.ChatTurnService
	conversationID string
	agentID        string

	mu        sync.Mutex
	sessionID string
	user      string
	assistant strings.Builder
}

// chatTurnBufferMax caps the assistant buffer: a tool-heavy reply can be
// megabytes, and the replayable log only needs the tail (the conclusion).
const chatTurnBufferMax = 16 << 10

func newChatTurnRecorder(svc *service.ChatTurnService, conversationID, agentID string) *chatTurnRecorder {
	if svc == nil || strings.TrimSpace(conversationID) == "" {
		return nil
	}
	return &chatTurnRecorder{svc: svc, conversationID: strings.TrimSpace(conversationID), agentID: agentID}
}

// observeWebFrame inspects one web→machine frame (called from ChatWrite before
// the frame is forwarded). Only session/prompt is interesting: it starts a
// turn and carries the ACP session id the turn runs in.
func (r *chatTurnRecorder) observeWebFrame(frame []byte) {
	if r == nil {
		return
	}
	var msg struct {
		Method string `json:"method"`
		Params struct {
			SessionID string          `json:"sessionId"`
			Prompt    json.RawMessage `json:"prompt"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil || msg.Method != "session/prompt" {
		return
	}
	text := promptText(msg.Params.Prompt)
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := strings.TrimSpace(msg.Params.SessionID); s != "" {
		r.sessionID = s
	}
	if r.user != "" || r.assistant.Len() > 0 {
		r.flushLocked()
	}
	r.user = text
	r.assistant.Reset()
}

// observeMachineFrame inspects one machine→daemon frame. session/new's result
// teaches the recorder the ACP session id; session/update chunks accumulate the
// reply; any response frame ends the assistant turn (the turn boundary).
func (r *chatTurnRecorder) observeMachineFrame(frame []byte) {
	if r == nil {
		return
	}
	var msg struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		} `json:"params"`
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if msg.Method == "" && len(msg.ID) > 0 {
		// A JSON-RPC response: session/new answers the session anchor, any
		// other response (the prompt's) closes the assistant turn.
		if s := strings.TrimSpace(msg.Result.SessionID); s != "" {
			r.sessionID = s
		}
		if r.assistant.Len() > 0 {
			r.flushLocked()
		}
		return
	}
	if s := strings.TrimSpace(msg.Params.SessionID); s != "" {
		r.sessionID = s
	}
	if msg.Method != "session/update" {
		return
	}
	if msg.Params.Update.SessionUpdate != "agent_message_chunk" ||
		msg.Params.Update.Content.Type != "text" {
		return
	}
	text := msg.Params.Update.Content.Text
	if text == "" {
		return
	}
	if r.assistant.Len()+len(text) > chatTurnBufferMax {
		current := r.assistant.String()
		trimmed := current[len(current)-chatTurnBufferMax/2:]
		r.assistant.Reset()
		r.assistant.WriteString(trimmed)
	}
	r.assistant.WriteString(text)
}

// flush writes the pending user turn and (if any) the assistant reply, in
// order. Failures are logged and dropped: the relay never fails because the
// audit copy did.
func (r *chatTurnRecorder) flush() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushLocked()
}

func (r *chatTurnRecorder) flushLocked() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessionID := r.sessionID
	if r.user != "" {
		if _, err := r.svc.Append(ctx, service.ChatTurn{
			ConversationID: r.conversationID,
			AgentID:        r.agentID,
			SessionID:      sessionID,
			Role:           service.ChatTurnRoleUser,
			Text:           r.user,
		}); err != nil {
			logging.Warnf("chat: %s record user turn: %v", r.conversationID, err)
		}
		r.user = ""
	}
	if r.assistant.Len() > 0 {
		if _, err := r.svc.Append(ctx, service.ChatTurn{
			ConversationID: r.conversationID,
			AgentID:        r.agentID,
			SessionID:      sessionID,
			Role:           service.ChatTurnRoleAssistant,
			Text:           r.assistant.String(),
		}); err != nil {
			logging.Warnf("chat: %s record assistant turn: %v", r.conversationID, err)
		}
		r.assistant.Reset()
	}
}

// promptText joins the text blocks of an ACP prompt array. Non-text blocks
// (images, resources) are skipped: the replayable log is a text digest.
func promptText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
