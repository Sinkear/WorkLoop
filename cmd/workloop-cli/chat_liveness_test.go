package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/proto"
	"github.com/Sinkear/workloop/internal/runtime"
)

func fakeACP(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp.sh")
	script := "#!/bin/sh\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ACP: %v", err)
	}
	return path
}

func openFakeACP(t *testing.T, body string) (*chatBridge, *proto.Conn) {
	t.Helper()
	script := fakeACP(t, body)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, err := runtime.Open(ctx, runtime.Spec{Transport: "stdio", Executable: script}, os.Environ())
	if err != nil {
		t.Fatalf("spawn fake ACP: %v", err)
	}
	return &chatBridge{}, &conn
}

func TestInitializeChatSuccessAndExtraFrames(t *testing.T) {
	b, conn := openFakeACP(t, `
IFS= read -r line
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"early"}}}}'
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":2,"agentCapabilities":{}}}'
while IFS= read -r line; do :; done
`)
	defer func() {
		_ = conn.Close()
		_ = conn.Wait()
	}()
	reader := newChatReader(conn)
	defer reader.stop()
	result, extra, err := b.initializeChat(context.Background(), conn, reader, 2*time.Second)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !strings.Contains(string(result), `"protocolVersion":2`) {
		t.Fatalf("initialize result = %s", result)
	}
	if len(extra) != 1 || !strings.Contains(string(extra[0]), "session/update") {
		t.Fatalf("pre-response frame must be preserved as extra, got %q", extra)
	}
}

func TestInitializeChatFailureCarriesStderrAndExit(t *testing.T) {
	b, conn := openFakeACP(t, `
echo 'fatal: missing provider config' >&2
exit 7
`)
	reader := newChatReader(conn)
	defer reader.stop()
	_, _, initErr := b.initializeChat(context.Background(), conn, reader, 2*time.Second)
	if initErr == nil {
		t.Fatal("initialize unexpectedly succeeded")
	}
	_ = conn.Close()
	waitErr := conn.Wait()
	stderr := stderrTail(conn.Stderr, 4096)
	rpcErr := chatReadinessError(initErr, waitErr, stderr)
	if !strings.Contains(rpcErr.Message, "exit code: 7") {
		t.Fatalf("exit status missing from %q", rpcErr.Message)
	}
	if !strings.Contains(rpcErr.Message, "missing provider config") {
		t.Fatalf("stderr tail missing from %q", rpcErr.Message)
	}
}

func TestInitializeChatTimesOut(t *testing.T) {
	b, conn := openFakeACP(t, `
while IFS= read -r line; do sleep 0.05; done
`)
	defer func() {
		_ = conn.Close()
		_ = conn.Wait()
	}()
	reader := newChatReader(conn)
	defer reader.stop()
	start := time.Now()
	_, _, err := b.initializeChat(context.Background(), conn, reader, 100*time.Millisecond)
	if err == nil {
		t.Fatal("initialize unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
}

func TestCachedInitializeReplyPreservesWebID(t *testing.T) {
	b := newChatBridge()
	b.initResults["c1"] = json.RawMessage(`{"protocolVersion":2}`)
	reply, ok := b.cachedInitializeReply("c1", []byte(`{"jsonrpc":"2.0","id":42,"method":"initialize","params":{}}`))
	if !ok {
		t.Fatal("cached initialize reply not built")
	}
	var got struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(reply, &got); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if got.JSONRPC != "2.0" || got.ID != 42 || !strings.Contains(string(got.Result), "protocolVersion") {
		t.Fatalf("bad cached reply: %s", reply)
	}
	if _, ok := b.cachedInitializeReply("missing", []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)); ok {
		t.Fatal("missing cache must not build a reply")
	}
}

func TestChatSlotsAreReservedAndReleased(t *testing.T) {
	b := newChatBridge(chatBridgeConfig{MaxChats: 1})
	release, ok := b.acquireChatSlot()
	if !ok {
		t.Fatal("first chat slot not acquired")
	}
	if _, ok := b.acquireChatSlot(); ok {
		t.Fatal("second chat slot must be refused while full")
	}
	release()
	next, ok := b.acquireChatSlot()
	if !ok {
		t.Fatal("slot was not released")
	}
	next()
}

func TestExecutorBudgetsAreIndependent(t *testing.T) {
	e := newExecutor(nil, "", executorConfig{MaxRuns: 3, MaxSpawns: 1})
	if cap(e.runSlots) != 3 {
		t.Fatalf("run slots = %d, want 3", cap(e.runSlots))
	}
	if cap(e.spawnSlots) != 1 {
		t.Fatalf("spawn slots = %d, want 1", cap(e.spawnSlots))
	}
}

func TestChatProcessEnvPinsConfiguredControlPlane(t *testing.T) {
	base := []string{
		"WORKLOOP_SERVER_URL=http://127.0.0.1:47813",
		"WORKLOOP_AGENT_ID=old",
		"WORKLOOP_API_TOKEN=stale",
		"PATH=/usr/bin",
	}
	env := chatProcessEnv(base, "agent-1", "http://127.0.0.1:17450", "wls1.token")
	got := map[string]string{}
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			got[key] = value
		}
	}
	if got["WORKLOOP_SERVER_URL"] != "http://127.0.0.1:17450" {
		t.Fatalf("server URL = %q", got["WORKLOOP_SERVER_URL"])
	}
	if got["WORKLOOP_AGENT_ID"] != "agent-1" {
		t.Fatalf("agent id = %q", got["WORKLOOP_AGENT_ID"])
	}
	if got["WORKLOOP_API_TOKEN"] != "wls1.token" {
		t.Fatalf("api token = %q", got["WORKLOOP_API_TOKEN"])
	}
	if got["PATH"] != "/usr/bin" {
		t.Fatalf("unexpected env mutation: %v", env)
	}

	// An empty scoped token must remove a stale inherited one, not leave the
	// full worker credential reachable through the chat process.
	env = chatProcessEnv(base, "agent-1", "http://127.0.0.1:17450", "")
	for _, entry := range env {
		if strings.HasPrefix(entry, "WORKLOOP_API_TOKEN=") {
			t.Fatalf("stale API token survived: %v", env)
		}
	}
}

