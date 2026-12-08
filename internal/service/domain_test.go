package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/paths"
)

// TestDomainCRUD covers the domain lifecycle: create with defaults, read
// back, list, and validation gates.
func TestDomainCRUD(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()

	d, err := svc.Create(ctx, Domain{
		Name:   "workloop",
		GitURL: "https://github.com/Sinkear/workloop.git",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if d.Type != "repo" {
		t.Fatalf("expected default type repo, got %q", d.Type)
	}
	if d.MaxRunDuration != 7200 {
		t.Fatalf("expected default max_run_duration 7200, got %d", d.MaxRunDuration)
	}

	got, err := svc.Get(ctx, d.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "workloop" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	all, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 1 || all[0].ID != d.ID {
		t.Fatalf("list mismatch: %+v", all)
	}

	// Validation gates.
	if _, err := svc.Create(ctx, Domain{Name: "x"}); err == nil {
		t.Fatalf("expected validation error for missing git_url")
	}
	if _, err := svc.Get(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

// TestUpdateDomainTypeGuard covers the edit-path type guard: type is fixed
// at creation, and Update must validate against the DB's real type, not the
// (often-empty) value in the request body. The frontend edit form omits type
// entirely — without the guard, a scratch domain could silently absorb issue
// tracking config (type ↔ capability contradiction) because the scratch
// branch in validateIssueTracking never fires on d.Type == "".
func TestUpdateDomainTypeGuard(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()

	// A scratch domain — no repo, so issue tracking must be rejected on edit.
	scratch, err := svc.Create(ctx, Domain{Name: "notebook", Type: "scratch"})
	if err != nil {
		t.Fatalf("create scratch: %v", err)
	}
	if scratch.Type != "scratch" {
		t.Fatalf("expected scratch, got %q", scratch.Type)
	}
	// validateIssueTracking now sees the real type (scratch) and must refuse
	// issue config even though the request body carries no type field.
	if _, err := svc.Update(ctx, scratch.ID, Domain{
		IssueRepo:     "workloop/notebook",
		IssueAssignee: "someone",
	}); err == nil {
		t.Fatalf("expected scratch domain to reject issue tracking on edit")
	}

	// A repo domain — editing without type (the normal frontend path) keeps
	// working and persists the git config.
	repo, err := svc.Create(ctx, Domain{
		Name:   "workloop",
		Type:   "repo",
		GitURL: "https://github.com/Sinkear/workloop.git",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	updated, err := svc.Update(ctx, repo.ID, Domain{
		GitURL:         "https://github.com/Sinkear/workloop.git",
		GitCredentials: "token-xyz",
	})
	if err != nil {
		t.Fatalf("update repo without type: %v", err)
	}
	if updated.Type != "repo" || updated.GitCredentials != "token-xyz" {
		t.Fatalf("repo edit round-trip mismatch: %+v", updated)
	}

	// A request that tries to flip the type must be refused loudly — the edit
	// path must never silently swallow a type change into a contradiction.
	if _, err := svc.Update(ctx, repo.ID, Domain{
		Type:   "scratch",
		GitURL: "https://github.com/Sinkear/workloop.git",
	}); err == nil {
		t.Fatalf("expected error when editing tries to change type repo→scratch")
	}
	if _, err := svc.Update(ctx, scratch.ID, Domain{
		Type: "repo",
	}); err == nil {
		t.Fatalf("expected error when editing tries to change type scratch→repo")
	}
}

// TestDomainAcceptanceLevel covers the project-level acceptance mode
// (验收级别): create validation + persistence, rename/acceptance on Update
// (empty incoming = keep), the coded duplicate-name error, List/Get exposure,
// and the explicit SetAcceptanceLevel clear path (” = 待定/未设置).
func TestDomainAcceptanceLevel(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()

	// Create rejects an unknown level loudly.
	if _, err := svc.Create(ctx, Domain{
		Name: "bad", GitURL: "https://github.com/workloop/bad.git", AcceptanceLevel: "auto",
	}); err == nil || !errors.Is(err, ErrValidation) {
		t.Fatalf("expected validation error for acceptance_level=auto, got %v", err)
	}

	// Create persists hitl/hootl; unset stays "" and round-trips as such.
	for _, level := range []string{"hitl", "hootl", ""} {
		name := "d-" + level
		d, err := svc.Create(ctx, Domain{
			Name:            name,
			GitURL:          "https://github.com/workloop/" + name + ".git",
			AcceptanceLevel: level,
		})
		if err != nil {
			t.Fatalf("create %q: %v", level, err)
		}
		if d.AcceptanceLevel != level {
			t.Fatalf("create %q: got %q", level, d.AcceptanceLevel)
		}
		got, err := svc.Get(ctx, d.ID)
		if err != nil {
			t.Fatalf("get %q: %v", level, err)
		}
		if got.AcceptanceLevel != level {
			t.Fatalf("get %q: got %q", level, got.AcceptanceLevel)
		}
	}

	// List exposes acceptance_level for every row.
	all, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	seen := map[string]string{}
	for _, d := range all {
		seen[d.Name] = d.AcceptanceLevel
	}
	if seen["d-hitl"] != "hitl" || seen["d-hootl"] != "hootl" || seen["d-"] != "" {
		t.Fatalf("list acceptance levels mismatch: %+v", seen)
	}

	// Update: empty incoming name/acceptance mean "keep the old values".
	target, err := svc.Create(ctx, Domain{
		Name: "alpha", GitURL: "https://github.com/workloop/alpha.git", AcceptanceLevel: "hitl",
	})
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	if _, err := svc.Create(ctx, Domain{
		Name: "beta", GitURL: "https://github.com/workloop/beta.git",
	}); err != nil {
		t.Fatalf("create beta: %v", err)
	}
	updated, err := svc.Update(ctx, target.ID, Domain{
		GitURL: "https://github.com/workloop/alpha.git", // partial edit carries no name/acceptance
	})
	if err != nil {
		t.Fatalf("update keep: %v", err)
	}
	if updated.Name != "alpha" || updated.AcceptanceLevel != "hitl" {
		t.Fatalf("empty incoming fields must keep old values: %+v", updated)
	}

	// Rename + change the level in one edit.
	updated, err = svc.Update(ctx, target.ID, Domain{
		Name:            "alpha-2",
		GitURL:          "https://github.com/workloop/alpha.git",
		AcceptanceLevel: "hootl",
	})
	if err != nil {
		t.Fatalf("update rename: %v", err)
	}
	if updated.Name != "alpha-2" || updated.AcceptanceLevel != "hootl" {
		t.Fatalf("rename/level round-trip mismatch: %+v", updated)
	}

	// A non-empty name that collides with another domain is a coded dup error.
	_, err = svc.Update(ctx, target.ID, Domain{
		Name:   "beta",
		GitURL: "https://github.com/workloop/alpha.git",
	})
	var ce CodedError
	if err == nil || !errors.As(err, &ce) || ce.Code() != CodeDomainNameExists {
		t.Fatalf("expected coded dup-name error, got %v", err)
	}

	// Invalid level on update is rejected (non-empty incoming).
	if _, err := svc.Update(ctx, target.ID, Domain{
		Name:            "alpha-2",
		GitURL:          "https://github.com/workloop/alpha.git",
		AcceptanceLevel: "auto",
	}); err == nil || !errors.Is(err, ErrValidation) {
		t.Fatalf("expected validation error on bad update level, got %v", err)
	}

	// SetAcceptanceLevel is the explicit path that can CLEAR back to 待定.
	cleared, err := svc.SetAcceptanceLevel(ctx, target.ID, "")
	if err != nil {
		t.Fatalf("clear acceptance level: %v", err)
	}
	if cleared.AcceptanceLevel != "" {
		t.Fatalf("expected cleared level, got %q", cleared.AcceptanceLevel)
	}
	set, err := svc.SetAcceptanceLevel(ctx, target.ID, "hitl")
	if err != nil || set.AcceptanceLevel != "hitl" {
		t.Fatalf("set hitl: %+v %v", set, err)
	}
	if _, err := svc.SetAcceptanceLevel(ctx, target.ID, "nope"); err == nil || !errors.Is(err, ErrValidation) {
		t.Fatalf("expected validation error for bad level, got %v", err)
	}
	if _, err := svc.SetAcceptanceLevel(ctx, "missing", "hitl"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for missing domain, got %v", err)
	}
}

// TestDomainMaterialsScratchOnly covers the scratch project materials source:
// it round-trips through Create/Get/List, defaults ref to main, survives an
// unrelated Update, and is rejected on a repo domain.
func TestDomainMaterialsScratchOnly(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()

	d, err := svc.Create(ctx, Domain{
		Type: "scratch", Name: "小红书案例",
		Materials: &DomainMaterials{
			GitURL: "https://gitcode.com/Sinkear/workloop-case.git",
			Path:   "/cases/xhs-creator/",
		},
	})
	if err != nil {
		t.Fatalf("create scratch with materials: %v", err)
	}
	if d.Materials == nil || d.Materials.Ref != "main" {
		t.Fatalf("materials ref should default to main: %+v", d.Materials)
	}
	if d.Materials.Path != "cases/xhs-creator" {
		t.Fatalf("materials path not normalized: %q", d.Materials.Path)
	}
	got, err := svc.Get(ctx, d.ID)
	if err != nil || got.Materials == nil || got.Materials.GitURL != d.Materials.GitURL {
		t.Fatalf("materials did not round-trip: %+v, %v", got, err)
	}
	all, err := svc.List(ctx)
	if err != nil || len(all) != 1 || all[0].Materials == nil {
		t.Fatalf("list lost materials: %+v, %v", all, err)
	}
	// An unrelated edit (the form sends no materials) must preserve them.
	updated, err := svc.Update(ctx, d.ID, Domain{Name: "小红书案例（改名）"})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Materials == nil || updated.Materials.Path != "cases/xhs-creator" {
		t.Fatalf("update dropped materials: %+v", updated.Materials)
	}

	if _, err := svc.Create(ctx, Domain{
		Name: "代码仓", GitURL: "https://github.com/acme/repo.git",
		Materials: &DomainMaterials{GitURL: "https://github.com/acme/materials.git"},
	}); err == nil {
		t.Fatalf("repo domain must reject materials")
	}
	if _, err := svc.Create(ctx, Domain{
		Type: "scratch", Name: "坏材料", Materials: &DomainMaterials{GitURL: "https://x/y.git", Path: "../escape"},
	}); err == nil {
		t.Fatalf("materials.path must reject ..")
	}
}

// Lossy sanitization must not let two scratch projects share one on-disk
// materials/assets tree.
func TestDomainScratchRootCollision(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()
	if _, err := svc.Create(ctx, Domain{Type: "scratch", Name: "a b"}); err != nil {
		t.Fatalf("create first scratch: %v", err)
	}
	if _, err := svc.Create(ctx, Domain{Type: "scratch", Name: "a.b"}); err == nil {
		t.Fatalf("colliding scratch root must be refused")
	}
	// A repo project does not own a scratch root, so the same sanitized name
	// is not a conflict.
	if _, err := svc.Create(ctx, Domain{Name: "a/b", GitURL: "https://github.com/acme/a.git"}); err != nil {
		t.Fatalf("repo name must not be constrained by scratch roots: %v", err)
	}
	// Rename collision is checked too.
	other, err := svc.Create(ctx, Domain{Type: "scratch", Name: "other"})
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	if _, err := svc.Update(ctx, other.ID, Domain{Name: "a b"}); err == nil {
		t.Fatalf("rename onto an existing scratch root must be refused")
	}
}

// The sanitized-root check and insert must be serialized; two concurrent
// creates that sanitize to the same root may not both succeed.
func TestDomainScratchRootCollisionConcurrent(t *testing.T) {
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, name := range []string{"race-0 a", "race-0.a"} {
		go func(name string) {
			<-start
			_, err := svc.Create(ctx, Domain{Type: "scratch", Name: name})
			errs <- err
		}(name)
	}
	close(start)
	success := 0
	for i := 0; i < 2; i++ {
		if err := <-errs; err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("exactly one colliding create may succeed, got %d", success)
	}
}

// Legacy name-keyed scratch roots migrate to the immutable project-ID layout.
func TestMigrateScratchRoots(t *testing.T) {
	t.Setenv("WORKLOOP_HOME", t.TempDir())
	st := newTestStore(t)
	svc := NewDomainService(st, events.NewBus())
	ctx := context.Background()
	dom, err := svc.Create(ctx, Domain{Type: "scratch", Name: "legacy name"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	oldRoot := filepath.Join(paths.Runs(), "scratch", SanitizeDirName(dom.Name))
	if err := os.MkdirAll(filepath.Join(oldRoot, "materials"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldRoot, "materials", "x.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MigrateScratchRoots(ctx, st); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	newRoot := ScratchDomainRoot(dom.ID)
	if b, err := os.ReadFile(filepath.Join(newRoot, "materials", "x.md")); err != nil || string(b) != "x" {
		t.Fatalf("migrated root missing data: %q %v", b, err)
	}
	if _, err := os.Stat(oldRoot); !os.IsNotExist(err) {
		t.Fatalf("old root should be gone: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(newRoot, ScratchRootOwnerMarker)); err != nil || string(b) != dom.ID {
		t.Fatalf("owner marker: %q %v", b, err)
	}
	// Idempotent.
	if err := MigrateScratchRoots(ctx, st); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}
