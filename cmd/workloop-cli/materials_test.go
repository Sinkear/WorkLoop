package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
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
		GoalID: "goal-1", ProjectID: "proj-1", DomainName: domain,
		Materials: &link.RunMaterials{GitURL: "file://" + src, Path: "cases/case-a"},
	}
	workdir := paths.ScratchGoalWork(p.ProjectID, p.GoalID)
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
	projectMats := paths.ScratchProjectMaterials(p.ProjectID)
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
	raw, err := os.ReadFile(filepath.Join(paths.ScratchGoal(p.ProjectID, p.GoalID), goalInputsMarker))
	if err != nil || json.Unmarshal(raw, &marker) != nil {
		t.Fatalf("inputs marker: %v %v", raw, err)
	}
	if marker.Materials["sha"] == "" || marker.Assets["version"] != 0 {
		t.Fatalf("inputs marker wrong: %+v", marker)
	}

	// An in-flight goal is authoritative: editing the project ref or rotating
	// the URL must not move the same goal's pinned inputs.
	retry := p
	mretry := *p.Materials
	retry.Materials = &mretry
	retry.Materials.Ref = "main2"
	again, err := prepareProjectInputs(ctx, retry)
	if err != nil {
		t.Fatalf("same-goal ref edit: %v", err)
	}
	if again.MaterialsDir != in.MaterialsDir {
		t.Fatalf("same goal moved after a ref edit: %q -> %q", in.MaterialsDir, again.MaterialsDir)
	}
	mretry = *p.Materials
	retry.Materials = &mretry
	retry.Materials.GitURL = "https://oauth2:rotated@127.0.0.1:1/unreachable.git"
	again, err = prepareProjectInputs(ctx, retry)
	if err != nil {
		t.Fatalf("same-goal URL edit must not fetch: %v", err)
	}
	if again.MaterialsDir != in.MaterialsDir {
		t.Fatalf("same goal moved after a URL edit: %q -> %q", in.MaterialsDir, again.MaterialsDir)
	}

	// The project is pinned: a moved branch does not change the existing
	// project's materials. Changing the declared ref does.
	write("cases/case-a/data.md", "v2\n")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	mustGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")
	mustGit("branch", "main2")
	p.GoalID = "goal-2"
	work2 := paths.ScratchGoalWork(p.ProjectID, p.GoalID)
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
	work3 := paths.ScratchGoalWork(p.ProjectID, p.GoalID)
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

// materials.path must never select the cache's .git tree (credential-bearing
// config) or any nested .git directory.
func TestProjectInputsRejectsGitPath(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	ctx := context.Background()
	src := t.TempDir()
	if out, err := runGit(ctx, src, "init", "-q"); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(src, "a.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGit(ctx, src, "-c", "user.name=t", "-c", "user.email=t@t", "add", "."); err != nil {
		t.Fatalf("add: %v %s", err, out)
	}
	if out, err := runGit(ctx, src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1"); err != nil {
		t.Fatalf("commit: %v %s", err, out)
	}
	for _, path := range []string{".git", "a/.git", "a/.git/config"} {
		p := link.RunDispatchParams{
			GoalID: "g", ProjectID: "proj-git", DomainName: "p",
			Materials: &link.RunMaterials{GitURL: "file://" + src, Path: path},
		}
		if _, err := prepareProjectInputs(ctx, p); err == nil {
			t.Fatalf("materials.path %q must be rejected", path)
		}
	}
}

// A real directory at work/materials is not ours to delete; an old layout or
// agent-created dir must fail the run instead of being replaced recursively.
func TestLinkGoalInputsRefusesRealDir(t *testing.T) {
	work := t.TempDir()
	mats := t.TempDir()
	assets := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "materials"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "materials", "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := linkGoalInputs(work, &projectInputs{MaterialsDir: mats, AssetsDir: assets})
	if err == nil {
		t.Fatal("real materials dir must be refused")
	}
	if _, serr := os.Stat(filepath.Join(work, "materials", "keep.txt")); serr != nil {
		t.Fatalf("real directory was deleted: %v", serr)
	}
}