func TestComposeChatContextOrder(t *testing.T) {
	got := composeChatContext("platform persona", "user addendum", "chat brief")
	parts := strings.Split(got, "\n\n")
	want := []string{"platform persona", "user addendum", "chat brief"}
	if len(parts) != len(want) {
		t.Fatalf("parts = %#v", parts)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("order = %#v, want %#v", parts, want)
		}
	}
}

func TestDuplicateChatOpenDoesNotLeakSlot(t *testing.T) {
	b := newChatBridge(chatBridgeConfig{MaxChats: 2})
	release, ok := b.acquireChatSlot()
	if !ok {
		t.Fatal("first slot not acquired")
	}
	b.mu.Lock()
	b.slotHold["chat-dup"] = release
	b.writer["chat-dup"] = os.Stdout
	b.mu.Unlock()

	raw, _ := json.Marshal(link.ChatOpenParams{
		ChatID:   "chat-dup",
		AgentID:  "agent-1",
		ACPSpawn: []string{"/bin/true"},
	})
	if _, rpcErr := b.handleChatOpen(context.Background(), raw, nil); rpcErr == nil {
		t.Fatal("duplicate open unexpectedly succeeded")
	} else if !strings.Contains(rpcErr.Message, "duplicate chat id") {
		t.Fatalf("duplicate open error = %q", rpcErr.Message)
	}

	b.mu.Lock()
	_, liveSlotStillHeld := b.slotHold["chat-dup"]
	b.mu.Unlock()
	if !liveSlotStillHeld {
		t.Fatal("refused duplicate released the live chat's slot")
	}

	b.releaseChatSlot("chat-dup")
	first, ok := b.acquireChatSlot()
	if !ok {
		t.Fatal("slot leaked after the duplicate was refused")
	}
	second, ok := b.acquireChatSlot()
	if !ok {
		t.Fatal("second slot lost")
	}
	if _, ok := b.acquireChatSlot(); ok {
		t.Fatal("pool exceeded its capacity after release")
	}
	first()
	second()
}

func TestChatCloseBeforeOpenPreventsSpawn(t *testing.T) {
	b := newChatBridge(chatBridgeConfig{MaxChats: 1})
	if _, rpcErr := b.handleChatClose(context.Background(), json.RawMessage(`{"chat_id":"chat-race"}`)); rpcErr != nil {
		t.Fatalf("close: %v", rpcErr)
	}
	raw, _ := json.Marshal(link.ChatOpenParams{
		ChatID:   "chat-race",
		AgentID:  "agent-1",
		ACPSpawn: []string{"/bin/true"},
	})
	if _, rpcErr := b.handleChatOpen(context.Background(), raw, nil); rpcErr == nil {
		t.Fatal("open after close unexpectedly succeeded")
	} else if !strings.Contains(rpcErr.Message, "closed before open") {
		t.Fatalf("open error = %q", rpcErr.Message)
	}
	if release, ok := b.acquireChatSlot(); ok {
		release()
	} else {
		t.Fatal("refused open leaked the chat slot")
	}
}

func TestChatCloseAbortsInFlightOpen(t *testing.T) {
	b := newChatBridge()
	ctx, cancel := context.WithCancel(context.Background())
	closed := false
	b.opening["chat-opening"] = &chatOpening{
		cancel: cancel,
		conn:   &proto.Conn{Close: func() error { closed = true; return nil }},
	}
	if _, rpcErr := b.handleChatClose(context.Background(), json.RawMessage(`{"chat_id":"chat-opening"}`)); rpcErr != nil {
		t.Fatalf("close: %v", rpcErr)
	}
	if ctx.Err() == nil {
		t.Fatal("in-flight open was not cancelled")
	}
	if !closed {
		t.Fatal("in-flight open process was not closed")
	}
	if _, ok := b.closedBeforeOpen["chat-opening"]; ok {
		t.Fatal("live abort was also recorded as a pre-open close")
	}
}

func TestClosedBeforeOpenTombstoneExpires(t *testing.T) {
	b := newChatBridge()
	b.mu.Lock()
	b.closedBeforeOpen["old"] = time.Now().Add(-closedBeforeOpenTTL - time.Second)
	b.mu.Unlock()
	if b.takeClosedBeforeOpen("old") {
		t.Fatal("expired tombstone was accepted")
	}
	b.mu.Lock()
	b.noteClosedBeforeOpenLocked("new")
	b.mu.Unlock()
	if !b.takeClosedBeforeOpen("new") {
		t.Fatal("fresh tombstone was not accepted")
	}
}
