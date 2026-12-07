// Package resource holds the machine-level budget for spawned agent CLIs.
//
// The hard limit is a caller-provided cgroup v2 directory: all chat and run
// children are placed in it via clone3(CLONE_INTO_CGROUP). The directory must
// be writable and delegated to the user running `workloop connect`; creating
// cgroups is an administrator concern, so this package deliberately does not
// guess or alter the host's cgroup tree.
package resource

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Budget is an opened cgroup v2 directory plus the limits written to it.
type Budget struct {
	fd  int
	dir string
}

// Open prepares dir as the machine budget. Empty dir means "no hard budget"
// (nil, nil). memoryMB and cpuPercent are optional; 0 leaves that controller
// untouched. The caller owns the returned Budget and must Close it.
func Open(dir string, memoryMB, cpuPercent int) (*Budget, error) {
	if dir == "" {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(dir, "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("resource: %s is not a cgroup v2 directory: %w", dir, err)
	}
	if memoryMB > 0 {
		limit := strconv.FormatInt(int64(memoryMB)*1024*1024, 10)
		if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(limit), 0o644); err != nil {
			return nil, fmt.Errorf("resource: write memory.max: %w", err)
		}
	}
	if cpuPercent > 0 {
		// cpu.max is "$QUOTA $PERIOD" in microseconds. One percent of a
		// 100ms period is 1000us.
		quota := int64(cpuPercent) * 1000
		if quota > 1_000_000_000 {
			quota = 1_000_000_000
		}
		val := fmt.Sprintf("%d 100000", quota)
		if err := os.WriteFile(filepath.Join(dir, "cpu.max"), []byte(val), 0o644); err != nil {
			return nil, fmt.Errorf("resource: write cpu.max: %w", err)
		}
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("resource: open cgroup %s: %w", dir, err)
	}
	return &Budget{fd: fd, dir: dir}, nil
}

// FD returns the cgroup directory descriptor for runtime.Spec.CgroupFD.
// A nil Budget returns 0 (no placement).
func (b *Budget) FD() int {
	if b == nil {
		return 0
	}
	return b.fd
}

// Dir reports the configured cgroup directory ("" for no budget).
func (b *Budget) Dir() string {
	if b == nil {
		return ""
	}
	return b.dir
}

func (b *Budget) Close() error {
	if b == nil || b.fd <= 0 {
		return nil
	}
	err := syscall.Close(b.fd)
	b.fd = 0
	return err
}
