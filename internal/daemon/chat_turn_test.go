package daemon

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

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

// TestChatTurnRecorderIgnoresSessionLoadReplay is the regression for the
// reopen loop: session/load replays the whole conversation as session/update
// chunks (user_message_chunk + agent_message_chunk). Those turns already exist
// in chat_turn, so recording them would append a duplicate assistant turn on
// every page reopen and pollute the bounded window + continuation brief.
func TestChatTurnRecorderIgnoresSessionLoadReplay(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)

	// Page reopen: web asks to resume, the agent replays history, then answers
	// the load request.
	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"sess-1","cwd":"/tmp"}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"旧问题"}}}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"旧回复"}}}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))

	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 0 {
		t.Fatalf("session/load replay must not be recorded, got %+v", rp.Turns)
	}

	// The live turn after the replay is still recorded exactly once.
	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"新问题"}]}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"新回复"}}}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))

	rp, err = svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 2 {
		t.Fatalf("want only the live turn, got %+v", rp.Turns)
	}
	if rp.Turns[0].Text != "新问题" || rp.Turns[1].Text != "新回复" {
		t.Fatalf("live turn wrong: %+v", rp.Turns)
	}
	if rp.SessionID != "sess-1" {
		t.Fatalf("session anchor = %q, want sess-1", rp.SessionID)
	}
}

// Trimming the assistant buffer to its tail must not split a multi-byte rune.
func TestChatTurnRecorderTrimKeepsUTF8Valid(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)
	rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"prompt":[{"type":"text","text":"长回复"}]}}`))
	rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + strings.Repeat("回", chatTurnBufferMax) + `"}}}}`))
	rec.flush()

	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 2 {
		t.Fatalf("want 2 turns, got %+v", rp.Turns)
	}
	if !utf8.ValidString(rp.Turns[1].Text) {
		t.Fatal("trimmed assistant text must stay valid UTF-8")
	}
	if strings.ContainsRune(rp.Turns[1].Text, utf8.RuneError) {
		t.Fatal("trimmed assistant text must not contain replacement runes")
	}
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
	got := buildHostProductBrief(context.Background(), nil, []chatSkill{{Name: "workloop-vod"}, {Name: "huawei-cloud-vod-collector"}})
	for _, want := range []string{
		"Product Attribution (host default)",
		"`workloop`",
		"`AiToolsTeam/workloop`",
		"Do not ask which product",
		// Host-first skill routing must be stated, not left to the agent.
		"VOD/Issue skill routing (host-first)",
		"repo-bundled `workloop-vod`",
		"do NOT switch to the generic external VOD collector",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("host brief missing %q:\n%s", want, got)
		}
	}
}

// TestConversationContinuityAcrossReopenAndNextDay is the end-to-end shape of
// the user's acceptance point: four rounds, an ACP session change (page
// reopened) and a day boundary in between; the NEXT chat.open must carry the
// prior commitments without the user repeating them.
func TestConversationContinuityAcrossReopenAndNextDay(t *testing.T) {
	svc, rec := newDaemonTurnFixture(t)
	rounds := []struct{ sess, user, reply string }{
		{"sess-day1", "第一轮：把任务 xhs-v1-r1 删掉", "已删除任务 xhs-v1-r1。"},
		{"sess-day1", "第二轮：提个 VOD", "已起草 VOD 三段式，产品按 workloop 处理，待你确认后提交。"},
		{"sess-day2", "第三轮（隔天重开）：继续上次的 VOD", "记住了：产品是 workloop，草案已写好，下一步提交到 AiToolsTeam/workloop。"},
		{"sess-day2", "第四轮：提交吧", "已提交，Issue 已建。"},
	}
	for i, r := range rounds {
		rec.observeWebFrame([]byte(`{"jsonrpc":"2.0","id":` + strconv.Itoa(i+1) + `,"method":"session/prompt","params":{"sessionId":"` + r.sess + `","prompt":[{"type":"text","text":"` + r.user + `"}]}}`))
		rec.observeMachineFrame([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + r.sess + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + r.reply + `"}}}}`))
		rec.flush()
	}

	rp, err := svc.Replay(context.Background(), "conv-1", "agent-1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(rp.Turns) != 2*len(rounds) {
		t.Fatalf("replay turns = %d, want %d: %+v", len(rp.Turns), 2*len(rounds), rp.Turns)
	}
	if rp.SessionID != "sess-day2" {
		t.Fatalf("session anchor = %q, want the newest ACP session sess-day2", rp.SessionID)
	}

	// A reopened page opens a NEW ACP session: the brief is what the new
	// session is born with (fresh daemon instance = no in-memory state).
	reopened := &Daemon{chatTurns: svc}
	brief := reopened.continuationBrief(context.Background(), "conv-1", "agent-1")
	for _, want := range []string{
		"Conversation Continuity",
		"Do not ask the user to repeat",
		"Resumable ACP session: `sess-day2`",
		"已删除任务 xhs-v1-r1",
		"草案已写好",
		"Issue 已建",
	} {
		if !strings.Contains(brief, want) {
			t.Fatalf("continuation brief missing %q:\n%s", want, brief)
		}
	}
}
