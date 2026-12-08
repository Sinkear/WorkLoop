package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

// TestWorkspaceListReadTraversal covers the scratch workspace reader: one
// directory page, platform markers hidden, traversal rejected, and a repo
// project explicitly unsupported.
func TestWorkspaceListReadTraversal(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	st := newTestStore(t)
	ctx := context.Background()
	dom, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Type: "scratch", Name: "案例项目"})
	if err != nil {
		t.Fatalf("create domain: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,domain_id,assignee_type,assignee_id,status,created_at)
		 VALUES ('goal-ws','跑一条','`+dom.ID+`','squad','sq','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert goal: %v", err)
	}
	root := ScratchGoalDir(dom.Name, "goal-ws")
	files := map[string]string{
		"outputs/topic.md":         "# 选题\n",
		"outputs/script.md":        "正文\n",
		"materials/case/data.json": `{"ok":true}`,
		".workloop-source":         "marker",
	}
	for rel, body := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A symlink escaping the root must never be readable.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	svc := NewWorkspaceService(st)
	list, err := svc.List(ctx, "goal-ws", "", 100)
	if err != nil {
		t.Fatalf("list root: %v", err)
	}
	if !list.Exists || len(list.Entries) != 2 { // materials, outputs; escaping link skipped
		t.Fatalf("root listing wrong: %+v", list)
	}
	if list.Entries[0].Name != "materials" || !list.Entries[0].Dir {
		t.Fatalf("dirs must sort first: %+v", list.Entries)
	}
	for _, e := range list.Entries {
		if e.Name == ".workloop-source" {
			t.Fatalf("platform marker must be hidden")
		}
	}

	outputs, err := svc.List(ctx, "goal-ws", "outputs", 100)
	if err != nil || !outputs.Exists || len(outputs.Entries) != 2 {
		t.Fatalf("outputs listing: %+v, %v", outputs, err)
	}
	if outputs.Entries[0].Path != "outputs/script.md" {
		t.Fatalf("relative path wrong: %+v", outputs.Entries[0])
	}
	if _, err := svc.List(ctx, "goal-ws", "outputs/topic.md", 100); err == nil {
		t.Fatalf("listing a file must fail cleanly, not 500")
	}
	file, err := svc.ReadFile(ctx, "goal-ws", "outputs/topic.md", 1<<20)
	if err != nil || string(file.Data) != "# 选题\n" {
		t.Fatalf("read file: %+v, %v", file, err)
	}

	for _, bad := range []string{"../secret.txt", "/etc/passwd", "outputs/../../secret.txt", "escape.txt"} {
		if _, err := svc.ReadFile(ctx, "goal-ws", bad, 1<<20); err == nil {
			t.Fatalf("path %q must be rejected", bad)
		}
	}

	// A repo project has no workspace view.
	repo, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{
		Name: "代码项目", GitURL: "https://github.com/acme/repo.git",
	})
	if err != nil {
		t.Fatalf("create repo domain: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO goal (id,title,domain_id,assignee_type,assignee_id,status,created_at)
		 VALUES ('goal-repo','改代码','`+repo.ID+`','squad','sq','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert repo goal: %v", err)
	}
	if _, err := svc.List(ctx, "goal-repo", "", 100); !errors.Is(err, ErrWorkspaceUnsupported) {
		t.Fatalf("repo goal should be unsupported, got %v", err)
	}
}
