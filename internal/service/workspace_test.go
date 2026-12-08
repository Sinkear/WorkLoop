package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

// TestWorkspaceLayering covers the project→goal layering of the workspace
// reader: project materials/assets are real dirs, the goal sandbox only links
// to them, and the reader follows those links while still rejecting escapes.
func TestWorkspaceLayering(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	st := newTestStore(t)
	ctx := context.Background()
	dom, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{
		Type: "scratch", Name: "案例项目",
		Materials: &DomainMaterials{GitURL: "https://gitcode.com/Sinkear/workloop-case.git", Ref: "v1", Path: "cases/x"},
	})
	if err != nil {
		t.Fatalf("create domain: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at)
		 VALUES ('goal-ws','跑一条','`+dom.ID+`','squad','sq','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert goal: %v", err)
	}

	materials := filepath.Join(ScratchProjectMaterialsDir(dom.ID), "versions", "v1")
	assets := filepath.Join(ScratchProjectAssetsDir(dom.ID), "versions", "0")
	for _, dir := range []string{filepath.Join(materials, "cases/x"), assets} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		filepath.Join(materials, "cases/x/data.json"): `{"ok":true}`,
		filepath.Join(assets, "topic-bank.json"):      `{"items":[]}`,
	} {
		if err := os.WriteFile(rel, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("versions", "v1"), filepath.Join(ScratchProjectMaterialsDir(dom.ID), "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("versions", "0"), filepath.Join(ScratchProjectAssetsDir(dom.ID), "current")); err != nil {
		t.Fatal(err)
	}

	work := ScratchGoalWorkDir(dom.ID, "goal-ws")
	goalRoot := ScratchGoalDir(dom.ID, "goal-ws")
	for _, dir := range []string{filepath.Join(work, "outputs"), filepath.Join(work, "sg", "sg-1")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "outputs", "topic.md"), []byte("# 选题\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalRoot, ".workloop-inputs.json"), []byte(`{"materials":{"key":"v1"},"assets":{"version":0}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "materials", "versions", "v1"), filepath.Join(work, "materials")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "assets", "versions", "0"), filepath.Join(work, "assets")); err != nil {
		t.Fatal(err)
	}

	svc := NewWorkspaceService(st)
	list, err := svc.ListGoal(ctx, "goal-ws", "", 100)
	if err != nil {
		t.Fatalf("list goal: %v", err)
	}
	if !list.Exists || len(list.Entries) != 4 { // materials, assets, outputs, sg
		t.Fatalf("goal root listing wrong: %+v", list)
	}
	for _, e := range list.Entries {
		if e.Name == ".workloop-inputs.json" {
			t.Fatalf("platform marker must be hidden")
		}
	}
	// Project-level input dirs are reachable through the sandbox links.
	if b, err := svc.ReadGoalFile(ctx, "goal-ws", "materials/cases/x/data.json", 1<<20); err != nil || string(b.Data) != `{"ok":true}` {
		t.Fatalf("read through materials link: %q %v", b, err)
	}
	if b, err := svc.ReadGoalFile(ctx, "goal-ws", "assets/topic-bank.json", 1<<20); err != nil || string(b.Data) != `{"items":[]}` {
		t.Fatalf("read through assets link: %q %v", b, err)
	}
	if b, err := svc.ReadGoalFile(ctx, "goal-ws", "outputs/topic.md", 1<<20); err != nil || string(b.Data) != "# 选题\n" {
		t.Fatalf("read own output: %q %v", b, err)
	}
	if _, err := svc.ListGoal(ctx, "goal-ws", "outputs/topic.md", 100); err == nil {
		t.Fatalf("listing a file must fail cleanly")
	}

	// Project root sees the durable dirs, not a goal sandbox.
	proj, err := svc.ListProject(ctx, dom.ID, "", 100)
	if err != nil {
		t.Fatalf("list project: %v", err)
	}
	names := map[string]bool{}
	for _, e := range proj.Entries {
		names[e.Name] = true
	}
	if !names["materials"] || !names["assets"] || !names["goals"] {
		t.Fatalf("project root missing a layer: %+v", proj.Entries)
	}
	if b, err := svc.ReadProjectFile(ctx, dom.ID, "assets/current/topic-bank.json", 1<<20); err != nil || string(b.Data) != `{"items":[]}` {
		t.Fatalf("read project asset: %q %v", b, err)
	}

	// Escapes are still rejected: lexical traversal and a symlink leaving the
	// goal sandbox (goals/ is project-owned, but not a sandbox root).
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../secret.txt", "/etc/passwd", "outputs/../../secret.txt", "escape.txt"} {
		if _, err := svc.ReadGoalFile(ctx, "goal-ws", bad, 1<<20); err == nil {
			t.Fatalf("path %q must be rejected", bad)
		}
	}
	// The project listing must not show a symlink escaping to an arbitrary file.
	list, _ = svc.ListGoal(ctx, "goal-ws", "", 100)
	for _, e := range list.Entries {
		if e.Name == "escape.txt" {
			t.Fatalf("escaping symlink must be hidden")
		}
	}

	// A sandbox link may not be repointed at an arbitrary directory. Only
	// targets inside this project's own materials/assets trees are readable.
	evil := t.TempDir()
	if err := os.WriteFile(filepath.Join(evil, "host-secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(work, "materials"))
	if err := os.Symlink(evil, filepath.Join(work, "materials")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadGoalFile(ctx, "goal-ws", "materials/host-secret.txt", 1<<20); err == nil {
		t.Fatalf("repointed materials link must not be readable")
	}

	// Platform markers are never served, even when they contain credentials.
	marker := filepath.Join(ScratchProjectMaterialsDir(dom.ID), ".workloop-materials.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(`{"git_url":"https://oauth2:topsecret@example.com/x.git"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadProjectFile(ctx, dom.ID, "materials/.workloop-materials.json", 1<<20); err == nil {
		t.Fatalf("platform marker must not be readable")
	}

	// Repo projects have no workspace view.
	repo, _ := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Name: "代码项目", GitURL: "https://github.com/acme/repo.git"})
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at)
		 VALUES ('goal-repo','改代码','`+repo.ID+`','squad','sq','active','t')`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ListGoal(ctx, "goal-repo", "", 100); !errors.Is(err, ErrWorkspaceUnsupported) {
		t.Fatalf("repo goal should be unsupported, got %v", err)
	}
	if _, err := svc.ListProject(ctx, repo.ID, "", 100); !errors.Is(err, ErrWorkspaceUnsupported) {
		t.Fatalf("repo project should be unsupported, got %v", err)
	}
}

// Renaming a scratch project must not move or leak its tree, and a new
// project taking the old name must not inherit it.
func TestScratchRenameKeepsRootAndDoesNotLeak(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	st := newTestStore(t)
	ctx := context.Background()
	svc := NewDomainService(st, events.NewBus())
	old, err := svc.Create(ctx, Domain{Type: "scratch", Name: "case old"})
	if err != nil {
		t.Fatalf("create old: %v", err)
	}
	root := ScratchDomainRoot(old.ID)
	if err := os.MkdirAll(filepath.Join(root, "materials", "versions", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "materials", "versions", "v1", "data.md"), []byte("A-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	renamed, err := svc.Update(ctx, old.ID, Domain{Name: "case new"})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	ws := NewWorkspaceService(st)
	if b, err := ws.ReadProjectFile(ctx, renamed.ID, "materials/versions/v1/data.md", 1<<20); err != nil || string(b.Data) != "A-secret" {
		t.Fatalf("renamed project lost its tree: %q %v", b, err)
	}
	// A new project with the old name gets a new ID root and no inheritance.
	recreated, err := svc.Create(ctx, Domain{Type: "scratch", Name: "case old"})
	if err != nil {
		t.Fatalf("recreate: %v", err)
	}
	if ScratchDomainRoot(recreated.ID) == root {
		t.Fatalf("distinct projects must not share a scratch root")
	}
	if _, err := ws.ReadProjectFile(ctx, recreated.ID, "materials/versions/v1/data.md", 1<<20); err == nil {
		t.Fatalf("recreated project inherited the old tree")
	}
}