// Concurrent current-symlink switches must use unique temp names and leave a
// valid final link, not fail on a shared .current.tmp.
func TestUpdateCurrentSymlinkConcurrent(t *testing.T) {
	root := t.TempDir()
	for _, v := range []string{"versions/1", "versions/2"} {
		if err := os.MkdirAll(filepath.Join(root, v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			target := "versions/1"
			if i%2 == 0 {
				target = "versions/2"
			}
			if err := updateCurrentSymlink(root, target); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	if target != "versions/1" && target != "versions/2" {
		t.Fatalf("current link corrupted: %q", target)
	}
}

// A pre-url_hash marker (old layout, raw git_url) must keep its pinned version
// across a branch move, then be upgraded to the sanitized marker format.
func TestLegacyMaterialMarkerKeepsPinnedVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	ctx := context.Background()
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, "data.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("v1\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	git("branch", "-M", "main")

	domain := "legacy 项目"
	rawURL := "file://" + src
	p := link.RunDispatchParams{
		GoalID: "g1", ProjectID: "proj-legacy", DomainName: domain,
		Materials: &link.RunMaterials{GitURL: rawURL, Path: "data.md"},
	}
	in, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	matsRoot := paths.ScratchProjectMaterials(p.ProjectID)
	markerPath := filepath.Join(matsRoot, materialsSourceMarker)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["url_hash"] == nil || m["url_hash"] == "" {
		t.Fatalf("new marker must carry url_hash: %s", raw)
	}
	// Downgrade to the pre-url_hash shape.
	delete(m, "url_hash")
	m["git_url"] = rawURL
	old, _ := json.Marshal(m)
	if err := os.WriteFile(markerPath, old, 0o644); err != nil {
		t.Fatal(err)
	}

	write("v2\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")
	p.GoalID = "g2"
	in2, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("prepare legacy: %v", err)
	}
	if in2.MaterialsDir != in.MaterialsDir {
		t.Fatalf("legacy marker must keep the pinned version, got %q -> %q", in.MaterialsDir, in2.MaterialsDir)
	}
	if b, _ := os.ReadFile(filepath.Join(in2.MaterialsDir, "data.md")); string(b) != "v1\n" {
		t.Fatalf("legacy marker silently moved to the branch tip: %q", b)
	}
	raw, _ = os.ReadFile(markerPath)
	m = map[string]any{}
	_ = json.Unmarshal(raw, &m)
	if m["url_hash"] == nil || m["url_hash"] == "" {
		t.Fatalf("legacy marker must be upgraded with url_hash: %s", raw)
	}
}

// A same-goal retry with both markers legacy must scrub BOTH markers, not just
// the goal one, and never leave the raw credential on disk.
func TestGoalMarkerHitScrubsLegacyProjectMarker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	ctx := context.Background()
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(src, "data.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	git("branch", "-M", "main")

	domain := "scrub 项目"
	p := link.RunDispatchParams{
		GoalID: "g1", ProjectID: "proj-scrub", DomainName: domain,
		Materials: &link.RunMaterials{GitURL: "file://" + src, Path: "data.md"},
	}
	if _, err := prepareProjectInputs(ctx, p); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	goalRoot := paths.ScratchGoal(p.ProjectID, p.GoalID)
	projectMarker := filepath.Join(paths.ScratchProjectMaterials(p.ProjectID), materialsSourceMarker)
	goalMarker := filepath.Join(goalRoot, materialsSourceMarker)
	rawSecret := "https://oauth2:topsecret@example.invalid/case.git"
	for _, path := range []string{projectMarker, goalMarker} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "url_hash")
		m["git_url"] = rawSecret
		out, _ := json.Marshal(m)
		if err := os.WriteFile(path, out, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := prepareProjectInputs(ctx, p); err != nil {
		t.Fatalf("retry same goal: %v", err)
	}
	for _, path := range []string{projectMarker, goalMarker} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "topsecret") {
			t.Fatalf("marker %s still contains the credential: %s", path, b)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["url_hash"] == nil || m["url_hash"] == "" {
			t.Fatalf("marker %s was not upgraded with url_hash: %s", path, b)
		}
	}
}

