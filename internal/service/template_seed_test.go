package service

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSeedDefaultRepoWritesWorkloopCase — first boot with no configured source
// installs the built-in practice repo (the case library), so the project /
// squad / workflow practice sections are not empty by default.
func TestSeedDefaultRepoWritesWorkloopCase(t *testing.T) {
	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()

	seeded, err := svc.SeedDefaultRepo(ctx)
	if err != nil {
		t.Fatalf("seed default repo: %v", err)
	}
	if !seeded {
		t.Fatal("expected first seed to write the default source")
	}
	cfg, err := svc.RepoConfig(ctx)
	if err != nil {
		t.Fatalf("repo config: %v", err)
	}
	if cfg.GitURL != DefaultTemplateRepoURL || cfg.Branch != DefaultTemplateRepoBranch {
		t.Fatalf("unexpected seeded config: %+v", cfg)
	}
	if !strings.Contains(cfg.GitURL, "workloop-case") {
		t.Fatalf("default source must be the case repo, got %s", cfg.GitURL)
	}

	// Idempotent: the next boot finds the key and leaves it alone.
	seeded, err = svc.SeedDefaultRepo(ctx)
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatal("second seed must not rewrite an existing source")
	}
}

// TestSeedDefaultRepoRespectsUserSource — a source configured by the deployer
// (including one written by an older version) always wins; boot never points
// the practice library at a different repository behind their back.
func TestSeedDefaultRepoRespectsUserSource(t *testing.T) {
	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()

	const userURL = "https://example.invalid/my-templates.git"
	if err := svc.SetRepoConfig(ctx, TemplateRepoConfig{GitURL: userURL, Branch: "release"}); err != nil {
		t.Fatalf("set user repo: %v", err)
	}
	seeded, err := svc.SeedDefaultRepo(ctx)
	if err != nil {
		t.Fatalf("seed with user source: %v", err)
	}
	if seeded {
		t.Fatal("seed must not overwrite a user-configured source")
	}
	cfg, err := svc.RepoConfig(ctx)
	if err != nil {
		t.Fatalf("repo config: %v", err)
	}
	if cfg.GitURL != userURL || cfg.Branch != "release" {
		t.Fatalf("user config was overwritten: %+v", cfg)
	}
}

// TestSeedDefaultRepoRepairsEmptyConfig — a half-written config (empty git_url)
// would make List fail forever; the boot seed repairs it with the case source.
func TestSeedDefaultRepoRepairsEmptyConfig(t *testing.T) {
	st := newTestStore(t)
	settings := NewSettingsService(st)
	svc := NewTemplateService(st, settings)
	ctx := context.Background()
	if err := settings.Set(ctx, templateRepoKey, `{"git_url":"","branch":"main"}`); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	seeded, err := svc.SeedDefaultRepo(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("empty git_url must be repaired")
	}
	cfg, err := svc.RepoConfig(ctx)
	if err != nil {
		t.Fatalf("repo config: %v", err)
	}
	if cfg.GitURL != DefaultTemplateRepoURL {
		t.Fatalf("expected default source, got %+v", cfg)
	}
}

// TestSeedDefaultRepoLeavesCorruptConfig — a corrupt / legacy-shaped value is
// not silently replaced with the default repo. RepoConfig keeps reporting the
// validation error so the operator can see the bad value and fix it.
func TestSeedDefaultRepoLeavesCorruptConfig(t *testing.T) {
	st := newTestStore(t)
	settings := NewSettingsService(st)
	svc := NewTemplateService(st, settings)
	ctx := context.Background()
	const corrupt = `{"git_url":`
	if err := settings.Set(ctx, templateRepoKey, corrupt); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}
	seeded, err := svc.SeedDefaultRepo(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("corrupt config must not be overwritten")
	}
	raw, err := settings.Get(ctx, templateRepoKey)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if raw != corrupt {
		t.Fatalf("corrupt config changed: %q", raw)
	}
	if _, err := svc.RepoConfig(ctx); err == nil {
		t.Fatal("corrupt config must still surface a validation error")
	}
}

