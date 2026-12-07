//go:build !unix

package main

import (
	"errors"
	"fmt"
	"os"
)

func acquireConnectStateLock() (*connectStateLock, error) {
	path := connectStateLockPath()
	if err := ensureConnectStateLockDir(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, connectStateLocked(path)
	}
	if err != nil {
		return nil, fmt.Errorf("workloop connect: create state lock %s: %w", path, err)
	}
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &connectStateLock{
		path: path,
		release: func() error {
			closeErr := f.Close()
			removeErr := os.Remove(path)
			if closeErr != nil {
				return fmt.Errorf("workloop connect: close %s: %w", path, closeErr)
			}
			if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return fmt.Errorf("workloop connect: remove %s: %w", path, removeErr)
			}
			return nil
		},
	}, nil
}
