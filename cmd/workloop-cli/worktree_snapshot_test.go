package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/link"
)

// newSnapshotRepo makes a real repo + linked worktree on its own branch. The
// capture runs the actual git commands (no mocked porcelain), so the parser
// is exercised against the formats git emits.
func newSnapshotRepo(t *testing.T) (repo, worktree, branch string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	snapshotTestGit(t, repo, "init")
	snapshotTestGit(t, repo, "config", "user.email", "test@example.com")
	snapshotTestGit(t, repo, "config", "user.name", "Test")
	snapshotTestWrite(t, filepath.Join(repo, "tracked.txt"), "one\ntwo\nthree\n")
	snapshotTestWrite(t, filepath.Join(repo, "oldname.txt"), "rename me\n")
	snapshotTestWrite(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	snapshotTestGit(t, repo, "add", "-A")
	snapshotTestGit(t, repo, "commit", "-m", "init")

	branch = "feat-snapshot-test"
	worktree = filepath.Join(root, "worktree")
	snapshotTestGit(t, repo, "worktree", "add", "-b", branch, worktree)
	return repo, worktree, branch
}

func snapshotTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return out
}

func snapshotTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func snapshotParams() link.RunDispatchParams {
	return link.RunDispatchParams{
		RunID:   "run-snapshot-1",
		GoalID:  "goal-1",
		AgentID: "agent-1",
		Role:    "owner",
		GitURL:  "https://example.com/repo.git",
	}
}

// TestCaptureWorktreeSnapshot: a tracked modification + an untracked file + a
// .gitignore'd file. The snapshot must carry repo-relative paths, exclude the
// ignored file, include a diff-stat entry for the modified file, and never
// contain the worktree's absolute path.
func TestCaptureWorktreeSnapshot(t *testing.T) {
	t.Parallel()
	repo, worktree, branch := newSnapshotRepo(t)
	_ = repo

	snapshotTestWrite(t, filepath.Join(worktree, "tracked.txt"), "one\nTWO\nthree\n")
	snapshotTestGit(t, worktree, "mv", "oldname.txt", "newname.txt")
	snapshotTestWrite(t, filepath.Join(worktree, "todo.md"), "notes\n")
	snapshotTestWrite(t, filepath.Join(worktree, "ignored.log"), "secret\n")

	got := captureWorktreeSnapshot(context.Background(), worktree, branch, snapshotParams())
	if got == "" {
		t.Fatal("captureWorktreeSnapshot returned an empty snapshot for an applicable git owner run")
	}
	if !json.Valid([]byte(got)) {
		t.Fatalf("snapshot is not valid JSON:\n%s", got)
	}
	var snap link.WorktreeSnapshot
	if err := json.Unmarshal([]byte(got), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.RunID != "run-snapshot-1" || snap.AgentID != "agent-1" || snap.Branch != branch {
		t.Fatalf("identity fields: got run=%q agent=%q branch=%q", snap.RunID, snap.AgentID, snap.Branch)
	}
	if snap.HeadSHA == "" {
		t.Fatal("head_sha must be captured from HEAD")
	}
	if snap.Truncated {
		t.Fatal("a small snapshot must not be marked truncated")
	}
	if snap.Error != "" {
		t.Fatalf("unexpected capture error: %s", snap.Error)
	}

	dirty := strings.Join(snap.DirtyFiles, "\n")
	for _, want := range []string{"M tracked.txt", "R newname.txt", "?? todo.md"} {
		if !strings.Contains(dirty, want) {
			t.Fatalf("dirty list must contain %q, got:\n%s", want, dirty)
		}
	}
	if strings.Contains(dirty, "oldname.txt") {
		t.Fatalf("rename source must be skipped (the destination is the current path), got:\n%s", dirty)
	}
	if strings.Contains(dirty, "ignored.log") {
		t.Fatalf("the .gitignore'd file must never enter the snapshot, got:\n%s", dirty)
	}
	for _, entry := range snap.DirtyFiles {
		_, path, ok := strings.Cut(entry, " ")
		if !ok || filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
			t.Fatalf("dirty entry must carry a repo-relative path, got %q", entry)
		}
	}

	if len(snap.ChangedFiles) != 2 {
		t.Fatalf("changed_files: want tracked.txt + the rename destination, got %+v", snap.ChangedFiles)
	}
	byPath := map[string]link.WorktreeChangedFile{}
	for _, cf := range snap.ChangedFiles {
		byPath[cf.Path] = cf
	}
	if cf := byPath["tracked.txt"]; cf.Added != 1 || cf.Deleted != 1 {
		t.Fatalf("changed_files must carry tracked.txt +1/-1, got %+v", snap.ChangedFiles)
	}
	if _, ok := byPath["newname.txt"]; !ok {
		t.Fatalf("changed_files must carry the rename destination newname.txt, got %+v", snap.ChangedFiles)
	}
	if _, ok := byPath["oldname.txt"]; ok {
		t.Fatalf("changed_files must not carry the rename source oldname.txt, got %+v", snap.ChangedFiles)
	}

	if strings.Contains(got, worktree) {
		t.Fatalf("snapshot must not contain the absolute workdir %q:\n%s", worktree, got)
	}
}