// TestSeedThenRefreshListsCaseTemplates — after the seed, one refresh fills the
// cache with the case's three entries (project / squad / workflow) so all three
// practice sections can render them. The fetch is stubbed: this test never
// touches GitCode.
func TestSeedThenRefreshListsCaseTemplates(t *testing.T) {
	old := fetchTemplateFiles
	t.Cleanup(func() { fetchTemplateFiles = old })
	fetchTemplateFiles = func(context.Context, TemplateRepoConfig, string) (map[string]string, error) {
		return caseTemplateFiles(), nil
	}

	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()
	if seeded, err := svc.SeedDefaultRepo(ctx); err != nil || !seeded {
		t.Fatalf("seed default repo: seeded=%v err=%v", seeded, err)
	}
	res, err := svc.Refresh(ctx, "")
	if err != nil {
		t.Fatalf("refresh seeded source: %v", err)
	}
	if res.Fetched != 3 || len(res.Errors) != 0 {
		t.Fatalf("expected 3 case templates, got fetched=%d errors=%v", res.Fetched, res.Errors)
	}

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 listed templates, got %d", len(list))
	}
	byKind := map[string]bool{}
	for _, tpl := range list {
		byKind[tpl.Kind] = true
		if !hasCaseTag(tpl.Tags, "xhs-creator") {
			t.Fatalf("template %s lost its case tag: %v", tpl.ID, tpl.Tags)
		}
	}
	for _, kind := range []string{TemplateKindProject, TemplateKindSquad, TemplateKindWorkflow} {
		if !byKind[kind] {
			t.Fatalf("practice section %s has no case entry: %v", kind, byKind)
		}
	}
	// The frontend asks per section; pin the server-side filter for each.
	for _, tc := range []struct{ filter, want string }{
		{"project", TemplateKindProject},
		{"squad", TemplateKindSquad},
		{"workflow", TemplateKindWorkflow},
	} {
		list, err := svc.List(ctx, tc.filter)
		if err != nil {
			t.Fatalf("list %s: %v", tc.filter, err)
		}
		if len(list) != 1 || list[0].Kind != tc.want {
			t.Fatalf("filter %q must return one %s, got %+v", tc.filter, tc.want, list)
		}
	}
}

