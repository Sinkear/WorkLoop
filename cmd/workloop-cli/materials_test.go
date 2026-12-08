package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
)

// TestProjectInputs covers the project→goal layering: a pinned materials
// version lives under the PROJECT root, assets start at version 0, and the
// goal sandbox only gets links. A goal pins its versions; changing the
// project ref gives a NEW goal a new version without mutating the old one.
func TestProjectInputs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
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

	domain := "案例 项目"
	p := link.RunDispatchParams{
		GoalID: "goal-1", DomainName: domain,
		Materials: &link.RunMaterials{GitURL: "file://" + src, Path: "cases/case-a"},
	}
	workdir := paths.ScratchGoalWork(sanitizeName(domain), p.GoalID)
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	in, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("prepare inputs: %v", err)
	}
	if err := linkGoalInputs(workdir, in); err != nil {
		t.Fatalf("link inputs: %v", err)
	}

	// Project-level materials, not per-goal copies.
	projectMats := paths.ScratchProjectMaterials(sanitizeName(domain))
	if !pathHasPrefix(in.MaterialsDir, projectMats) {
		t.Fatalf("materials dir %q must live under project root %q", in.MaterialsDir, projectMats)
	}
	dataPath := filepath.Join(in.MaterialsDir, "cases/case-a/data.md")
	if b, err := os.ReadFile(dataPath); err != nil || string(b) != "v1\n" {
		t.Fatalf("materialized file: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(in.MaterialsDir, "cases/other/ignore.md")); !os.IsNotExist(err) {
		t.Fatalf("path filter must copy only the declared subdir, got %v", err)
	}
	if info, err := os.Stat(dataPath); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("materials must be read-only, mode=%v err=%v", info.Mode(), err)
	}
	// The sandbox sees materials/ and assets/ as links, never copies.
	for _, name := range []string{"materials", "assets"} {
		info, err := os.Lstat(filepath.Join(workdir, name))
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s should be a symlink in the sandbox: %v %v", name, info, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(workdir, "materials", "cases/case-a/data.md")); err != nil || string(b) != "v1\n" {
		t.Fatalf("read through sandbox link: %q %v", b, err)
	}
	// Assets v0 is the empty immutable baseline.
	if in.AssetsVer != 0 {
		t.Fatalf("assets baseline version = %d, want 0", in.AssetsVer)
	}
	if _, err := os.Stat(in.AssetsDir); err != nil {
		t.Fatalf("assets v0 dir missing: %v", err)
	}
	// Provenance marker records the pinned input versions.
	var marker struct {
		Materials map[string]string `json:"materials"`
		Assets    map[string]int    `json:"assets"`
	}
	raw, err := os.ReadFile(filepath.Join(paths.ScratchGoal(sanitizeName(domain), p.GoalID), goalInputsMarker))
	if err != nil || json.Unmarshal(raw, &marker) != nil {
		t.Fatalf("inputs marker: %v %v", raw, err)
	}
	if marker.Materials["sha"] == "" || marker.Assets["version"] != 0 {
		t.Fatalf("inputs marker wrong: %+v", marker)
	}

	// The project is pinned: a moved branch does not change the existing
	// project's materials. Changing the declared ref does.
	write("cases/case-a/data.md", "v2\n")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")
	mustGit("branch", "main2")
	p.GoalID = "goal-2"
	work2 := paths.ScratchGoalWork(sanitizeName(domain), p.GoalID)
	if err := os.MkdirAll(work2, 0o755); err != nil {
		t.Fatal(err)
	}
	in2, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("second goal: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(in2.MaterialsDir, "cases/case-a/data.md")); string(b) != "v1\n" {
		t.Fatalf("existing project must stay pinned to v1, got %q", b)
	}
	p.GoalID = "goal-3"
	p.Materials.Ref = "main2"
	work3 := paths.ScratchGoalWork(sanitizeName(domain), p.GoalID)
	if err := os.MkdirAll(work3, 0o755); err != nil {
		t.Fatal(err)
	}
	in3, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("third goal: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(in3.MaterialsDir, "cases/case-a/data.md")); string(b) != "v2\n" {
		t.Fatalf("changed ref should materialize v2, got %q", b)
	}
	if in3.MaterialsDir == in.MaterialsDir {
		t.Fatalf("changed ref must create a distinct immutable version dir")
	}
}

func pathHasPrefix(path, prefix string) bool {
	rel, err := filepath.Rel(prefix, path)
	return err == nil && rel != ".." && !filepath.IsAbs(rel) && !(len(rel) >= 2 && rel[:2] == "..")
}

// chmodTreeWritable lets t.TempDir cleanup remove read-only version trees.
func chmodTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}