// TestCaptureWorktreeSnapshotTruncates: both list caps + the serialized-size
// cap mark the bundle truncated while the returned JSON stays bounded.
func TestCaptureWorktreeSnapshotTruncates(t *testing.T) {
	t.Parallel()
	_, worktree, branch := newSnapshotRepo(t)

	// 25 committed files, then modified with increasing churn: the diff-stat
	// list must rank by added+deleted and cap at 20.
	for i := 0; i < 25; i++ {
		path := filepath.Join(worktree, fmt.Sprintf("changed-%02d.txt", i))
		snapshotTestWrite(t, path, "base\n")
	}
	snapshotTestGit(t, worktree, "add", "-A")
	snapshotTestGit(t, worktree, "commit", "-m", "base files")
	for i := 0; i < 25; i++ {
		path := filepath.Join(worktree, fmt.Sprintf("changed-%02d.txt", i))
		content := "base\n" + strings.Repeat("added\n", i+1)
		snapshotTestWrite(t, path, content)
	}
	// 45 untracked files push the dirty list past its 40-entry cap.
	for i := 0; i < 45; i++ {
		snapshotTestWrite(t, filepath.Join(worktree, fmt.Sprintf("dirty-%02d.txt", i)), "x\n")
	}

	got := captureWorktreeSnapshot(context.Background(), worktree, branch, snapshotParams())
	if got == "" {
		t.Fatal("capture returned empty for an applicable run")
	}
	if len(got) > link.WorktreeSnapshotMaxBytes {
		t.Fatalf("snapshot is %d bytes, exceeds the %d cap", len(got), link.WorktreeSnapshotMaxBytes)
	}
	var snap link.WorktreeSnapshot
	if err := json.Unmarshal([]byte(got), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if !snap.Truncated {
		t.Fatal("overflowing lists must set truncated=true")
	}
	if len(snap.DirtyFiles) != 40 {
		t.Fatalf("dirty_files cap: want 40, got %d", len(snap.DirtyFiles))
	}
	if len(snap.ChangedFiles) != 20 {
		t.Fatalf("changed_files cap: want 20, got %d", len(snap.ChangedFiles))
	}
	for i := 1; i < len(snap.ChangedFiles); i++ {
		prev := snap.ChangedFiles[i-1].Added + snap.ChangedFiles[i-1].Deleted
		cur := snap.ChangedFiles[i].Added + snap.ChangedFiles[i].Deleted
		if prev < cur {
			t.Fatalf("changed_files must be sorted by churn desc, got %+v", snap.ChangedFiles)
		}
	}
}

// TestCaptureWorktreeSnapshotNotApplicable: only writable git-domain runs are
// snapshot surface. A non-git workdir is still best-effort (valid JSON with a
// recorded error, never a panic or an absolute-path leak).
func TestCaptureWorktreeSnapshotNotApplicable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	worktree := t.TempDir()
	base := snapshotParams()

	cases := []struct {
		name string
		p    link.RunDispatchParams
		wd   string
	}{
		{"scratch", func() link.RunDispatchParams { p := base; p.Scratch = true; return p }(), worktree},
		{"processor", func() link.RunDispatchParams { p := base; p.Proc = true; return p }(), worktree},
		{"read-only-role", func() link.RunDispatchParams { p := base; p.Role = "consult"; return p }(), worktree},
		{"no-workdir", base, ""},
	}
	for _, tc := range cases {
		if got := captureWorktreeSnapshot(ctx, tc.wd, "feat-x", tc.p); got != "" {
			t.Fatalf("%s: want no snapshot, got %q", tc.name, got)
		}
	}

	got := captureWorktreeSnapshot(ctx, worktree, "feat-x", base)
	if got == "" {
		t.Fatal("an applicable run with a broken workdir must still record a best-effort snapshot")
	}
	if !json.Valid([]byte(got)) {
		t.Fatalf("best-effort snapshot is not valid JSON:\n%s", got)
	}
	var snap link.WorktreeSnapshot
	if err := json.Unmarshal([]byte(got), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap.Error == "" {
		t.Fatal("a git failure must be recorded in the snapshot")
	}
	if strings.Contains(got, worktree) {
		t.Fatalf("snapshot error must not leak the absolute workdir %q:\n%s", worktree, got)
	}
}
