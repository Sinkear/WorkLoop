package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
)

// TestMaterializeMaterials covers the scratch materials contract: a pinned
// subdirectory copied read-only into the goal workspace, a symlink for
// sub-goal workdirs, and a re-copy when the branch tip moves. Nothing is ever
// committed back to the source.
func TestMaterializeMaterials(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	ctx := context.Background()
	src := t.TempDir()
	mustGit := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	mustGit("init", "-q")
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("cases/case-a/data.md", "v1\n")
	write("cases/case-a/tools/run.py", "print('ok')\n")
	write("cases/other/ignore.md", "other\n")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	mustGit("branch", "-M", "main")

	p := link.RunDispatchParams{
		GoalID: "goal-materials", DomainName: "案例 项目",
		Materials: &link.RunMaterials{GitURL: "file://" + src, Path: "cases/case-a"},
	}
	goalRoot := paths.ScratchGoal(sanitizeName(p.DomainName), p.GoalID)
	got, err := materializeMaterials(ctx, p, goalRoot)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if want := filepath.Join(goalRoot, "materials"); got != want {
		t.Fatalf("materials dir = %q, want %q", got, want)
	}
	dataPath := filepath.Join(goalRoot, "materials", "cases/case-a/data.md")
	b, err := os.ReadFile(dataPath)
	if err != nil || string(b) != "v1\n" {
		t.Fatalf("materialized file: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(goalRoot, "materials", "cases/other/ignore.md")); !os.IsNotExist(err) {
		t.Fatalf("path filter must copy only the declared subdir, got %v", err)
	}
	info, err := os.Stat(dataPath)
	if err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("materials must be read-only, mode=%v err=%v", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(got, ".git")); !os.IsNotExist(err) {
		t.Fatalf("cache .git must not be copied into the workspace")
	}

	// Sub-goal workdir: a symlink to the goal-level copy, same relative path.
	sgWorkdir := filepath.Join(goalRoot, "sg", "sg-1")
	if err := os.MkdirAll(sgWorkdir, 0o755); err != nil {
		t.Fatal(err)
	}
	p.SubGoalID = "sg-1"
	if _, err := materializeMaterials(ctx, p, sgWorkdir); err != nil {
		t.Fatalf("materialize subgoal: %v", err)
	}
	linkInfo, err := os.Lstat(filepath.Join(sgWorkdir, "materials"))
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("subgoal materials should be a symlink: %v %v", linkInfo, err)
	}
	sgData, err := os.ReadFile(filepath.Join(sgWorkdir, "materials", "cases/case-a/data.md"))
	if err != nil || string(sgData) != "v1\n" {
		t.Fatalf("subgoal read through link: %q %v", sgData, err)
	}

	// A goal's materials are immutable once materialized: a branch move must
	// not silently change the inputs of a goal already in flight. A NEW goal
	// resolves the moved branch.
	write("cases/case-a/data.md", "v2\n")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")
	if _, err := materializeMaterials(ctx, p, goalRoot); err != nil {
		t.Fatalf("materialize existing goal: %v", err)
	}
	b, err = os.ReadFile(dataPath)
	if err != nil || string(b) != "v1\n" {
		t.Fatalf("existing goal materials must stay pinned: %q %v", b, err)
	}
	newGoal := p
	newGoal.GoalID = "goal-materials-2"
	newRoot := paths.ScratchGoal(sanitizeName(newGoal.DomainName), newGoal.GoalID)
	if _, err := materializeMaterials(ctx, newGoal, newRoot); err != nil {
		t.Fatalf("materialize new goal: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(newRoot, "materials", "cases/case-a/data.md"))
	if err != nil || string(b) != "v2\n" {
		t.Fatalf("new goal should see the moved branch: %q %v", b, err)
	}
}
