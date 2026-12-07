package daemon

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/logging"
)

func captureDaemonLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(logging.NewHandler(&buf)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func addIncidentChat(d *Daemon, machineID, chatID string) {
	d.chat.mu.Lock()
	if d.chat.chats == nil {
		d.chat.chats = map[string]*chatEntry{}
	}
	d.chat.chats[chatID] = &chatEntry{machineID: machineID, done: make(chan struct{})}
	d.chat.mu.Unlock()
}

func TestChatIncidentLogsRegisterDisplacement(t *testing.T) {
	d := &Daemon{}
	logs := captureDaemonLogs(t)
	machineID := "machine-incident-register"
	chatID := "chat-incident-register"
	fakeMachinePeer(t, d, machineID)
	addIncidentChat(d, machineID, chatID)

	fakeMachinePeer(t, d, machineID)

	got := logs.String()
	for _, want := range []string{
		"[WARN] chat_incident: displace machine=" + machineID,
		"[WARN] chat_incident: teardown machine=" + machineID,
		"chats=" + chatID,
		"trigger=register",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("daemon log missing %q:\n%s", want, got)
		}
	}
}

func TestChatIncidentLogsUnregisterTeardown(t *testing.T) {
	d := &Daemon{}
	logs := captureDaemonLogs(t)
	machineID := "machine-incident-unregister"
	chatID := "chat-incident-unregister"
	fakeMachinePeer(t, d, machineID)
	addIncidentChat(d, machineID, chatID)

	d.UnregisterMachinePeer(machineID, d.MachinePeer(machineID))

	got := logs.String()
	for _, want := range []string{
		"[WARN] chat_incident: teardown machine=" + machineID,
		"chats=" + chatID,
		"trigger=unregister",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("daemon log missing %q:\n%s", want, got)
		}
	}
}
