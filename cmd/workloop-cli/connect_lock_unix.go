//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func acquireConnectStateLock() (*connectStateLock, error) {
	path := connectStateLockPath()
	if err := ensureConnectStateLockDir(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("workloop connect: open state lock %s: %w", path, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, connectStateLocked(path)
		}
		return nil, fmt.Errorf("workloop connect: lock %s: %w", path, err)
	}
	// Record the owner for the refusal message. Failure here is diagnostic
	// only: the kernel lock, not the file contents, is the authority.
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &connectStateLock{
		path: path,
		release: func() error {
			unlockErr := unix.Flock(int(f.Fd()), unix.LOCK_UN)
			closeErr := f.Close()
			if unlockErr != nil {
				return fmt.Errorf("workloop connect: unlock %s: %w", path, unlockErr)
			}
			if closeErr != nil {
				return fmt.Errorf("workloop connect: close %s: %w", path, closeErr)
			}
			return nil
		},
	}, nil
}
