package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// connectStateLock is the process-lifetime advisory lock for one state file.
// The platform-specific acquire functions keep the underlying handle open;
// Close releases it explicitly, while a crash releases it with the process.
type connectStateLock struct {
	path       string
	release    func() error
	once       sync.Once
	releaseErr error
}

// Close is idempotent so every return path can defer it safely.
func (l *connectStateLock) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		if l.release != nil {
			l.releaseErr = l.release()
		}
	})
	return l.releaseErr
}

func connectStateLockPath() string {
	return stateFile() + ".lock"
}

func ensureConnectStateLockDir(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("workloop connect: create state lock directory for %s: %w", path, err)
	}
	return nil
}

// connectStateLockHeld error carries the lock path and the PID recorded by
// the owner. The message names both remedies the operator has: stop the other
// connect process, or isolate the second identity under another WORKLOOP_HOME.
type connectStateLockHeld struct {
	path  string
	owner string
}

func (e *connectStateLockHeld) Error() string {
	owner := e.owner
	if owner == "" {
		owner = "not recorded"
	}
	return fmt.Sprintf(
		"workloop connect: state file lock is already held: %s (owner pid: %s). Stop the other workloop connect process, or set WORKLOOP_HOME to a separate home for a second identity.",
		e.path,
		owner,
	)
}

func connectStateLocked(path string) error {
	owner := ""
	if b, err := os.ReadFile(path); err == nil {
		owner = strings.TrimSpace(string(b))
	}
	return &connectStateLockHeld{path: path, owner: owner}
}
