package daemon

import (
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/link"
)

func TestMachineChatClosedBeforeRegistrationIsCached(t *testing.T) {
	d := &Daemon{}
	d.MachineChatClosed(link.ChatClosedParams{ChatID: "chat-early", Reason: "CLI exited"})

	pc, ok := d.chat.takeClosedLocked("chat-early")
	if !ok || pc.reason != "CLI exited" {
		t.Fatalf("pending close = %+v, ok=%v", pc, ok)
	}
	if _, ok := d.chat.takeClosedLocked("chat-early"); ok {
		t.Fatal("pending close was not consumed")
	}
}

func TestMachineChatClosedBeforeSinkBindClosesOnBind(t *testing.T) {
	d := &Daemon{chat: chatRelay{
		chats: map[string]*chatEntry{
			"chat-bind": {machineID: "m1", done: make(chan struct{})},
		},
	}}
	d.MachineChatClosed(link.ChatClosedParams{ChatID: "chat-bind", Reason: "CLI crashed"})

	e, ok := d.chat.chats["chat-bind"]
	if !ok || !e.closed {
		t.Fatalf("entry closed=%v present=%v", e != nil && e.closed, ok)
	}
	select {
	case <-e.done:
	default:
		t.Fatal("done was not closed")
	}
	var reason string
	got := d.BindChatSink("chat-bind", func([]byte) error { return nil }, func(r string) { reason = r })
	if got != nil {
		t.Fatalf("BindChatSink returned a dead entry: %+v", got)
	}
	if reason != "CLI crashed" {
		t.Fatalf("close reason = %q", reason)
	}
	if _, ok := d.chat.chats["chat-bind"]; ok {
		t.Fatal("dead entry was not consumed")
	}
}

func TestPendingChatCloseTTLAndCap(t *testing.T) {
	r := chatRelay{}
	r.rememberClosedLocked("stale", "old")
	r.pendingClosed["stale"] = pendingChatClose{reason: "old", at: time.Now().Add(-pendingChatCloseTTL - time.Second)}
	if _, ok := r.takeClosedLocked("stale"); ok {
		t.Fatal("expired pending close was consumed as live")
	}

	for i := 0; i < maxPendingChatClose+10; i++ {
		r.rememberClosedLocked(string(rune('a'+i%26))+time.Now().String(), "flood")
	}
	if len(r.pendingClosed) > maxPendingChatClose {
		t.Fatalf("pending close map grew to %d, cap %d", len(r.pendingClosed), maxPendingChatClose)
	}
}
