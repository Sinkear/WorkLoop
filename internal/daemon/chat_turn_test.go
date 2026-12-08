package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

func newDaemonTurnFixture(t *testing.T) (*service.ChatTurnService, *chatTurnRecorder) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	svc := service.NewChatTurnService(st)
	rec := newChatTurnRecorder(svc, "conv-1", "agent-1")
	if rec == nil {
		t.Fatal("recorder must be created for a conversation-anchored chat")
	}
	return svc, rec
}

// A chat turn is recorded from the pass-through stream: the web's session/prompt
// is the user turn, the machine's agent_message chunks are the reply, and the
// prompt's JSON-RPC response is the turn boundary.
func TestChatTurnRecorderCapturesTurn(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)

	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"帮我提个 VOD 上去"}]}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"好的，"}}}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"产品就是 workloop。"}}}}`))
	// Thoughts and tools are not part of the reply digest.
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking..."}}}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`))

	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 2 {
		t.Fatalf("want user+assistant turns, got %+v", rp.Turns)
	}
	if rp.Turns[0].Role != service.ChatTurnRoleUser || !strings.Contains(rp.Turns[0].Text, "VOD") {
		t.Fatalf("user turn wrong: %+v", rp.Turns[0])
	}
	if rp.Turns[1].Role != service.ChatTurnRoleAssistant || rp.Turns[1].Text != "好的，产品就是 workloop。" {
		t.Fatalf("assistant turn wrong: %+v", rp.Turns[1])
	}
	if rp.SessionID != "sess-1" {
		t.Fatalf("session anchor = %q, want sess-1", rp.SessionID)
	}
	if strings.Contains(rp.Turns[1].Text, "thinking") {
		t.Fatal("thought chunks must not leak into the reply")
	}
}

// A second prompt without a completed reply must not lose the first turn, and
// an abrupt close (no response frame) still persists what happened.
func TestChatTurnRecorderFlushesOnNextPromptAndClose(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)

	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"第一轮"}]}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"回复一"}}}}`))
	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"第二轮"}]}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"回复二"}}}}`))
	rec.flush()

	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 4 {
		t.Fatalf("want 4 turns, got %d: %+v", len(rp.Turns), rp.Turns)
	}
	if rp.Turns[0].Text != "第一轮" || rp.Turns[3].Text != "回复二" {
		t.Fatalf("turns lost or misordered: %+v", rp.Turns)
	}
}

// session/new's response teaches the recorder the anchor even when the prompt
// frame carries no sessionId.
func TestChatTurnRecorderLearnsSessionFromNew(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"sess-new"}}`))
	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"prompt":[{"type":"text","text":"只有正文"}]}}`))
	rec.flush()
	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if rp.SessionID != "sess-new" {
		t.Fatalf("session anchor = %q, want sess-new", rp.SessionID)
	}
}

// A chat without a conversation anchor keeps the legacy pass-through behavior:
// no recorder, no writes.
func TestChatTurnRecorderNilWithoutAnchor(t *testing.T) {
	svc := service.NewChatTurnService(nil)
	rec := newChatTurnRecorder(svc, "", "agent-1")
	if rec != nil {
		t.Fatal("empty conversation id must not create a recorder")
	}
	rec.observeWebFrame([]byte(`{"method":"session/prompt"}`))
	rec.observeMachineFrame([]byte(`{"method":"session/update"}`))
	rec.flush()
}

func TestBuildChatContinuationBrief(t *testing.T) {
	if got := buildChatContinuationBrief(nil); got != "" {
		t.Fatalf("nil replay must render nothing, got %q", got)
	}
	if got := buildChatContinuationBrief(&service.ChatTurnReplay{Turns: []service.ChatTurn{}}); got != "" {
		t.Fatalf("empty replay must render nothing, got %q", got)
	}
	got := buildChatContinuationBrief(&service.ChatTurnReplay{
		ConversationID: "conv-1",
		Summary:        "user: 之前确认过产品是 workloop",
		SessionID:      "sess-9",
		Turns: []service.ChatTurn{
			{Role: service.ChatTurnRoleUser, Text: "继续上次的"},
			{Role: service.ChatTurnRoleAssistant, Text: "好，\n接着来"},
		},
	})
	for _, want := range []string{
		"Conversation Continuity",
		"sess-9",
		"之前确认过产品是 workloop",
		"user: 继续上次的",
		"assistant: 好， 接着来",
		"Do not ask the user to repeat",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("continuation brief missing %q:\n%s", want, got)
		}
	}
	if len(got) > 12000 {
		t.Fatalf("continuation brief must stay bounded, got %d bytes", len(got))
	}
}

func TestBuildHostProductBrief(t *testing.T) {
	got := buildHostProductBrief(context.Background(), nil)
	for _, want := range []string{
		"Product Attribution (host default)",
		"`workloop`",
		"`AiToolsTeam/workloop`",
		"Do not ask which product",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("host brief missing %q:\n%s", want, got)
		}
	}
}
