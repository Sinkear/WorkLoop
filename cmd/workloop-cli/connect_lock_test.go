package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectStateLockRefusesSecondOwner(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	path := connectStateLockPath()
	if want := filepath.Join(filepath.Dir(stateFile()), "workloop-cli-state.json.lock"); path != want {
		t.Fatalf("lock path = %q, want %q", path, want)
	}

	first, err := acquireConnectStateLock()
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })

	second, err := acquireConnectStateLock()
	if err == nil {
		_ = second.Close()
		t.Fatal("second acquire succeeded while the first lock was held")
	}
	if msg := err.Error(); !strings.Contains(msg, path) || !strings.Contains(msg, "owner pid:") {
		t.Fatalf("contention error must name lock path and owner: %q", msg)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("release first lock: %v", err)
	}
	third, err := acquireConnectStateLock()
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("release third lock: %v", err)
	}
}