// The materials version key must include the declared subtree: two paths at
// the same URL/ref get distinct dirs, each containing only its own input.
func TestMaterialsPathChangesVersionIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	ctx := context.Background()
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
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
	git("init", "-q")
	write("cases/a/data.md", "A\n")
	write("cases/b/data.md", "B\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	git("branch", "-M", "main")

	domain := "path 项目"
	mk := func(goal, path string) link.RunDispatchParams {
		return link.RunDispatchParams{
			GoalID: goal, ProjectID: "proj-path", DomainName: domain,
			Materials: &link.RunMaterials{GitURL: "file://" + src, Path: path},
		}
	}
	a, err := prepareProjectInputs(ctx, mk("ga", "cases/a"))
	if err != nil {
		t.Fatalf("prepare a: %v", err)
	}
	b, err := prepareProjectInputs(ctx, mk("gb", "cases/b"))
	if err != nil {
		t.Fatalf("prepare b: %v", err)
	}
	if a.MaterialsDir == b.MaterialsDir {
		t.Fatalf("different paths must use different version dirs")
	}
	if data, _ := os.ReadFile(filepath.Join(a.MaterialsDir, "cases/a/data.md")); string(data) != "A\n" {
		t.Fatalf("version A content: %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(b.MaterialsDir, "cases/b/data.md")); string(data) != "B\n" {
		t.Fatalf("version B content: %q", data)
	}
}

// A legacy name-keyed root migrated to the project-ID layout must keep its
// material pin across a branch move; the absolute marker dir must be rewritten.
func TestMigratedRootKeepsMaterialPinAcrossBranchMove(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dom, err := service.NewDomainService(st, events.NewBus()).Create(ctx, service.Domain{Type: "scratch", Name: "migrated case"})
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(src, "data.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("v1\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	git("branch", "-M", "main")

	oldRoot := filepath.Join(paths.Runs(), "scratch", service.SanitizeDirName(dom.Name))
	versionDir := filepath.Join(oldRoot, "materials", "versions", "v1")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "data.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := map[string]any{
		"git_url": "file://" + src, "ref": "main", "path": "data.md",
		"dir": versionDir, "key": "v1", "sha": "oldsha",
	}
	body, _ := json.Marshal(marker)
	if err := os.MkdirAll(filepath.Join(oldRoot, "materials"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldRoot, "materials", materialsSourceMarker), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := service.MigrateScratchRoots(ctx, st); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	write("v2\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")

	p := link.RunDispatchParams{
		GoalID: "g1", ProjectID: dom.ID, DomainName: dom.Name,
		Materials: &link.RunMaterials{GitURL: "file://" + src, Ref: "main", Path: "data.md"},
	}
	in, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("prepare after migration: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(in.MaterialsDir, "data.md")); string(b) != "v1\n" {
		t.Fatalf("migrated pin silently moved to branch tip: %q", b)
	}
}

// Retry-state: the ID root already exists (4108942 or a crash) with stale
// absolute marker dirs; a later MigrateScratchRoots must repair them and a
// resumed goal must keep v1 after the branch moves.
func TestRetryMigrationRepairsStaleMarkers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dom, err := service.NewDomainService(st, events.NewBus()).Create(ctx, service.Domain{Type: "scratch", Name: "retry case"})
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := runGit(ctx, src, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(src, "data.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("v1\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v1")
	git("branch", "-M", "main")

	realRoot := paths.ScratchDomain(dom.ID)
	versionDir := filepath.Join(realRoot, "materials", "versions", "v1")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "data.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, service.ScratchRootOwnerMarker), []byte(dom.ID), 0o644); err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(paths.Runs(), "scratch", service.SanitizeDirName(dom.Name), "materials", "versions", "v1")
	marker := map[string]any{
		"git_url": "file://" + src, "ref": "main", "path": "data.md",
		"dir": staleDir, "key": "v1", "sha": "oldsha",
	}
	body, _ := json.Marshal(marker)
	for _, path := range []string{
		filepath.Join(realRoot, "materials", materialsSourceMarker),
		filepath.Join(realRoot, "goals", "g1", materialsSourceMarker),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.MigrateScratchRoots(ctx, st); err != nil {
		t.Fatalf("retry migrate: %v", err)
	}
	write("v2\n")
	git("-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "v2")
	p := link.RunDispatchParams{
		GoalID: "g1", ProjectID: dom.ID, DomainName: dom.Name,
		Materials: &link.RunMaterials{GitURL: "file://" + src, Ref: "main", Path: "data.md"},
	}
	in, err := prepareProjectInputs(ctx, p)
	if err != nil {
		t.Fatalf("prepare after retry migration: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(in.MaterialsDir, "data.md")); string(b) != "v1\n" {
		t.Fatalf("retry-migrated pin moved to branch tip: %q", b)
	}
}