// TestListCoalescesStartupRefresh — the startup Refresh and the first page's
// lazy List must share ONE clone while the fetch is still in flight. The List
// caller joins the in-flight call instead of starting a second clone.
func TestListCoalescesStartupRefresh(t *testing.T) {
	old := fetchTemplateFiles
	t.Cleanup(func() { fetchTemplateFiles = old })
	var fetches int32
	started := make(chan struct{})
	release := make(chan struct{})
	fetchTemplateFiles = func(context.Context, TemplateRepoConfig, string) (map[string]string, error) {
		if n := atomic.AddInt32(&fetches, 1); n == 1 {
			close(started)
		}
		<-release
		return caseTemplateFiles(), nil
	}

	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()
	if seeded, err := svc.SeedDefaultRepo(ctx); err != nil || !seeded {
		t.Fatalf("seed default repo: seeded=%v err=%v", seeded, err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := svc.Refresh(ctx, "")
		refreshErr <- err
	}()
	awaitSignal(t, started, "startup refresh to start")
	if got := atomic.LoadInt32(&fetches); got != 1 {
		t.Fatalf("startup refresh must run exactly one fetch, got %d", got)
	}

	listErr := make(chan error, 1)
	go func() {
		list, err := svc.List(ctx, "")
		if err == nil && len(list) != 3 {
			err = fmt.Errorf("expected 3 templates, got %d", len(list))
		}
		listErr <- err
	}()
	// Give lazy List a chance to reach startRefresh: if it starts its own
	// clone, the fetch counter becomes 2 while the first is still blocked.
	time.Sleep(100 * time.Millisecond)
	if got := atomic.LoadInt32(&fetches); got != 1 {
		t.Fatalf("lazy List started a second clone while startup fetch was in flight: %d", got)
	}
	close(release)
	if err := awaitError(t, refreshErr, "startup refresh"); err != nil {
		t.Fatalf("startup refresh: %v", err)
	}
	if err := awaitError(t, listErr, "lazy list"); err != nil {
		t.Fatalf("lazy list: %v", err)
	}
	if got := atomic.LoadInt32(&fetches); got != 1 {
		t.Fatalf("startup + lazy must coalesce to 1 clone, got %d", got)
	}
}

// TestListCoalescesFailedRefresh — a failed in-flight fetch is broadcast to
// waiters too. Each List returns an error promptly instead of serially
// re-running the full clone.
func TestListCoalescesFailedRefresh(t *testing.T) {
	old := fetchTemplateFiles
	t.Cleanup(func() { fetchTemplateFiles = old })
	var fetches int32
	started := make(chan struct{})
	release := make(chan struct{})
	fetchTemplateFiles = func(context.Context, TemplateRepoConfig, string) (map[string]string, error) {
		if n := atomic.AddInt32(&fetches, 1); n == 1 {
			close(started)
		}
		<-release
		return nil, context.DeadlineExceeded
	}

	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()
	if seeded, err := svc.SeedDefaultRepo(ctx); err != nil || !seeded {
		t.Fatalf("seed default repo: seeded=%v err=%v", seeded, err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := svc.Refresh(ctx, "")
		refreshErr <- err
	}()
	awaitSignal(t, started, "refresh to start")
	listErr := make(chan error, 1)
	go func() {
		_, err := svc.List(ctx, "")
		listErr <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if got := atomic.LoadInt32(&fetches); got != 1 {
		t.Fatalf("waiter must not start its own fetch, got %d", got)
	}
	close(release)
	if err := awaitError(t, refreshErr, "refresh"); err == nil {
		t.Fatal("refresh must fail")
	}
	if err := awaitError(t, listErr, "list"); err == nil {
		t.Fatal("list must surface the shared failure instead of retrying")
	}
	if got := atomic.LoadInt32(&fetches); got != 1 {
		t.Fatalf("failed refresh must be shared, got %d fetches", got)
	}
}

// TestListRefreshWhenSourceChanges — a cache from another configured source is
// never served. After the user switches the practice source, the list either
// refreshes to the new repo or errors; it cannot keep showing old-source cards.
func TestListRefreshWhenSourceChanges(t *testing.T) {
	old := fetchTemplateFiles
	t.Cleanup(func() { fetchTemplateFiles = old })
	fetchTemplateFiles = func(_ context.Context, cfg TemplateRepoConfig, _ string) (map[string]string, error) {
		if strings.Contains(cfg.GitURL, "old.example") {
			return squadRegistryFiles("old-squad"), nil
		}
		if strings.Contains(cfg.GitURL, "new.example") {
			return squadRegistryFiles("new-squad"), nil
		}
		return nil, context.DeadlineExceeded
	}

	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()
	if err := svc.SetRepoConfig(ctx, TemplateRepoConfig{GitURL: "https://old.example/templates.git", Branch: "main"}); err != nil {
		t.Fatalf("set old source: %v", err)
	}
	if _, err := svc.Refresh(ctx, ""); err != nil {
		t.Fatalf("refresh old source: %v", err)
	}

	if err := svc.SetRepoConfig(ctx, TemplateRepoConfig{GitURL: "https://new.example/templates.git", Branch: "main"}); err != nil {
		t.Fatalf("set new source: %v", err)
	}
	list, err := svc.List(ctx, "squad")
	if err != nil {
		t.Fatalf("list after source switch: %v", err)
	}
	if len(list) != 1 || list[0].ID != "new-squad" {
		t.Fatalf("source switch must refresh to the new repo, got %+v", list)
	}
}

// TestListDoesNotServeOtherSourceCache — when the cache belongs to the old
// source and the new source is unreachable, List returns an error rather than
// the old cards.
func TestListDoesNotServeOtherSourceCache(t *testing.T) {
	old := fetchTemplateFiles
	t.Cleanup(func() { fetchTemplateFiles = old })
	fetchTemplateFiles = func(_ context.Context, cfg TemplateRepoConfig, _ string) (map[string]string, error) {
		if strings.Contains(cfg.GitURL, "old.example") {
			return squadRegistryFiles("old-squad"), nil
		}
		return nil, context.DeadlineExceeded
	}

	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	ctx := context.Background()
	if err := svc.SetRepoConfig(ctx, TemplateRepoConfig{GitURL: "https://old.example/templates.git", Branch: "main"}); err != nil {
		t.Fatalf("set old source: %v", err)
	}
	if _, err := svc.Refresh(ctx, ""); err != nil {
		t.Fatalf("refresh old source: %v", err)
	}
	if err := svc.SetRepoConfig(ctx, TemplateRepoConfig{GitURL: "https://broken.example/templates.git", Branch: "main"}); err != nil {
		t.Fatalf("set broken source: %v", err)
	}
	list, err := svc.List(ctx, "squad")
	if err == nil {
		t.Fatalf("old-source cache must not be served after switch: %+v", list)
	}
	if len(list) != 0 {
		t.Fatalf("failed refresh must return no stale cards, got %+v", list)
	}
}

// TestRefreshWithoutSourceUsesCodedUnset — refresh before any source exists
// reports the "source unset" code, not a generic fetch failure, so the UI can
// open the configure dialog instead of claiming the source is down.
func TestRefreshWithoutSourceUsesCodedUnset(t *testing.T) {
	st := newTestStore(t)
	svc := NewTemplateService(st, NewSettingsService(st))
	if _, err := svc.Refresh(context.Background(), ""); err == nil {
		t.Fatal("refresh without a source must fail")
	} else if got := codedCode(err); got != CodeTemplateSourceUnset {
		t.Fatalf("expected %s, got %s (%v)", CodeTemplateSourceUnset, got, err)
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s timed out", what)
	}
}

func awaitError(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s timed out", what)
		return nil
	}
}

// squadRegistryFiles is a minimal one-template snapshot for source-switch
// tests. The id makes it easy to prove which repo produced the list.
func squadRegistryFiles(id string) map[string]string {
	registry := fmt.Sprintf(`templates:
  - id: %s
    kind: squad-template
    path: squads/%s.yaml
    name: %s
    version: 1.0.0
`, id, id, id)
	return map[string]string{
		"registry.yaml": registry,
		"squads/" + id + ".yaml": fmt.Sprintf(`api_version: workloop/v1
kind: squad-template
metadata:
  id: %s
spec:
  squad:
    name: %s
`, id, id),
	}
}

func hasCaseTag(tags []string, caseID string) bool {
	want := "case:" + caseID
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

// caseTemplateFiles mirrors the shape of the workloop-case registry: three
// entries sharing case:xhs-creator. Specs stay empty — the parser under test
// validates identity/kind/tags, while the apply paths have their own tests.
func caseTemplateFiles() map[string]string {
	const registry = `templates:
  - id: xhs-creator-project
    kind: project-template
    path: cases/xhs-creator/project.yaml
    name: 小红书创作项目（缺陷版）
    description: 指向 workloop-case 仓的图文创作项目
    version: 0.1.0
    tags: [case:xhs-creator, xhs, project]
  - id: xhs-creator-squad
    kind: squad-template
    path: cases/xhs-creator/squad.yaml
    name: 小红书创作小队（缺陷版）
    description: 6 个席位的图文创作小队
    version: 0.1.0
    tags: [case:xhs-creator, xhs, squad]
  - id: xhs-creator-workflow
    kind: workflow-template
    path: cases/xhs-creator/workflow.yaml
    name: 小红书创作 · 缺陷版 v1
    description: 7 个 task + 1 个 end 的单链
    version: 0.1.0
    tags: [case:xhs-creator, xhs, workflow]
`
	return map[string]string{
		"registry.yaml": registry,
		"cases/xhs-creator/project.yaml": `api_version: workloop/v1
kind: project-template
metadata:
  id: xhs-creator-project
spec: {}
`,
		"cases/xhs-creator/squad.yaml": `api_version: workloop/v1
kind: squad-template
metadata:
  id: xhs-creator-squad
spec: {}
`,
		"cases/xhs-creator/workflow.yaml": `api_version: workloop/v1
kind: workflow-template
metadata:
  id: xhs-creator-workflow
spec: {}
`,
	}
}
