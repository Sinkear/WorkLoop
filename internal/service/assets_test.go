package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

// TestAssetPromotion covers copy-on-write project assets: a promotion creates
// a NEW immutable version, copies the previous one, and switches current. The
// promoted file is plain project state, not a goal write.
func TestAssetPromotion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WORKLOOP_HOME", home)
	t.Cleanup(func() { chmodTreeWritable(home) })
	st := newTestStore(t)
	ctx := context.Background()
	dom, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Type: "scratch", Name: "资产项目"})
	if err != nil {
		t.Fatalf("create domain: %v", err)
	}
	other, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Type: "scratch", Name: "别的项目"})
	if err != nil {
		t.Fatalf("create other domain: %v", err)
	}
	insert := func(id, domain, path, content string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO run_artifact (id,project_id,run_id,goal_id,name,path,media_type,size,sha256,encoding,content,created_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,'t')`,
			id, domain, "run-"+id, "goal-"+id, filepath.Base(path), path, "text/markdown", len(content), "sha-"+id, "utf8", content); err != nil {
			t.Fatalf("insert artifact %s: %v", id, err)
		}
	}
	insert("a1", dom.ID, "outputs/topic.md", "# 选题\n")
	insert("a2", dom.ID, "outputs/data-review.md", "# 复盘\n")

	svc := NewAssetService(st)
	v, err := svc.Promote(ctx, dom.ID, "a1", "topic-bank/current-topic.md", "第一篇选题")
	if err != nil {
		t.Fatalf("promote v1: %v", err)
	}
	if v != 1 {
		t.Fatalf("first promotion version = %d, want 1", v)
	}
	vs, err := svc.ListVersions(ctx, dom.ID)
	if err != nil || len(vs) != 1 || vs[0].Version != 1 {
		t.Fatalf("versions: %+v %v", vs, err)
	}
	assets := ScratchProjectAssetsDir(dom.Name)
	body, err := os.ReadFile(filepath.Join(assets, "versions", "1", "topic-bank", "current-topic.md"))
	if err != nil || string(body) != "# 选题\n" {
		t.Fatalf("promoted content: %q %v", body, err)
	}
	if target, err := os.Readlink(filepath.Join(assets, "current")); err != nil || target != filepath.Join("versions", "1") {
		t.Fatalf("current link: %q %v", target, err)
	}

	// Second promotion is copy-on-write: v2 keeps v1's file and adds its own.
	v, err = svc.Promote(ctx, dom.ID, "a2", "reviews/latest.md", "")
	if err != nil || v != 2 {
		t.Fatalf("promote v2: %d %v", v, err)
	}
	for _, rel := range []string{"topic-bank/current-topic.md", "reviews/latest.md"} {
		if _, err := os.Stat(filepath.Join(assets, "versions", "2", rel)); err != nil {
			t.Fatalf("v2 missing %s: %v", rel, err)
		}
	}
	// v1 remains immutable.
	if _, err := os.Stat(filepath.Join(assets, "versions", "1", "reviews")); !os.IsNotExist(err) {
		t.Fatalf("v1 must stay frozen")
	}

	// An unrecorded orphan version (crash between rename and record) must be
	// quarantined, never used as the copy base, and the next version stays
	// above the recorded history.
	orphan := filepath.Join(assets, "versions", "5")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "failed-attempt.txt"), []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, err = svc.Promote(ctx, dom.ID, "a1", "topic-bank/current-topic.md", "")
	if err != nil || v != 3 {
		t.Fatalf("orphan must not advance recorded version, got v=%d err=%v", v, err)
	}
	if _, err := os.Stat(filepath.Join(assets, "versions", "3", "failed-attempt.txt")); !os.IsNotExist(err) {
		t.Fatalf("orphan bytes must not be copied into a recorded version")
	}
	if _, err := os.Stat(filepath.Join(assets, "versions", "5")); !os.IsNotExist(err) {
		t.Fatalf("orphan version must be quarantined out of versions/")
	}

	// Cross-project artifact is refused.
	if _, err := svc.Promote(ctx, other.ID, "a1", "x.md", ""); err == nil {
		t.Fatalf("artifact from another project must be refused")
	}
	// Reserved / escaping paths are refused.
	for _, bad := range []string{"", "/etc/passwd", "../x", "materials/x", "versions/2/x", "current", ".workloop-x"} {
		if _, err := svc.Promote(ctx, dom.ID, "a1", bad, ""); err == nil {
			t.Fatalf("path %q must be refused", bad)
		}
	}
	// Startup/before-pin reconciliation aligns current to the recorded max and
	// quarantines an unrecorded version.
	stray := filepath.Join(assets, "versions", "9")
	if err := os.MkdirAll(stray, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stray, "stray.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(assets, "current"))
	if err := os.Symlink(filepath.Join("versions", "9"), filepath.Join(assets, "current")); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileAll(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(assets, "current")); err != nil || target != filepath.Join("versions", "3") {
		t.Fatalf("current must align to recorded max 3, got %q %v", target, err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("unrecorded version 9 must be quarantined")
	}

	// A repo project has no assets.
	repo, _ := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Name: "代码项目", GitURL: "https://github.com/acme/repo.git"})
	insert("a3", repo.ID, "outputs/x.md", "x")
	if _, err := svc.Promote(ctx, repo.ID, "a3", "x.md", ""); !errors.Is(err, ErrWorkspaceUnsupported) {
		t.Fatalf("repo project must be unsupported, got %v", err)
	}
}

// chmodTreeWritable lets t.TempDir cleanup remove read-only asset versions.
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
