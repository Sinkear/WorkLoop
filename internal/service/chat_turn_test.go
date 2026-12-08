package service

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

func newChatTurnStore(t *testing.T) *ChatTurnService {
	t.Helper()
	return NewChatTurnService(newTestStore(t))
}

func TestChatTurnAppendReplayOrderAndSessionAnchor(t *testing.T) {
	svc := newChatTurnStore(t)
	ctx := context.Background()
	for _, turn := range []ChatTurn{
		{ConversationID: "c1", AgentID: "a1", SessionID: "s1", Role: ChatTurnRoleUser, Text: "第一轮"},
		{ConversationID: "c1", AgentID: "a1", SessionID: "s1", Role: ChatTurnRoleAssistant, Text: "收到"},
		{ConversationID: "c1", AgentID: "a2", SessionID: "s2", Role: ChatTurnRoleUser, Text: "第二轮"},
	} {
		if _, err := svc.Append(ctx, turn); err != nil {
			t.Fatalf("append %q: %v", turn.Text, err)
		}
	}
	rp, err := svc.Replay(ctx, "c1", "a1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if rp.Total != 3 || len(rp.Turns) != 3 {
		t.Fatalf("want 3 turns, got total=%d window=%d", rp.Total, len(rp.Turns))
	}
	if rp.Turns[0].Text != "第一轮" || rp.Turns[2].Seq != 3 {
		t.Fatalf("turns not in seq order: %+v", rp.Turns)
	}
	if got := svc.ResumeSession(ctx, "c1", "a2"); got != "s2" {
		t.Fatalf("resume session for a2 = %q, want s2", got)
	}
	if got := svc.ResumeSession(ctx, "c1", "missing"); got != "" {
		t.Fatalf("resume session for unknown agent = %q, want empty", got)
	}
}

func TestChatTurnWindowFoldsIntoOneSummary(t *testing.T) {
	svc := newChatTurnStore(t)
	ctx := context.Background()
	total := chatTurnWindow + 12
	for i := 0; i < total; i++ {
		role := ChatTurnRoleUser
		if i%2 == 1 {
			role = ChatTurnRoleAssistant
		}
		if _, err := svc.Append(ctx, ChatTurn{
			ConversationID: "c2", AgentID: "a1", SessionID: "s1", Role: role,
			Text: strings.Repeat("x", 20) + "-" + itoa(i),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	rp, err := svc.Replay(ctx, "c2", "a1", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if rp.Total != chatTurnWindow {
		t.Fatalf("window total = %d, want %d", rp.Total, chatTurnWindow)
	}
	if len(rp.Turns) != chatTurnWindow {
		t.Fatalf("window len = %d, want %d", len(rp.Turns), chatTurnWindow)
	}
	if rp.Summary == "" {
		t.Fatal("overflow must fold into a summary row")
	}
	// Exactly one summary row: the fold upserts seq=0.
	var count int
	if err := svc.st.DB().QueryRow(
		`SELECT COUNT(*) FROM chat_turn WHERE conversation_id=? AND role='summary'`, "c2").Scan(&count); err != nil {
		t.Fatalf("count summaries: %v", err)
	}
	if count != 1 {
		t.Fatalf("summary rows = %d, want 1", count)
	}
	if !strings.Contains(rp.Summary, "-0") {
		t.Fatalf("summary must carry the folded oldest turn, got %q", rp.Summary)
	}
	// The newest turn survives in the detail window.
	last := rp.Turns[len(rp.Turns)-1]
	if !strings.Contains(last.Text, "-"+itoa(total-1)) {
		t.Fatalf("newest turn missing: %q", last.Text)
	}
}

func TestChatTurnRejectsInvalidInputAndDeleteClears(t *testing.T) {
	svc := newChatTurnStore(t)
	ctx := context.Background()
	if _, err := svc.Append(ctx, ChatTurn{Role: ChatTurnRoleUser, Text: "x"}); err == nil {
		t.Fatal("missing conversation_id must fail")
	}
	if _, err := svc.Append(ctx, ChatTurn{ConversationID: "c3", Role: ChatTurnRoleSummary, Text: "x"}); err == nil {
		t.Fatal("summary role is service-owned and must be refused")
	}
	if _, err := svc.Append(ctx, ChatTurn{ConversationID: "c3", Role: "bogus", Text: "x"}); err == nil {
		t.Fatal("unknown role must fail")
	}
	if _, err := svc.Append(ctx, ChatTurn{ConversationID: "c3", Role: ChatTurnRoleUser, Text: "   "}); err == nil {
		t.Fatal("empty text must fail")
	}
	if _, err := svc.Append(ctx, ChatTurn{ConversationID: "c3", Role: ChatTurnRoleUser, Text: "hello"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := svc.DeleteConversation(ctx, "c3"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rp, err := svc.Replay(ctx, "c3", "", 0)
	if err != nil {
		t.Fatalf("replay after delete: %v", err)
	}
	if rp.Total != 0 || len(rp.Turns) != 0 || rp.Summary != "" {
		t.Fatalf("delete did not clear the log: %+v", rp)
	}
	if err := svc.DeleteConversation(ctx, "  "); err != ErrNotFound {
		t.Fatalf("blank conversation delete = %v, want ErrNotFound", err)
	}
}

func TestChatTurnTextIsBoundedKeepingTail(t *testing.T) {
	svc := newChatTurnStore(t)
	ctx := context.Background()
	text := strings.Repeat("a", 40) + "TAIL"
	if _, err := svc.Append(ctx, ChatTurn{
		ConversationID: "c4", Role: ChatTurnRoleAssistant,
		Text: strings.Repeat("a", chatTurnTextMaxBytes) + text,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	rp, err := svc.Replay(ctx, "c4", "", 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	got := rp.Turns[0].Text
	if len(got) > chatTurnTextMaxBytes {
		t.Fatalf("stored text %d bytes exceeds cap %d", len(got), chatTurnTextMaxBytes)
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Fatalf("cap must keep the tail, got suffix %q", got[len(got)-8:])
	}
}

// itoa is a local int formatter (the test avoids a fmt dependency in the hot
// assertion strings).
func itoa(n int) string {
	return strconv.Itoa(n)
}
