package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/gitutil"
	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/store"
	"gopkg.in/yaml.v3"
)

// Template settings keys (app_settings). platform.template_repo is the
// user-overridable source ({git_url, branch}); platform.template_cache holds
// the fetched templates JSON so GET /templates answers from local state even
// when GitCode is unreachable (fetched_at drives staleness).
const (
	templateRepoKey  = "platform.template_repo"
	templateCacheKey = "platform.template_cache"
	// templateAppliedKey keeps the "which entity did this template produce"
	// bookkeeping behind the practice list's “已加入” badge.
	templateAppliedKey = "platform.template_applied"
	// templateDetachedKey records explicit "解除加入" choices. It is needed
	// because the badge also has a legacy fallback (deriveApplied): deleting
	// the positive record alone would let a same-named entity re-add the
	// badge on the very next List.
	templateDetachedKey = "platform.template_detached"
	// DefaultTemplateRepoURL is the practice source seeded on first boot.
	// The workloop-case repo carries both standalone templates and case
	// packages; a user-set platform.template_repo always wins (seeding is
	// skipped once the key exists, and clearing the source is not offered by
	// the UI). The seed only writes the config — the caller decides whether to
	// refresh immediately or let List's lazy fetch do it.
	DefaultTemplateRepoURL    = "https://gitcode.com/Sinkear/workloop-case.git"
	DefaultTemplateRepoBranch = "main"
)

// TemplateRepoConfig is the platform.template_repo value.
type TemplateRepoConfig struct {
	GitURL string `json:"git_url"`
	Branch string `json:"branch"`
}

// TemplateMeta is the common front matter of every template (api_version +
// metadata) and the registry index entry shape.
type TemplateMeta struct {
	APIVersion  string   `yaml:"api_version" json:"api_version"`
	Kind        string   `yaml:"kind"        json:"kind"` // squad-template | project-template
	ID          string   `yaml:"id"          json:"id"`
	Name        string   `yaml:"name"        json:"name"`
	Description string   `yaml:"description" json:"description"`
	Version     string   `yaml:"version"     json:"version"`
	Tags        []string `yaml:"tags"        json:"tags,omitempty"`
	Icon        string   `yaml:"icon"        json:"icon,omitempty"`
}

// TemplateApplication records the entity one template produced. It is what the
// practice card's “已加入” badge reads, so the state survives renames of the
// copy (a name-match fallback covers applies made before the record existed).
type TemplateApplication struct {
	EntityID  string `json:"entity_id"`
	Name      string `json:"name"`
	AppliedAt string `json:"applied_at,omitempty"`
}

// TemplateSummary is the list-item shape (metadata only, no spec).
type TemplateSummary struct {
	TemplateMeta
	Path    string               `json:"path"`
	Applied *TemplateApplication `json:"applied,omitempty"`
}

// TemplateDetail is the get-one shape: metadata + raw YAML + decoded spec.
type TemplateDetail struct {
	TemplateMeta
	Path     string          `json:"path"`
	SpecYAML string          `json:"spec_yaml"`
	Spec     json.RawMessage `json:"spec"` // the inner spec node only (repo/domain/team/…), re-encoded as JSON
}

// templateRegistry is the registry.yaml contract.
type templateRegistry struct {
	Templates []struct {
		ID          string   `yaml:"id"`
		Kind        string   `yaml:"kind"`
		Path        string   `yaml:"path"`
		Name        string   `yaml:"name"`
		Description string   `yaml:"description"`
		Version     string   `yaml:"version"`
		Tags        []string `yaml:"tags"`
	} `yaml:"templates"`
}

// templateCache is the platform.template_cache value (the fetched snapshot).
type templateCache struct {
	FetchedAt string             `json:"fetched_at"`
	Repo      TemplateRepoConfig `json:"repo"`
	Templates []cachedTemplate   `json:"templates"`
	Errors    []string           `json:"errors,omitempty"`
	// SkillFiles are the embedded skill packages (skills/<name>/<file>:
	// content) captured at fetch time — ApplySquad hands them to
	// SkillService.Create without a second GitCode round-trip.
	SkillFiles map[string]string `json:"skill_files,omitempty"`
}

// cachedTemplate is one fetched template file (raw YAML kept for preview).
type cachedTemplate struct {
	TemplateMeta
	Path     string `json:"path"`
	SpecYAML string `json:"spec_yaml"`
}

// TemplateFetchResult reports one refresh.
type TemplateFetchResult struct {
	Fetched   int      `json:"fetched"`
	Errors    []string `json:"errors,omitempty"`
	FetchedAt string   `json:"fetched_at"`
}

// templateIDRe constrains metadata.id — it doubles as a URL path segment.
var templateIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,63}$`)

// Template kinds.
const (
	TemplateKindSquad    = "squad-template"
	TemplateKindProject  = "project-template"
	TemplateKindAgent    = "agent-template"
	TemplateKindWorkflow = "workflow-template"
)

// TemplateService owns the template source lifecycle: fetching the GitCode
// template repository (a shallow clone — the platform already depends on git,
// avoiding a bet on the largely undocumented contents API), validating each
// template's YAML, and caching the snapshot in app_settings.
type TemplateService struct {
	st       *store.Store
	settings *SettingsService
	// refreshMu guards inflight, not the fetch itself. A fetch can take the
	// full refreshTimeout, so holding a lock across it would make List (and
	// every other caller) wait without honoring request cancellation. One
	// in-flight call is shared by all waiters: success and failure both
	// broadcast through refreshCall.done, so a failed startup fetch cannot
	// turn into a serial retry queue.
	refreshMu sync.Mutex
	inflight  *refreshCall
}

// refreshCall is one shared fetch. done is closed after result/err are set;
// waiters read them only after <-done, which provides the happens-before edge.
type refreshCall struct {
	done   chan struct{}
	result *TemplateFetchResult
	err    error
}

func NewTemplateService(st *store.Store, settings *SettingsService) *TemplateService {
	return &TemplateService{st: st, settings: settings}
}

// RepoConfig returns the configured template repo. Empty means no source is
// configured; the practice library then renders its empty state instead of
// attempting a network fetch.
func (s *TemplateService) RepoConfig(ctx context.Context) (TemplateRepoConfig, error) {
	var cfg TemplateRepoConfig
	raw, err := s.settings.Get(ctx, templateRepoKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return TemplateRepoConfig{}, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return TemplateRepoConfig{}, NewValidationError("platform.template_repo is not valid JSON: " + err.Error())
	}
	if strings.TrimSpace(cfg.GitURL) == "" {
		return TemplateRepoConfig{}, NewValidationError("platform.template_repo.git_url is required")
	}
	if strings.TrimSpace(cfg.Branch) == "" {
		cfg.Branch = "main"
	}
	return cfg, nil
}

// SetRepoConfig stores the template repo override (the settings PUT path).
func (s *TemplateService) SetRepoConfig(ctx context.Context, cfg TemplateRepoConfig) error {
	if strings.TrimSpace(cfg.GitURL) == "" {
		return NewFieldRequiredError("git_url")
	}
	if strings.TrimSpace(cfg.Branch) == "" {
		cfg.Branch = "main"
	}
	raw, _ := json.Marshal(cfg)
	return s.settings.Set(ctx, templateRepoKey, string(raw))
}

// SeedDefaultRepo installs the built-in practice source the first time the
// daemon boots. It never overwrites a source the user configured (including
// any value written by an older version), and it is idempotent — the second
// boot finds the key and returns seeded=false.
//
// The caller normally kicks one background Refresh after seeded=true so the
// project / squad / workflow practice sections are populated without waiting
// for a page load. A fetch failure is not fatal: the config stays, the list
// falls back to an empty state, and the next refresh retries.
func (s *TemplateService) SeedDefaultRepo(ctx context.Context) (bool, error) {
	raw, err := s.settings.Get(ctx, templateRepoKey)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(raw) != "" {
		var existing TemplateRepoConfig
		if err := json.Unmarshal([]byte(raw), &existing); err != nil {
			// Corrupt / legacy-shaped config: leave it untouched so
			// RepoConfig reports the validation error and the operator can
			// see which value broke. Silently overwriting would destroy a
			// hand-configured URL.
			return false, nil
		}
		if strings.TrimSpace(existing.GitURL) != "" {
			return false, nil
		}
		// A parsed config with an empty git_url cannot serve a practice
		// list; repair that one with the built-in source.
	}
	cfg := TemplateRepoConfig{GitURL: DefaultTemplateRepoURL, Branch: DefaultTemplateRepoBranch}
	b, err := json.Marshal(cfg)
	if err != nil {
		return false, err
	}
	if err := s.settings.Set(ctx, templateRepoKey, string(b)); err != nil {
		return false, err
	}
	return true, nil
}

// ── applied bookkeeping (“已加入”) ──

// appliedRecordKey namespaces the applied record by template kind + id.
func appliedRecordKey(kind, id string) string { return kind + "/" + id }

func (s *TemplateService) appliedRecords(ctx context.Context) map[string]TemplateApplication {
	out := map[string]TemplateApplication{}
	raw, err := s.settings.Get(ctx, templateAppliedKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]TemplateApplication{}
	}
	return out
}

// detachedRecords is the explicit “not joined” set keyed by kind/id. A
// tombstone here suppresses deriveApplied for templates whose copy still
// exists (the user detached the badge without deleting the entity).
func (s *TemplateService) detachedRecords(ctx context.Context) map[string]string {
	out := map[string]string{}
	raw, err := s.settings.Get(ctx, templateDetachedKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]string{}
	}
	return out
}

func (s *TemplateService) saveAppliedRecords(ctx context.Context, records map[string]TemplateApplication) error {
	raw, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return s.settings.Set(ctx, templateAppliedKey, string(raw))
}

func (s *TemplateService) saveDetachedRecords(ctx context.Context, records map[string]string) error {
	raw, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return s.settings.Set(ctx, templateDetachedKey, string(raw))
}

// MarkApplied records the entity a template produced (squad/agent/domain/
// blueprint) so the practice list can badge it as joined. Best-effort: the
// caller never fails an otherwise successful apply because bookkeeping died.
func (s *TemplateService) MarkApplied(ctx context.Context, kind, templateID, entityID, name string) error {
	kind = normalizeKindFilter(kind)
	templateID = strings.TrimSpace(templateID)
	entityID = strings.TrimSpace(entityID)
	if kind == "" || templateID == "" || entityID == "" {
		return nil
	}
	records := s.appliedRecords(ctx)
	key := appliedRecordKey(kind, templateID)
	records[key] = TemplateApplication{
		EntityID:  entityID,
		Name:      name,
		AppliedAt: now(),
	}
	if err := s.saveAppliedRecords(ctx, records); err != nil {
		return err
	}
	// Re-applying clears an old detach tombstone: the positive record is the
	// user's latest choice.
	detached := s.detachedRecords(ctx)
	if _, ok := detached[key]; ok {
		delete(detached, key)
		return s.saveDetachedRecords(ctx, detached)
	}
	return nil
}

// ClearApplied is the “解除加入” operation: it removes the positive record
// and writes a tombstone so a legacy/derived badge cannot reappear. It never
// deletes the produced entity — the caller may still open that copy.
func (s *TemplateService) ClearApplied(ctx context.Context, kind, templateID string) error {
	kind = normalizeKindFilter(kind)
	templateID = strings.TrimSpace(templateID)
	if kind == "" || templateID == "" {
		return NewFieldRequiredError("kind and id")
	}
	// Validate the template exists in the cached snapshot before writing a
	// tombstone: a typo must not leave permanent bookkeeping behind.
	if _, err := s.LoadRaw(ctx, kind, templateID); err != nil {
		return err
	}
	key := appliedRecordKey(kind, templateID)
	records := s.appliedRecords(ctx)
	if _, ok := records[key]; ok {
		delete(records, key)
		if err := s.saveAppliedRecords(ctx, records); err != nil {
			return err
		}
	}
	detached := s.detachedRecords(ctx)
	detached[key] = now()
	return s.saveDetachedRecords(ctx, detached)
}

// entityTable maps a template kind to the table its copy lives in. Empty =
// the kind has no materialized entity (never a live applied record).
func entityTable(kind string) string {
	switch kind {
	case TemplateKindSquad:
		return "squad"
	case TemplateKindAgent:
		return "agent"
	case TemplateKindProject:
		return "domain"
	case TemplateKindWorkflow:
		return "blueprint"
	default:
		return ""
	}
}

// entitiesExist resolves positive applied records in ONE query per kind.
// Checking per template made GET /templates do an extra round-trip per item.
// An error is returned to the caller so it can keep unverifiable badges
// instead of dropping state on a transient DB failure.
func (s *TemplateService) entitiesExist(ctx context.Context, kind string, ids []string) (map[string]bool, error) {
	exists := map[string]bool{}
	table := entityTable(kind)
	if table == "" || len(ids) == 0 {
		return exists, nil
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return exists, nil
	}
	placeholders, args := inPlaceholders(unique)
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id FROM `+table+` WHERE id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		exists[id] = true
	}
	return exists, rows.Err()
}

// deriveApplied is the fallback for applies that predate platform.
// template_applied: match the entity the default apply would have created.
// A renamed copy only resolves through the record above. The lookup is
// batched per kind (one query instead of one per template).
func (s *TemplateService) deriveApplied(ctx context.Context, c *templateCache, sums []TemplateSummary) map[int]*TemplateApplication {
	out := map[int]*TemplateApplication{}
	squadNames := map[string][]int{}
	agentNames := map[string][]int{}
	projectNames := map[string][]int{}
	workflowIDs := map[string][]int{}
	specByKey := make(map[string]string, len(c.Templates))
	for _, t := range c.Templates {
		specByKey[t.Kind+"/"+t.ID] = t.SpecYAML
	}
	for i, sum := range sums {
		specYAML := specByKey[sum.Kind+"/"+sum.ID]
		switch sum.Kind {
		case TemplateKindSquad:
			var doc struct {
				Spec struct {
					Squad struct {
						Name string `yaml:"name"`
					} `yaml:"squad"`
				} `yaml:"spec"`
			}
			_ = yaml.Unmarshal([]byte(specYAML), &doc)
			name := strings.TrimSpace(doc.Spec.Squad.Name)
			if name == "" {
				name = sum.Name
			}
			squadNames[name] = append(squadNames[name], i)
		case TemplateKindAgent:
			var doc struct {
				Spec struct {
					Agent struct {
						Name string `yaml:"name"`
					} `yaml:"agent"`
				} `yaml:"spec"`
			}
			_ = yaml.Unmarshal([]byte(specYAML), &doc)
			name := strings.TrimSpace(doc.Spec.Agent.Name)
			if name == "" {
				name = sum.Name
			}
			agentNames[name] = append(agentNames[name], i)
		case TemplateKindProject:
			projectNames[sum.Name] = append(projectNames[sum.Name], i)
		case TemplateKindWorkflow:
			workflowIDs[sum.ID] = append(workflowIDs[sum.ID], i)
		}
	}
	s.assignNamedEntities(ctx, "squad", squadNames, out)
	s.assignNamedEntities(ctx, "agent", agentNames, out)
	s.assignNamedEntities(ctx, "domain", projectNames, out)
	if len(workflowIDs) > 0 {
		ids := make([]string, 0, len(workflowIDs))
		for id := range workflowIDs {
			ids = append(ids, id)
		}
		placeholders, args := inPlaceholders(ids)
		rows, err := s.st.DB().QueryContext(ctx,
			`SELECT id,name,created_by_id FROM blueprint WHERE created_by_type='template' AND created_by_id IN (`+placeholders+`)`,
			args...)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id, name, templateID string
				if rows.Scan(&id, &name, &templateID) != nil {
					break
				}
				idxs := workflowIDs[templateID]
				for _, i := range idxs {
					if out[i] == nil {
						out[i] = &TemplateApplication{EntityID: id, Name: name}
					}
				}
			}
		}
	}
	return out
}

// assignNamedEntities fills the derived badge for squad/agent/project copies
// by matching the default-apply name, one query for all candidate names.
func (s *TemplateService) assignNamedEntities(ctx context.Context, table string, names map[string][]int, out map[int]*TemplateApplication) {
	if len(names) == 0 {
		return
	}
	candidates := make([]string, 0, len(names))
	for name := range names {
		candidates = append(candidates, name)
	}
	placeholders, args := inPlaceholders(candidates)
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,name FROM `+table+` WHERE name IN (`+placeholders+`)`, args...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) != nil {
			return
		}
		for _, i := range names[name] {
			out[i] = &TemplateApplication{EntityID: id, Name: name}
		}
	}
}

// Refresh re-fetches the template repository: shallow-clone to a temp dir,
// parse registry.yaml, load every listed template file, validate, and store
// the snapshot in app_settings. On fetch failure the error is returned AND
// the previous cache is kept (the list endpoint degrades gracefully).
func (s *TemplateService) Refresh(ctx context.Context, token string) (*TemplateFetchResult, error) {
	return s.startRefresh(ctx, token)
}

// startRefresh joins an in-flight fetch when one exists; otherwise it becomes
// the leader. Every waiter receives the leader's result AND error, rather than
// retrying the clone itself after a failure. Waiting honors ctx cancellation
// so a browser request can give up instead of sitting on a dead host.
func (s *TemplateService) startRefresh(ctx context.Context, token string) (*TemplateFetchResult, error) {
	s.refreshMu.Lock()
	if call := s.inflight; call != nil {
		s.refreshMu.Unlock()
		return s.waitRefresh(ctx, call)
	}
	call := &refreshCall{done: make(chan struct{})}
	s.inflight = call
	s.refreshMu.Unlock()

	res, err := s.refresh(ctx, token)

	s.refreshMu.Lock()
	call.result, call.err = res, err
	s.inflight = nil
	close(call.done)
	s.refreshMu.Unlock()
	return res, err
}

// waitRefresh waits for a shared fetch, but never longer than the caller's
// context allows. The leader's error is surfaced as-is; a waiter never starts
// a second clone to retry a failure the leader already reported.
func (s *TemplateService) waitRefresh(ctx context.Context, call *refreshCall) (*TemplateFetchResult, error) {
	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// refresh performs the fetch with no service lock held. The caller owns the
// shared refreshCall lifecycle.
func (s *TemplateService) refresh(ctx context.Context, token string) (*TemplateFetchResult, error) {
	cfg, err := s.RepoConfig(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.GitURL) == "" {
		return nil, NewCodedError(CodeTemplateSourceUnset, "实践源尚未配置——先配置实践源再刷新")
	}
	// Bound the clone independently of the request ctx — a dead GitCode host
	// must not wedge the caller. refreshTimeout was previously declared but
	// never applied, so a hanging clone blocked until the HTTP client timed
	// out (and List's auto-refresh path inherits the same gate).
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	files, err := fetchTemplateFiles(ctx, cfg, token)
	if err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateFetchFailed,
			fmt.Sprintf("拉取模板仓库失败：%v", err),
			map[string]any{"repo": gitutil.SanitizeURL(cfg.GitURL)})
	}
	cache, ferr := parseTemplateFiles(files)
	if ferr != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, ferr.Error(), nil)
	}
	cache.FetchedAt = now()
	cache.Repo = cfg
	// Keep embedded skill packages on the snapshot (skills/<name>/<file>).
	// SkillFiles is nil unless initialized — assigning into a nil map panics.
	if cache.SkillFiles == nil {
		cache.SkillFiles = map[string]string{}
	}
	for path, content := range files {
		if strings.HasPrefix(path, "skills/") {
			cache.SkillFiles[path] = content
		}
	}
	raw, _ := json.Marshal(cache)
	if err := s.settings.Set(ctx, templateCacheKey, string(raw)); err != nil {
		return nil, fmt.Errorf("store template cache: %w", err)
	}
	logging.Infof("templates: refreshed from %s — %d template(s), %d error(s)",
		gitutil.SanitizeURL(cfg.GitURL), len(cache.Templates), len(cache.Errors))
	return &TemplateFetchResult{Fetched: len(cache.Templates), Errors: cache.Errors, FetchedAt: cache.FetchedAt}, nil
}

// fetchTemplateFiles is a var so tests can stub the git clone without network.
var fetchTemplateFiles = fetchTemplateFilesFromGit

// fetchTemplateFilesFromGit shallow-clones the repo and returns {relative path: content}
// for registry.yaml and every template/skill file it references. A token,
// when given, is embedded via gitCloneURL and never logged.
func fetchTemplateFilesFromGit(ctx context.Context, cfg TemplateRepoConfig, token string) (map[string]string, error) {
	dir, err := os.MkdirTemp("", "workloop-templates-*")
	if err != nil {
		return nil, fmt.Errorf("mkdir temp: %w", err)
	}
	defer os.RemoveAll(dir)
	url := gitutil.CloneURL(cfg.GitURL, token)
	args := []string{"clone", "--depth", "1"}
	if cfg.Branch != "" {
		args = append(args, "--branch", cfg.Branch, "--single-branch")
	}
	args = append(args, url, dir)
	cmd := exec.CommandContext(ctx, "git", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git clone: %v: %s", err, strings.TrimSpace(gitutil.SanitizeURL(strings.TrimSpace(string(out)))))
	}
	files := map[string]string{}
	read := func(rel string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	regRaw, err := read("registry.yaml")
	if err != nil {
		return nil, fmt.Errorf("registry.yaml missing at repo root: %w", err)
	}
	files["registry.yaml"] = regRaw
	var reg templateRegistry
	if err := yaml.Unmarshal([]byte(regRaw), &reg); err != nil {
		return nil, fmt.Errorf("parse registry.yaml: %w", err)
	}
	if len(reg.Templates) == 0 {
		return nil, fmt.Errorf("registry.yaml lists no templates")
	}
	for _, entry := range reg.Templates {
		content, err := read(entry.Path)
		if err != nil {
			return nil, fmt.Errorf("registry entry %q: read %s: %w", entry.ID, entry.Path, err)
		}
		files[entry.Path] = content
	}
	// skills/ embedded packages: every file under skills/ travels with the
	// snapshot so ApplySquad can hand whole directories to SkillService.
	skillsRoot := filepath.Join(dir, "skills")
	if entries, err := os.ReadDir(skillsRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			_ = filepath.WalkDir(filepath.Join(skillsRoot, e.Name()), func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil // ignore (best effort — a broken skill dir fails at apply time)
				}
				rel, rerr := filepath.Rel(dir, p)
				if rerr != nil {
					return nil
				}
				if c, rerr := os.ReadFile(p); rerr == nil {
					files[rel] = string(c)
				}
				return nil
			})
		}
	}
	return files, nil
}

// parseTemplateFiles validates the fetched files into a cache snapshot.
// Every registry entry must parse and carry a consistent api_version/kind/id;
// a bad template is reported in Errors and skipped (the rest stay usable).
func parseTemplateFiles(files map[string]string) (*templateCache, error) {
	var reg templateRegistry
	if err := yaml.Unmarshal([]byte(files["registry.yaml"]), &reg); err != nil {
		return nil, fmt.Errorf("parse registry.yaml: %w", err)
	}
	cache := &templateCache{SkillFiles: map[string]string{}}
	for _, entry := range reg.Templates {
		content := files[entry.Path]
		var meta TemplateMeta
		if err := yaml.Unmarshal([]byte(content), &meta); err != nil {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: parse metadata: %v", entry.Path, err))
			continue
		}
		// "not: a template" parses as an empty TemplateMeta — a template file
		// must at least carry api_version + kind to be considered one.
		if meta.APIVersion == "" && meta.Kind == "" && meta.ID == "" {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: not a template file (missing api_version/kind)", entry.Path))
			continue
		}
		if !templateIDRe.MatchString(entry.ID) {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: registry id %q is not kebab-case", entry.Path, entry.ID))
			continue
		}
		switch {
		case meta.APIVersion == "":
			meta.APIVersion = "workloop/v1"
		case meta.APIVersion != "workloop/v1":
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: unsupported api_version %q", entry.Path, meta.APIVersion))
			continue
		}
		// Registry is authoritative for identity; the file must not disagree.
		if meta.Kind == "" {
			meta.Kind = entry.Kind
		}
		if meta.Kind != entry.Kind {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: kind %q disagrees with registry %q", entry.Path, meta.Kind, entry.Kind))
			continue
		}
		if meta.ID == "" {
			meta.ID = entry.ID
		}
		if meta.ID != entry.ID {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: id %q disagrees with registry %q", entry.Path, meta.ID, entry.ID))
			continue
		}
		if meta.Name == "" {
			meta.Name = entry.Name
		}
		if meta.Description == "" {
			meta.Description = entry.Description
		}
		if meta.Version == "" {
			meta.Version = entry.Version
		}
		if len(meta.Tags) == 0 {
			meta.Tags = entry.Tags
		}
		if meta.Kind != TemplateKindSquad && meta.Kind != TemplateKindProject && meta.Kind != TemplateKindAgent && meta.Kind != TemplateKindWorkflow {
			cache.Errors = append(cache.Errors, fmt.Sprintf("template %s: kind must be squad-template, project-template, agent-template or workflow-template, got %q", entry.Path, meta.Kind))
			continue
		}
		cache.Templates = append(cache.Templates, cachedTemplate{TemplateMeta: meta, Path: entry.Path, SpecYAML: content})
	}
	return cache, nil
}

// cached reads the snapshot from app_settings; not-found maps to a coded
// error (never fetched, or wiped).
func (s *TemplateService) cached(ctx context.Context) (*templateCache, error) {
	raw, err := s.settings.Get(ctx, templateCacheKey)
	if err != nil || raw == "" {
		return nil, NewCodedError(CodeTemplateFetchFailed, "模板尚未拉取——请先刷新模板列表")
	}
	var c templateCache
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("corrupt template cache: %w", err)
	}
	return &c, nil
}

// cacheSourceMatches reports whether the snapshot came from the currently
// configured source. A source switch must never keep serving cards (or apply
// IDs) from the previous repository.
func cacheSourceMatches(c *templateCache, cfg TemplateRepoConfig) bool {
	return strings.TrimSpace(c.Repo.GitURL) == strings.TrimSpace(cfg.GitURL) &&
		strings.TrimSpace(c.Repo.Branch) == strings.TrimSpace(cfg.Branch)
}

// List returns the cached templates' metadata (optionally filtered by kind:
// "squad" | "project" | "workflow" | full kind | "" = all). A missing cache or
// a cache from another configured source triggers one shared fetch; all
// concurrent callers ride that fetch and receive its error instead of each
// re-cloning the repo.
func (s *TemplateService) List(ctx context.Context, kind string) ([]TemplateSummary, error) {
	cfg, cerr := s.RepoConfig(ctx)
	if cerr != nil {
		return nil, cerr
	}
	if strings.TrimSpace(cfg.GitURL) == "" {
		// No source configured: the practice library is a valid empty state,
		// never a 400 from an unreachable GitCode repo.
		return []TemplateSummary{}, nil
	}
	c, cacheErr := s.cached(ctx)
	if cacheErr == nil && !cacheSourceMatches(c, cfg) {
		cacheErr = NewCodedError(CodeTemplateFetchFailed,
			"实践源已变更——缓存来自另一个仓库，正在重新拉取")
	}
	if cacheErr != nil {
		if _, rerr := s.startRefresh(ctx, ""); rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, rerr
		}
		c, cacheErr = s.cached(ctx)
		if cacheErr != nil {
			return nil, cacheErr
		}
		if !cacheSourceMatches(c, cfg) {
			return nil, NewCodedError(CodeTemplateFetchFailed,
				"刷新后的缓存仍来自另一个实践源，请检查实践源配置")
		}
	}
	filter := normalizeKindFilter(kind)
	out := []TemplateSummary{}
	for _, t := range c.Templates {
		if filter != "" && t.Kind != filter {
			continue
		}
		out = append(out, TemplateSummary{TemplateMeta: t.TemplateMeta, Path: t.Path})
	}
	records := s.appliedRecords(ctx)
	detached := s.detachedRecords(ctx)
	idsByKind := map[string][]string{}
	for i := range out {
		if a, ok := records[appliedRecordKey(out[i].Kind, out[i].ID)]; ok {
			idsByKind[out[i].Kind] = append(idsByKind[out[i].Kind], a.EntityID)
		}
	}
	existing := map[string]map[string]bool{}
	verifyFailed := map[string]bool{}
	for kind, ids := range idsByKind {
		found, err := s.entitiesExist(ctx, kind, ids)
		if err != nil {
			// Transient DB error: keep the recorded badges for this kind
			// rather than dropping state we cannot verify.
			verifyFailed[kind] = true
			continue
		}
		existing[kind] = found
	}
	cleaned := false
	deriveSums := make([]TemplateSummary, 0, len(out))
	deriveIdx := make([]int, 0, len(out))
	for i := range out {
		key := appliedRecordKey(out[i].Kind, out[i].ID)
		if a, ok := records[key]; ok {
			if verifyFailed[out[i].Kind] {
				out[i].Applied = &a
				continue
			}
			if !existing[out[i].Kind][a.EntityID] {
				// The copy was deleted; the record is stale. Drop it and let
				// the detached/derive branches decide afresh.
				delete(records, key)
				cleaned = true
			} else {
				out[i].Applied = &a
				continue
			}
		}
		if _, ok := detached[key]; ok {
			continue // explicit 解除加入 suppresses the legacy derive fallback
		}
		deriveIdx = append(deriveIdx, i)
		deriveSums = append(deriveSums, out[i])
	}
	derived := s.deriveApplied(ctx, c, deriveSums)
	for j, i := range deriveIdx {
		out[i].Applied = derived[j]
	}
	if cleaned {
		// Best-effort: a failed cleanup must not fail the list request; the
		// stale record is simply retried on the next call.
		_ = s.saveAppliedRecords(ctx, records)
	}
	return out, nil
}

// Get returns one cached template in full (raw YAML + JSON spec).
func (s *TemplateService) Get(ctx context.Context, kind, id string) (*TemplateDetail, error) {
	c, err := s.cached(ctx)
	if err != nil {
		return nil, err
	}
	filter := normalizeKindFilter(kind)
	for _, t := range c.Templates {
		if t.ID != id || (filter != "" && t.Kind != filter) {
			continue
		}
		specJSON, err := templateSpecJSON(t.SpecYAML)
		if err != nil {
			return nil, NewCodedErrorDetail(CodeTemplateInvalid,
				fmt.Sprintf("模板 %s 的 spec 无法解析：%v", id, err), nil)
		}
		return &TemplateDetail{TemplateMeta: t.TemplateMeta, Path: t.Path, SpecYAML: t.SpecYAML, Spec: specJSON}, nil
	}
	return nil, NewCodedErrorDetail(CodeTemplateNotFound,
		fmt.Sprintf("模板 %q 不存在（kind=%s）——刷新模板列表后重试", id, kind),
		map[string]any{"id": id, "kind": kind})
}

// LoadRaw returns one cached template's raw YAML (the apply path's input).
func (s *TemplateService) LoadRaw(ctx context.Context, kind, id string) (string, error) {
	c, err := s.cached(ctx)
	if err != nil {
		return "", err
	}
	filter := normalizeKindFilter(kind)
	for _, t := range c.Templates {
		if t.ID == id && (filter == "" || t.Kind == filter) {
			return t.SpecYAML, nil
		}
	}
	return "", NewCodedErrorDetail(CodeTemplateNotFound,
		fmt.Sprintf("模板 %q 不存在（kind=%s）", id, kind), map[string]any{"id": id, "kind": kind})
}

// SkillPackage returns the file map of an embedded skill package (skills/<name>/…)
// from the cached snapshot. ApplySquad uses it to hand whole packages to
// SkillService. ok=false when the package does not exist in the snapshot.
func (s *TemplateService) SkillPackage(ctx context.Context, name string) (map[string]string, bool, error) {
	c, err := s.cached(ctx)
	if err != nil {
		return nil, false, err
	}
	prefix := "skills/" + name + "/"
	files := map[string]string{}
	for path, content := range c.SkillFiles {
		if after, ok := strings.CutPrefix(path, prefix); ok && after != "" && after != "package.zip" {
			files[after] = content
		}
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	return files, true, nil
}

// templateSpecJSON extracts the inner spec node of a template YAML document
// and re-encodes it as JSON so the frontend can consume it directly —
// TemplateDetail.Spec is the spec section only (repo/domain/team/goals/
// schedules), never the whole document (metadata siblings would force the
// frontend into spec.spec paths and broke repo_token detection).
func templateSpecJSON(doc string) (json.RawMessage, error) {
	var v any
	dec := yaml.NewDecoder(strings.NewReader(doc))
	dec.KnownFields(false)
	if err := dec.Decode(&v); err != nil {
		if errors.Is(err, io.EOF) {
			return json.RawMessage("null"), nil // empty document = no spec section
		}
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return json.RawMessage("null"), nil
	}
	spec := m["spec"]
	if spec == nil {
		return json.RawMessage("null"), nil
	}
	out, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

// normalizeKindFilter maps the query filter ("squad" | "project" | "agent" |
// full kind) to a full kind; "" = unfiltered.
func normalizeKindFilter(kind string) string {
	switch strings.TrimSpace(kind) {
	case "squad":
		return TemplateKindSquad
	case "project":
		return TemplateKindProject
	case "agent":
		return TemplateKindAgent
	case "workflow":
		return TemplateKindWorkflow
	case TemplateKindSquad, TemplateKindProject, TemplateKindAgent, TemplateKindWorkflow:
		return strings.TrimSpace(kind)
	default:
		return ""
	}
}

// refreshTimeout bounds one clone — a dead host must not wedge the request.
const refreshTimeout = 2 * time.Minute

// ---------------------------------------------------------------------------
// Practice package import
//
// A practice package is a self-contained JSON document. Unlike the GitCode
// template library it needs no configured source: the user supplies the JSON
// and import creates private copies of every entity, so a package can never
// overwrite existing work. Project, squad and workflow packages are supported.
// ---------------------------------------------------------------------------

var practiceCapabilityRe = regexp.MustCompile(`^[a-z0-9_.-]+$`)

const (
	practiceAPIVersion   = "workloop/v1"
	practiceKindSquad    = "squad"
	practiceKindProject  = "project"
	practiceKindWorkflow = "workflow"
)

// PracticeImportRequest is the body of POST /templates/import/preview and
// POST /templates/import. Package is the raw practice-package JSON; the other
// fields are the user's choices made in the import wizard.
type PracticeImportRequest struct {
	Package        json.RawMessage `json:"package"`
	Name           string          `json:"name"`
	SquadID        string          `json:"squad_id"`
	GitURL         string          `json:"git_url"`
	GitCredentials string          `json:"git_credentials"`
	ProjectType    string          `json:"project_type"`
}

// PracticeImportAgent describes one agent the import will create.
type PracticeImportAgent struct {
	Name      string `json:"name"`
	FinalName string `json:"final_name"`
	Renamed   bool   `json:"renamed,omitempty"`
}

// PracticeImportPreview is the non-mutating result of planning an import.
type PracticeImportPreview struct {
	Kind              string                `json:"kind"`
	PackageID         string                `json:"package_id,omitempty"`
	Name              string                `json:"name"`
	OriginalName      string                `json:"original_name,omitempty"`
	Description       string                `json:"description,omitempty"`
	Version           string                `json:"version,omitempty"`
	Source            string                `json:"source"`
	SourceLabel       string                `json:"source_label"`
	SourceNote        string                `json:"source_note,omitempty"`
	ProjectType       string                `json:"project_type,omitempty"`
	GitURL            string                `json:"git_url,omitempty"`
	NeedsGitURL       bool                  `json:"needs_git_url,omitempty"`
	OwnerSquad        string                `json:"owner_squad,omitempty"`
	OwnerSquadID      string                `json:"owner_squad_id,omitempty"`
	NeedsSquad        bool                  `json:"needs_squad,omitempty"`
	Agents            []PracticeImportAgent `json:"agents,omitempty"`
	TeamSquad         string                `json:"team_squad,omitempty"`
	Goals             []string              `json:"goals,omitempty"`
	Schedules         []string              `json:"schedules,omitempty"`
	WorkflowNodeCount int                   `json:"workflow_node_count,omitempty"`
	NameSuffix        bool                  `json:"name_suffix,omitempty"`
	Warnings          []string              `json:"warnings,omitempty"`
}

// PracticeImportRef points at one created entity. URL is a UI-relative link.
type PracticeImportRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// PracticeImportResult is returned by POST /templates/import. It is built from
// what actually happened — Items records per-entity failures, never fake ones.
type PracticeImportResult struct {
	Preview   PracticeImportPreview `json:"preview"`
	Project   *PracticeImportRef    `json:"project,omitempty"`
	Squad     *PracticeImportRef    `json:"squad,omitempty"`
	Workflow  *PracticeImportRef    `json:"workflow,omitempty"`
	Agents    []PracticeImportRef   `json:"agents,omitempty"`
	Goals     []PracticeImportRef   `json:"goals,omitempty"`
	Schedules []PracticeImportRef   `json:"schedules,omitempty"`
	Items     []ApplyItem           `json:"items,omitempty"`
	Warnings  []string              `json:"warnings,omitempty"`
}

// PracticeImportService validates practice packages and imports copies of
// their contents. It reuses TemplateApplyService (same package) so agent,
// squad, domain, goal and schedule creation stay in one place.
type PracticeImportService struct {
	apply      *TemplateApplyService
	blueprints *BlueprintService
}

// NewPracticeImportService builds an import service. blueprints may be nil:
// only workflow packages then report that workflow import is unavailable.
func NewPracticeImportService(apply *TemplateApplyService, blueprints *BlueprintService) *PracticeImportService {
	return &PracticeImportService{apply: apply, blueprints: blueprints}
}

// Preview validates a package and reports exactly what an import would create,
// without writing anything.
func (s *PracticeImportService) Preview(ctx context.Context, req PracticeImportRequest) (*PracticeImportPreview, error) {
	plan, err := s.plan(ctx, req)
	if err != nil {
		return nil, err
	}
	return &plan.preview, nil
}

type practicePackage struct {
	APIVersion string           `json:"api_version"`
	Kind       string           `json:"kind"`
	Metadata   practiceMetadata `json:"metadata"`
	Source     string           `json:"source"`
	Spec       json.RawMessage  `json:"spec"`
}

type practiceMetadata struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	Tags        []string `json:"tags"`
}

type practiceWorkflowSpec struct {
	Squad string    `json:"squad"`
	Graph SpecGraph `json:"graph"`
}

// practicePlan carries everything preview showed and import needs, so both
// paths agree on final names and validation.
type practicePlan struct {
	preview             PracticeImportPreview
	squadSpec           *squadSpec
	projectSpec         *projectSpec
	workflowSpec        *practiceWorkflowSpec
	workflowContent     string
	workflowName        string
	workflowDescription string
	projectType         string
	gitURL              string
	branch              string
	projectName         string
	teamSquadName       string
	teamSquadOriginal   string
	owner               *Squad
	renameMap           map[string]string
}

func (s *PracticeImportService) plan(ctx context.Context, req PracticeImportRequest) (*practicePlan, error) {
	if s.apply == nil {
		return nil, errors.New("实践库导入服务未配置")
	}
	if len(bytes.TrimSpace(req.Package)) == 0 || string(bytes.TrimSpace(req.Package)) == "null" {
		return nil, NewFieldRequiredError("package")
	}
	var pkg practicePackage
	if err := decodeStrictJSON(req.Package, &pkg); err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包不是合法的 JSON："+err.Error(), map[string]any{"reason": "json"})
	}
	kind, err := practicePackageKind(pkg.Kind)
	if err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, err.Error(), map[string]any{"reason": "kind"})
	}
	if strings.TrimSpace(pkg.Metadata.Name) == "" {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包缺少 metadata.name", map[string]any{"reason": "metadata"})
	}
	if v := strings.TrimSpace(pkg.APIVersion); v != "" && v != practiceAPIVersion {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, fmt.Sprintf("不支持的 api_version %q：当前只支持 %q", pkg.APIVersion, practiceAPIVersion), map[string]any{"reason": "api_version"})
	}

	source, sourceWarnings, sourceNote := practiceSourceInfo(pkg.Source)
	plan := &practicePlan{
		renameMap: map[string]string{},
	}
	plan.preview = PracticeImportPreview{
		Kind:        kind,
		PackageID:   strings.TrimSpace(pkg.Metadata.ID),
		Description: strings.TrimSpace(pkg.Metadata.Description),
		Version:     strings.TrimSpace(pkg.Metadata.Version),
		Source:      source,
		SourceLabel: practiceSourceLabel(source),
		SourceNote:  sourceNote,
		Warnings:    append([]string{}, sourceWarnings...),
	}

	switch kind {
	case practiceKindSquad:
		spec, err := s.parseSquadSpec(pkg)
		if err != nil {
			return nil, err
		}
		if err := validatePracticeSquad(spec); err != nil {
			return nil, err
		}
		if strings.TrimSpace(spec.Strategy) == conflictUpsert {
			plan.preview.Warnings = append(plan.preview.Warnings, "实践包声明了“存在则更新”；导入永远创建新副本，包内的 strategy 设置不生效。")
		}
		baseName := strings.TrimSpace(req.Name)
		if baseName == "" {
			baseName = strings.TrimSpace(spec.Squad.Name)
		}
		finalName, suffixed, err := copyName(baseName, func(name string) (bool, error) {
			return s.squadNameTaken(ctx, name)
		})
		if err != nil {
			return nil, err
		}
		if suffixed {
			plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名小队「%s」，将创建为「%s」。", baseName, finalName))
		}
		agents, rename, err := s.planAgents(ctx, spec.Agents)
		if err != nil {
			return nil, err
		}
		for original, final := range rename {
			if original != final {
				plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名 Agent「%s」，将创建为「%s」。", original, final))
			}
		}
		if taken, err := s.domainNameTaken(ctx, finalName); err != nil {
			return nil, err
		} else if taken {
			plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名项目「%s」，小队会复用它作为默认工作区，不会修改该项目。", finalName))
		}
		plan.renameMap = rename
		plan.squadSpec = spec
		plan.preview.Name = finalName
		plan.preview.OriginalName = baseName
		plan.preview.NameSuffix = suffixed
		plan.preview.Agents = agents
		if plan.preview.Description == "" {
			plan.preview.Description = strings.TrimSpace(spec.Squad.Description)
		}
		return plan, nil

	case practiceKindProject:
		spec, err := s.parseProjectSpec(pkg)
		if err != nil {
			return nil, err
		}
		if err := validatePracticeProject(spec); err != nil {
			return nil, err
		}
		if spec.Team != nil && strings.TrimSpace(spec.Team.Strategy) == conflictUpsert {
			plan.preview.Warnings = append(plan.preview.Warnings, "实践包声明了“存在则更新”；导入永远创建新副本，包内的 strategy 设置不生效。")
		}
		projectType, gitURL, branch, needsGitURL, err := resolvePracticeProjectTarget(spec, req)
		if err != nil {
			return nil, err
		}
		baseName := strings.TrimSpace(req.Name)
		if baseName == "" {
			baseName = strings.TrimSpace(pkg.Metadata.Name)
		}
		finalName, suffixed, err := copyName(baseName, func(name string) (bool, error) {
			return s.domainNameTaken(ctx, name)
		})
		if err != nil {
			return nil, err
		}
		if suffixed {
			plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名项目「%s」，将创建为「%s」。", baseName, finalName))
		}
		plan.projectType = projectType
		plan.gitURL = gitURL
		plan.branch = branch
		plan.projectName = finalName
		plan.projectSpec = spec
		plan.preview.Name = finalName
		plan.preview.OriginalName = baseName
		plan.preview.NameSuffix = suffixed
		plan.preview.ProjectType = projectType
		plan.preview.GitURL = gitURL
		plan.preview.NeedsGitURL = needsGitURL
		if needsGitURL {
			plan.preview.Warnings = append(plan.preview.Warnings, "这是一个仓库项目，需要填写 Git 仓库地址后才能导入；未填写不会创建任何内容。")
		}
		if spec.Team != nil {
			if err := validatePracticeSquad(spec.Team); err != nil {
				return nil, err
			}
			agents, rename, err := s.planAgents(ctx, spec.Team.Agents)
			if err != nil {
				return nil, err
			}
			for original, final := range rename {
				if original != final {
					plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名 Agent「%s」，将创建为「%s」。", original, final))
				}
			}
			teamBase := strings.TrimSpace(spec.Team.Squad.Name)
			teamFinal, teamSuffixed, err := copyName(teamBase, func(name string) (bool, error) {
				return s.squadNameTaken(ctx, name)
			})
			if err != nil {
				return nil, err
			}
			if teamSuffixed {
				plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("已有同名小队「%s」，将创建为「%s」。", teamBase, teamFinal))
			}
			plan.renameMap = rename
			plan.teamSquadName = teamFinal
			plan.teamSquadOriginal = teamBase
			plan.preview.Agents = agents
			plan.preview.TeamSquad = teamFinal
		}
		for _, g := range spec.Goals {
			title := strings.TrimSpace(g.Title)
			if title == "" {
				title = "（未命名目标）"
			}
			plan.preview.Goals = append(plan.preview.Goals, title)
		}
		for _, sc := range spec.Schedules {
			name := strings.TrimSpace(sc.Name)
			if name == "" {
				name = "（未命名定时任务）"
			}
			plan.preview.Schedules = append(plan.preview.Schedules, name)
		}
		return plan, nil

	case practiceKindWorkflow:
		spec, err := s.parseWorkflowSpec(pkg)
		if err != nil {
			return nil, err
		}
		owner, err := s.resolveOwnerSquad(ctx, req.SquadID, spec.Squad)
		if err != nil {
			return nil, err
		}
		baseName := strings.TrimSpace(req.Name)
		if baseName == "" {
			baseName = strings.TrimSpace(spec.Graph.Name)
		}
		if baseName == "" {
			baseName = strings.TrimSpace(pkg.Metadata.Name)
		}
		finalName := baseName
		suffixed := false
		if owner != nil {
			finalName, suffixed, err = copyName(baseName, func(name string) (bool, error) {
				return s.workflowNameTaken(ctx, owner.ID, name)
			})
			if err != nil {
				return nil, err
			}
			if suffixed {
				plan.preview.Warnings = append(plan.preview.Warnings, fmt.Sprintf("同名小队下已有工作流「%s」，将创建为「%s」。", baseName, finalName))
			}
		}
		content, err := s.prepareWorkflowGraph(ctx, spec.Graph, owner, finalName)
		if err != nil {
			return nil, err
		}
		plan.workflowSpec = spec
		plan.workflowContent = content
		plan.workflowName = finalName
		plan.workflowDescription = strings.TrimSpace(spec.Graph.Description)
		if plan.workflowDescription == "" {
			plan.workflowDescription = plan.preview.Description
		}
		plan.owner = owner
		plan.preview.Name = finalName
		plan.preview.OriginalName = baseName
		plan.preview.NameSuffix = suffixed
		plan.preview.WorkflowNodeCount = len(spec.Graph.Nodes)
		if owner != nil {
			plan.preview.OwnerSquad = owner.Name
			plan.preview.OwnerSquadID = owner.ID
		} else {
			plan.preview.NeedsSquad = true
			plan.preview.Warnings = append(plan.preview.Warnings, "工作流必须归属一支小队：请选择归属小队后再导入。")
		}
		if plan.preview.Description == "" {
			plan.preview.Description = plan.workflowDescription
		}
		return plan, nil
	}
	return nil, NewCodedErrorDetail(CodeTemplateInvalid, "不支持的实践包类型", map[string]any{"reason": "kind"})
}

// decodeStrictJSON rejects unknown fields and trailing garbage, so a typo in a
// package cannot be silently ignored.
func decodeStrictJSON(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("JSON 结尾存在多余内容")
		}
		return err
	}
	return nil
}

func practicePackageKind(kind string) (string, error) {
	switch strings.TrimSpace(strings.ToLower(kind)) {
	case practiceKindSquad, "squad-template", "team", "team-template":
		return practiceKindSquad, nil
	case practiceKindProject, "project-template":
		return practiceKindProject, nil
	case practiceKindWorkflow, "workflow-template", "blueprint", "blueprint-template":
		return practiceKindWorkflow, nil
	}
	return "", fmt.Errorf("不支持的实践包类型 %q：当前支持 squad、project、workflow", kind)
}

func practiceSourceInfo(source string) (string, []string, string) {
	s := strings.TrimSpace(strings.ToLower(source))
	switch s {
	case "", "official", "community", "unverified":
	default:
		return "unverified", []string{fmt.Sprintf("忽略了无法识别的来源标记「%s」。", source)},
			"包内来源声明不采信：本地导入一律视为未验证。"
	}
	if s == "" || s == "unverified" {
		return "unverified", nil, "本地导入的实践包一律视为未验证；请检查其中的指令与脚本后再使用。"
	}
	return "unverified", []string{fmt.Sprintf("包内声称来源为「%s」，但本地导入不采信来源声明，一律标为未验证，请自行检查内容。", practiceSourceLabel(s))},
		"包内来源声明不采信：本地导入一律视为未验证。"
}

func practiceSourceLabel(source string) string {
	switch source {
	case "official":
		return "官方验证"
	case "community":
		return "社区分享"
	default:
		return "未验证"
	}
}

func (s *PracticeImportService) parseSquadSpec(pkg practicePackage) (*squadSpec, error) {
	doc, err := practiceTemplateDoc("squad-template", pkg)
	if err != nil {
		return nil, err
	}
	_, parsed, err := parseTemplate(doc)
	if err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包内容有误："+err.Error(), map[string]any{"reason": "spec"})
	}
	spec, ok := parsed.(*squadSpec)
	if !ok {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包内容不是一个小队包", map[string]any{"reason": "spec"})
	}
	return spec, nil
}

func (s *PracticeImportService) parseProjectSpec(pkg practicePackage) (*projectSpec, error) {
	doc, err := practiceTemplateDoc("project-template", pkg)
	if err != nil {
		return nil, err
	}
	_, parsed, err := parseTemplate(doc)
	if err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包内容有误："+err.Error(), map[string]any{"reason": "spec"})
	}
	spec, ok := parsed.(*projectSpec)
	if !ok {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包内容不是一个项目包", map[string]any{"reason": "spec"})
	}
	return spec, nil
}

func (s *PracticeImportService) parseWorkflowSpec(pkg practicePackage) (*practiceWorkflowSpec, error) {
	if len(bytes.TrimSpace(pkg.Spec)) == 0 || string(bytes.TrimSpace(pkg.Spec)) == "null" {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "实践包缺少 spec 内容", map[string]any{"reason": "spec"})
	}
	var spec practiceWorkflowSpec
	if err := decodeStrictJSON(pkg.Spec, &spec); err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "工作流实践包内容有误："+err.Error(), map[string]any{"reason": "spec"})
	}
	return &spec, nil
}

// practiceTemplateDoc wraps the package's generic spec in the YAML template
// shape parseTemplate already validates strictly. The synthetic id is never
// persisted — it only satisfies the template parser.
func practiceTemplateDoc(kindFull string, pkg practicePackage) (string, error) {
	if len(bytes.TrimSpace(pkg.Spec)) == 0 || string(bytes.TrimSpace(pkg.Spec)) == "null" {
		return "", NewCodedErrorDetail(CodeTemplateInvalid, "实践包缺少 spec 内容", map[string]any{"reason": "spec"})
	}
	var spec any
	if err := json.Unmarshal(pkg.Spec, &spec); err != nil {
		return "", NewCodedErrorDetail(CodeTemplateInvalid, "实践包 spec 不是合法的 JSON："+err.Error(), map[string]any{"reason": "spec"})
	}
	meta := map[string]any{"id": "practice-package", "name": pkg.Metadata.Name}
	if id := templateSlug(pkg.Metadata.Name); id != "" {
		meta["id"] = id
	}
	if pkg.Metadata.Description != "" {
		meta["description"] = pkg.Metadata.Description
	}
	if pkg.Metadata.Version != "" {
		meta["version"] = pkg.Metadata.Version
	}
	doc := map[string]any{
		"api_version": practiceAPIVersion,
		"kind":        kindFull,
		"metadata":    meta,
		"spec":        spec,
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", NewCodedErrorDetail(CodeTemplateInvalid, "实践包内容无法序列化："+err.Error(), map[string]any{"reason": "spec"})
	}
	return string(out), nil
}

func validatePracticeSquad(spec *squadSpec) error {
	if spec == nil {
		return NewValidationError("实践包缺少小队内容")
	}
	if len(spec.Agents) == 0 {
		return NewValidationError("实践包的 spec.agents 不能为空：至少需要一个 Agent")
	}
	seen := map[string]bool{}
	for i := range spec.Agents {
		name := strings.TrimSpace(spec.Agents[i].Name)
		if name == "" {
			return NewValidationError(fmt.Sprintf("第 %d 个 Agent 缺少 name", i+1))
		}
		if seen[name] {
			return NewValidationError(fmt.Sprintf("实践包内 Agent 名称重复：%q", name))
		}
		seen[name] = true
		spec.Agents[i].Name = name
	}
	squadName := strings.TrimSpace(spec.Squad.Name)
	if squadName == "" {
		return NewValidationError("小队包缺少 spec.squad.name")
	}
	leader := strings.TrimSpace(spec.Squad.Leader)
	if leader == "" {
		return NewValidationError("小队包缺少 spec.squad.leader")
	}
	if !seen[leader] {
		return NewValidationError(fmt.Sprintf("spec.squad.leader %q 不在 spec.agents 中", leader))
	}
	spec.Squad.Name = squadName
	spec.Squad.Leader = leader
	for _, m := range spec.Squad.Members {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			return NewValidationError("spec.squad.members 里有成员缺少 name")
		}
		if !seen[name] {
			return NewValidationError(fmt.Sprintf("spec.squad.members 引用了不存在的 Agent %q", name))
		}
	}
	return nil
}

func validatePracticeProject(spec *projectSpec) error {
	if spec == nil {
		return NewValidationError("实践包缺少项目内容")
	}
	if spec.Repo != nil && spec.Repo.Create {
		return NewValidationError("项目包要求自动创建 Git 仓库；本地导入不会代建仓库，请改用 scratch 项目或手动填写仓库地址")
	}
	switch tp := strings.TrimSpace(spec.Domain.Type); tp {
	case "", "repo", "scratch":
	default:
		return NewValidationError(fmt.Sprintf("项目类型 %q 不受支持：只支持 repo 或 scratch", spec.Domain.Type))
	}
	if spec.Team != nil {
		if err := validatePracticeSquad(spec.Team); err != nil {
			return err
		}
	}
	for i, g := range spec.Goals {
		if strings.TrimSpace(g.Title) == "" {
			return NewValidationError(fmt.Sprintf("第 %d 个目标缺少 title", i+1))
		}
		if strings.TrimSpace(g.Assignee) == "" {
			return NewValidationError(fmt.Sprintf("目标「%s」缺少 assignee", g.Title))
		}
		typ := strings.TrimSpace(g.AssigneeType)
		if typ == "" {
			typ = "agent"
		}
		if typ != "agent" && typ != "squad" {
			return NewValidationError(fmt.Sprintf("目标「%s」的 assignee_type %q 不受支持：只支持 agent 或 squad", g.Title, g.AssigneeType))
		}
	}
	for i, sc := range spec.Schedules {
		if strings.TrimSpace(sc.Name) == "" {
			return NewValidationError(fmt.Sprintf("第 %d 个定时任务缺少 name", i+1))
		}
		if strings.TrimSpace(sc.Cron) == "" {
			return NewValidationError(fmt.Sprintf("定时任务「%s」缺少 cron", sc.Name))
		}
		if strings.TrimSpace(sc.Title) == "" {
			return NewValidationError(fmt.Sprintf("定时任务「%s」缺少 title", sc.Name))
		}
		if strings.TrimSpace(sc.Assignee) == "" {
			return NewValidationError(fmt.Sprintf("定时任务「%s」缺少 assignee", sc.Name))
		}
		typ := strings.TrimSpace(sc.AssigneeType)
		if typ == "" {
			typ = "agent"
		}
		if typ != "agent" && typ != "squad" {
			return NewValidationError(fmt.Sprintf("定时任务「%s」的 assignee_type %q 不受支持：只支持 agent 或 squad", sc.Name, sc.AssigneeType))
		}
	}
	return nil
}

func resolvePracticeProjectTarget(spec *projectSpec, req PracticeImportRequest) (string, string, string, bool, error) {
	projectType := strings.TrimSpace(req.ProjectType)
	if projectType == "" {
		projectType = strings.TrimSpace(spec.Domain.Type)
	}
	if projectType == "" {
		projectType = "repo"
	}
	if projectType != "repo" && projectType != "scratch" {
		return "", "", "", false, NewValidationError(fmt.Sprintf("项目类型 %q 不受支持：只支持 repo 或 scratch", projectType))
	}
	gitURL := strings.TrimSpace(req.GitURL)
	if gitURL == "" {
		gitURL = strings.TrimSpace(spec.Domain.GitURL)
	}
	branch := strings.TrimSpace(spec.Domain.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	if projectType == "scratch" {
		return projectType, "", branch, false, nil
	}
	return projectType, gitURL, branch, gitURL == "", nil
}

func (s *PracticeImportService) planAgents(ctx context.Context, agents []tplAgent) ([]PracticeImportAgent, map[string]string, error) {
	rename := map[string]string{}
	out := make([]PracticeImportAgent, 0, len(agents))
	for _, a := range agents {
		base := strings.TrimSpace(a.Name)
		final, renamed, err := copyName(base, func(name string) (bool, error) {
			return s.agentNameTaken(ctx, name)
		})
		if err != nil {
			return nil, nil, err
		}
		rename[base] = final
		out = append(out, PracticeImportAgent{Name: base, FinalName: final, Renamed: renamed})
	}
	return out, rename, nil
}

// copyName finds a free name by appending 副本 markers; 50 attempts is far
// beyond any human workflow and stops an unbounded loop.
func copyName(base string, taken func(string) (bool, error)) (string, bool, error) {
	base = strings.TrimSpace(base)
	busy, err := taken(base)
	if err != nil {
		return "", false, err
	}
	if !busy {
		return base, false, nil
	}
	for i := 1; i <= 50; i++ {
		candidate := base + "（副本）"
		if i > 1 {
			candidate = fmt.Sprintf("%s（副本 %d）", base, i)
		}
		busy, err := taken(candidate)
		if err != nil {
			return "", false, err
		}
		if !busy {
			return candidate, true, nil
		}
	}
	return "", false, NewConflictError(fmt.Sprintf("同名条目过多，无法为「%s」找到可用的副本名称", base))
}

func (s *PracticeImportService) exists(ctx context.Context, query string, args ...any) (bool, error) {
	var n int
	if err := s.apply.st.DB().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *PracticeImportService) agentNameTaken(ctx context.Context, name string) (bool, error) {
	return s.exists(ctx, `SELECT COUNT(1) FROM agent WHERE name = ?`, name)
}

func (s *PracticeImportService) squadNameTaken(ctx context.Context, name string) (bool, error) {
	return s.exists(ctx, `SELECT COUNT(1) FROM squad WHERE name = ?`, name)
}

func (s *PracticeImportService) domainNameTaken(ctx context.Context, name string) (bool, error) {
	return s.exists(ctx, `SELECT COUNT(1) FROM domain WHERE name = ?`, name)
}

func (s *PracticeImportService) workflowNameTaken(ctx context.Context, squadID, name string) (bool, error) {
	return s.exists(ctx, `SELECT COUNT(1) FROM blueprint WHERE squad_id = ? AND name = ?`, squadID, name)
}

func (s *PracticeImportService) resolveOwnerSquad(ctx context.Context, squadID, ref string) (*Squad, error) {
	ref = strings.TrimSpace(ref)
	if strings.TrimSpace(squadID) != "" {
		ref = strings.TrimSpace(squadID)
	}
	if ref == "" {
		return nil, nil
	}
	sq, err := s.lookupSquadRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if sq == nil {
		return nil, NewValidationError(fmt.Sprintf("找不到归属小队 %q：请先创建小队，或选择已有小队", ref))
	}
	return sq, nil
}

func (s *PracticeImportService) lookupSquadRef(ctx context.Context, ref string) (*Squad, error) {
	if sq, err := s.apply.squadSvc.Get(ctx, ref); err == nil {
		return sq, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return s.apply.squadByName(ctx, ref)
}

func practicePlaceholderSquad() *Squad {
	return &Squad{ID: strings.Repeat("0", 32), Name: "（导入时选择）"}
}

// prepareWorkflowGraph rewrites portable assignees to real platform ids and
// validates the graph. With no owner selected it uses a placeholder squad so
// the wizard can still preview node structure and agent references.
func (s *PracticeImportService) prepareWorkflowGraph(ctx context.Context, graph SpecGraph, owner *Squad, finalName string) (string, error) {
	if len(graph.Nodes) > maxSpecNodes {
		return "", NewValidationError(fmt.Sprintf("工作流节点过多：最多 %d 个，包内有 %d 个", maxSpecNodes, len(graph.Nodes)))
	}
	raw, err := json.Marshal(graph)
	if err != nil {
		return "", err
	}
	var copy SpecGraph
	if err := json.Unmarshal(raw, &copy); err != nil {
		return "", err
	}
	if strings.TrimSpace(copy.Name) == "" {
		copy.Name = finalName
	}
	effectiveOwner := owner
	if effectiveOwner == nil {
		effectiveOwner = practicePlaceholderSquad()
	}
	for i := range copy.Nodes {
		n := &copy.Nodes[i]
		var assignee *string
		switch {
		case n.Task != nil:
			assignee = &n.Task.Assignee
		case n.Spawn != nil:
			assignee = &n.Spawn.Assignee
		}
		if assignee == nil || strings.TrimSpace(*assignee) == "" {
			continue
		}
		rewritten, err := s.rewriteAssignee(ctx, *assignee, owner, effectiveOwner)
		if err != nil {
			label := strings.TrimSpace(n.Title)
			if label == "" {
				label = n.ID
			}
			return "", NewValidationError(fmt.Sprintf("节点「%s」：%v", label, err))
		}
		*assignee = rewritten
	}
	if problems := ValidateSpec(&copy); len(problems) > 0 {
		return "", NewValidationError("工作流定义有误：" + strings.Join(problems, "；"))
	}
	out, err := json.Marshal(&copy)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// rewriteAssignee accepts portable references:
//   - agent:<agent name or id>  → agent:<id>
//   - squad:owner              → squad:<selected owner id>
//   - squad:<squad name or id> → same owner only (no cross-squad assignment)
//   - capability:<role>        → unchanged (resolved at run time)
func (s *PracticeImportService) rewriteAssignee(ctx context.Context, assignee string, owner, effectiveOwner *Squad) (string, error) {
	assignee = strings.TrimSpace(assignee)
	parts := strings.SplitN(assignee, ":", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return "", fmt.Errorf("指派格式应为 agent:<名称>、squad:owner 或 capability:<角色>（收到 %q）", assignee)
	}
	prefix := strings.TrimSpace(parts[0])
	ref := strings.TrimSpace(parts[1])
	switch prefix {
	case "capability":
		if !practiceCapabilityRe.MatchString(ref) {
			return "", fmt.Errorf("capability 名称 %q 只能包含小写字母、数字、下划线、点和连字符", ref)
		}
		return "capability:" + ref, nil
	case "agent":
		id, err := s.resolveAgentRef(ctx, ref)
		if err != nil {
			return "", err
		}
		return "agent:" + id, nil
	case "squad":
		if owner == nil {
			if ref == "owner" {
				return "squad:" + effectiveOwner.ID, nil
			}
			return "squad:" + effectiveOwner.ID, nil
		}
		if ref != "owner" {
			target, err := s.lookupSquadRef(ctx, ref)
			if err != nil {
				return "", err
			}
			if target == nil {
				return "", fmt.Errorf("引用的 Squad「%s」不存在", ref)
			}
			if target.ID != owner.ID {
				return "", fmt.Errorf("不能跨队分配：节点指派给小队「%s」，而本次导入的归属小队是「%s」；工作流只能把工作派给归属小队自己的成员，或用 agent:<名称> 指派给具体 Agent", target.Name, owner.Name)
			}
		}
		return "squad:" + owner.ID, nil
	default:
		return "", fmt.Errorf("不支持的前缀 %q：只支持 agent:<名称>、squad:owner 或 capability:<角色>", prefix)
	}
}

func (s *PracticeImportService) resolveAgentRef(ctx context.Context, ref string) (string, error) {
	if id := s.apply.agentIDByName(ctx, ref); id != "" {
		return id, nil
	}
	var id string
	if err := s.apply.st.DB().QueryRowContext(ctx, `SELECT id FROM agent WHERE id = ?`, ref).Scan(&id); err == nil && id != "" {
		return id, nil
	}
	return "", fmt.Errorf("引用的 Agent「%s」不存在：请先导入或创建该 Agent，再重新导入工作流", ref)
}

// Import validates the package again (preview must never be trusted as a
// write permit) and creates copies of everything it describes.
func (s *PracticeImportService) Import(ctx context.Context, req PracticeImportRequest) (*PracticeImportResult, error) {
	plan, err := s.plan(ctx, req)
	if err != nil {
		return nil, err
	}
	switch plan.preview.Kind {
	case practiceKindSquad:
		return s.importSquad(ctx, plan)
	case practiceKindProject:
		return s.importProject(ctx, plan, req)
	case practiceKindWorkflow:
		return s.importWorkflow(ctx, plan)
	}
	return nil, NewCodedErrorDetail(CodeTemplateInvalid, "不支持的实践包类型", map[string]any{"reason": "kind"})
}

func (s *PracticeImportService) importSquad(ctx context.Context, plan *practicePlan) (*PracticeImportResult, error) {
	spec := plan.squadSpec
	res, err := s.apply.applySquadSpec(ctx, spec, conflictCreate, plan.renameMap, plan.preview.Name)
	out := newPracticeImportResult(plan)
	if res != nil {
		out.Items = append(out.Items, res.Items...)
		out.Agents = practiceAgentRefs(res.Agents)
		if res.Squad != nil {
			out.Squad = practiceEntityRef("squad", res.Squad.ID, res.Squad.Name, "/squads/"+res.Squad.ID)
			dom, derr := s.apply.ensureScratchDomain(ctx, res.Squad.Name)
			if derr != nil {
				out.Warnings = append(out.Warnings, "小队已创建，但默认工作区创建失败："+derr.Error())
				out.Items = append(out.Items, ApplyItem{Kind: "domain", Name: res.Squad.Name, Action: "failed", Error: derr.Error()})
			} else if dom != nil {
				out.Items = append(out.Items, ApplyItem{Kind: "domain", Name: dom.Name, ID: dom.ID, Action: "created"})
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PracticeImportService) importProject(ctx context.Context, plan *practicePlan, req PracticeImportRequest) (*PracticeImportResult, error) {
	spec := plan.projectSpec
	out := newPracticeImportResult(plan)

	if plan.projectType == "repo" {
		if strings.TrimSpace(plan.gitURL) == "" {
			return nil, NewValidationError("repo 类型项目需要 Git 仓库地址：请填写 git_url 或改用 scratch 项目")
		}
		if err := s.apply.probeGit(ctx, plan.gitURL, plan.branch, req.GitCredentials); err != nil {
			return nil, err
		}
	}
	dom, err := s.apply.domainSvc.Create(ctx, Domain{
		Type:           plan.projectType,
		Name:           plan.projectName,
		GitURL:         plan.gitURL,
		DefaultBranch:  plan.branch,
		GitIdentity:    spec.Domain.GitIdentity,
		GitCredentials: req.GitCredentials,
	})
	if err != nil {
		return nil, err
	}
	out.Project = practiceEntityRef("project", dom.ID, dom.Name, "/projects/"+dom.ID)
	out.Items = append(out.Items, ApplyItem{Kind: "domain", Name: dom.Name, ID: dom.ID, Action: "created"})

	var teamRes *ApplySquadResult
	if spec.Team != nil {
		teamRes, err = s.apply.applySquadSpec(ctx, spec.Team, conflictCreate, plan.renameMap, plan.teamSquadName)
		if teamRes != nil {
			out.Items = append(out.Items, teamRes.Items...)
			out.Agents = practiceAgentRefs(teamRes.Agents)
			if teamRes.Squad != nil {
				out.Squad = practiceEntityRef("squad", teamRes.Squad.ID, teamRes.Squad.Name, "/squads/"+teamRes.Squad.ID)
			}
		}
		if err != nil {
			out.Warnings = append(out.Warnings, "项目已创建，但小队没有建全："+err.Error())
			out.Items = append(out.Items, ApplyItem{Kind: "squad", Name: plan.teamSquadName, Action: "failed", Error: err.Error()})
		}
	}

	if ref := strings.TrimSpace(spec.Domain.IssueAssignee); ref != "" {
		typ := strings.TrimSpace(spec.Domain.IssueAssigneeType)
		if typ == "" {
			typ = "agent"
		}
		name := plan.mapAssignee(typ, ref)
		id := s.apply.resolveIssueAssignee(ctx, name, typ)
		if id == "" {
			out.Items = append(out.Items, ApplyItem{Kind: "issue_assignee", Name: name, Action: "failed", Error: "无法解析 Issue 负责人"})
		} else {
			updated, uerr := s.apply.domainSvc.Update(ctx, dom.ID, Domain{
				GitURL:            dom.GitURL,
				DefaultBranch:     dom.DefaultBranch,
				GitIdentity:       dom.GitIdentity,
				GitCredentials:    dom.GitCredentials,
				IssueRepo:         dom.IssueRepo,
				IssueAssignee:     id,
				IssueAssigneeType: typ,
				IssueProvider:     dom.IssueProvider,
			})
			if uerr != nil {
				out.Items = append(out.Items, ApplyItem{Kind: "issue_assignee", Name: name, Action: "failed", Error: uerr.Error()})
			} else {
				dom = updated
				out.Items = append(out.Items, ApplyItem{Kind: "issue_assignee", Name: name, ID: id, Action: "updated"})
			}
		}
	}

	for _, g := range spec.Goals {
		typ := strings.TrimSpace(g.AssigneeType)
		if typ == "" {
			typ = "agent"
		}
		name := plan.mapAssignee(typ, g.Assignee)
		assigneeID := s.apply.resolveAssigneeName(ctx, typ, name, nil)
		status := "backlog"
		if g.Start {
			status = "active"
		}
		goal, gerr := s.apply.goalSvc.Create(ctx, Goal{
			Title:         g.Title,
			Description:   g.Description,
			ProjectID:      dom.ID,
			AssigneeType:  typ,
			AssigneeID:    assigneeID,
			Status:        status,
			CreatedByType: "human",
		})
		if gerr != nil {
			out.Items = append(out.Items, ApplyItem{Kind: "goal", Name: g.Title, Action: "failed", Error: gerr.Error()})
			continue
		}
		out.Goals = append(out.Goals, PracticeImportRef{Kind: "goal", ID: goal.ID, Name: goal.Title})
		out.Items = append(out.Items, ApplyItem{Kind: "goal", Name: goal.Title, ID: goal.ID, Action: "created"})
	}

	for _, sc := range spec.Schedules {
		typ := strings.TrimSpace(sc.AssigneeType)
		if typ == "" {
			typ = "agent"
		}
		name := plan.mapAssignee(typ, sc.Assignee)
		assigneeID := s.apply.resolveAssigneeName(ctx, typ, name, nil)
		sched, serr := s.apply.schedSvc.Create(ctx, Schedule{
			Name:           sc.Name,
			TitleTemplate:  sc.Title,
			Description:    sc.Description,
			AssigneeType:   typ,
			AssigneeID:     assigneeID,
			ProjectID:       dom.ID,
			CronExpression: sc.Cron,
			Timezone:       localTimezone(),
			Enabled:        true,
		})
		if serr != nil {
			out.Items = append(out.Items, ApplyItem{Kind: "schedule", Name: sc.Name, Action: "failed", Error: serr.Error()})
			continue
		}
		out.Schedules = append(out.Schedules, PracticeImportRef{Kind: "schedule", ID: sched.ID, Name: sched.Name})
		out.Items = append(out.Items, ApplyItem{Kind: "schedule", Name: sched.Name, ID: sched.ID, Action: "created"})
	}

	if failed := countFailedItems(out.Items); failed > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("有 %d 项内容没有创建成功，详见结果列表；其余内容已正常创建。", failed))
	}
	return out, nil
}

func (s *PracticeImportService) importWorkflow(ctx context.Context, plan *practicePlan) (*PracticeImportResult, error) {
	if s.blueprints == nil {
		return nil, errors.New("工作流服务未配置，暂时不能导入工作流包")
	}
	if plan.owner == nil {
		return nil, NewValidationError("工作流包必须指定归属小队：请在导入时选择一支小队")
	}
	out := newPracticeImportResult(plan)
	bp, err := s.blueprints.CreateForSquad(ctx, plan.owner.ID, plan.workflowName, plan.workflowDescription, plan.workflowContent, "human", "")
	if err != nil {
		return nil, err
	}
	out.Workflow = practiceEntityRef("workflow", bp.ID, bp.Name, "/workflows/"+bp.ID)
	out.Items = append(out.Items, ApplyItem{Kind: "workflow", Name: bp.Name, ID: bp.ID, Action: "created"})
	if versions, verr := s.blueprints.ListVersions(ctx, bp.ID); verr == nil && len(versions) > 0 {
		out.Items = append(out.Items, ApplyItem{Kind: "workflow_version", Name: bp.Name, ID: versions[0].ID, Action: "draft"})
	}
	out.Warnings = append(out.Warnings, "工作流已导入为草稿 v1；在工作流页检查并发布后，才能派活执行。")
	return out, nil
}

func newPracticeImportResult(plan *practicePlan) *PracticeImportResult {
	preview := plan.preview
	preview.Warnings = append([]string{}, plan.preview.Warnings...)
	return &PracticeImportResult{
		Preview:  preview,
		Warnings: append([]string{}, plan.preview.Warnings...),
	}
}

func practiceEntityRef(kind, id, name, url string) *PracticeImportRef {
	return &PracticeImportRef{Kind: kind, ID: id, Name: name, URL: url}
}

func practiceAgentRefs(agents []*Agent) []PracticeImportRef {
	out := make([]PracticeImportRef, 0, len(agents))
	for _, a := range agents {
		if a == nil {
			continue
		}
		out = append(out, PracticeImportRef{Kind: "agent", ID: a.ID, Name: a.Name, URL: "/agents/" + a.ID})
	}
	return out
}

func (p *practicePlan) mapAssignee(assigneeType, name string) string {
	if assigneeType == "squad" && p.teamSquadOriginal != "" && name == p.teamSquadOriginal {
		return p.teamSquadName
	}
	return rename(p.renameMap, name)
}

func countFailedItems(items []ApplyItem) int {
	n := 0
	for _, item := range items {
		if strings.EqualFold(item.Action, "failed") || item.Error != "" {
			n++
		}
	}
	return n
}

// ── workflow template apply (workflow-template kind) ──

// ApplyWorkflowOverrides are the workflow apply dialog's fields. SquadID
// overrides the template's spec.squad (a squad NAME); empty = resolve it.
type ApplyWorkflowOverrides struct {
	SquadID     string `json:"squad_id,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	// Publish defaults to true: applying a practice workflow is the human's
	// approval to create it; a failed publish still leaves the draft and is
	// reported as a warning instead of losing the work.
	Publish *bool `json:"publish,omitempty"`
}

// ApplyWorkflowResult is the apply response: the created (or draft) workflow.
type ApplyWorkflowResult struct {
	Blueprint *Blueprint        `json:"blueprint,omitempty"`
	Version   *BlueprintVersion `json:"version,omitempty"`
	Published bool              `json:"published"`
	Items     []ApplyItem       `json:"items"`
	Warnings  []string          `json:"warnings,omitempty"`
}

// ApplyWorkflowTemplate turns a workflow-template into a squad-owned blueprint.
// It resolves the owner squad, rewrites every agent:<name> placeholder to the
// owning squad's real agent id, validates the graph, creates draft v1 and (by
// default) publishes it. Assignees outside the owning squad are refused: a
// workflow can only dispatch to its own squad (D1).
func (s *PracticeImportService) ApplyWorkflowTemplate(ctx context.Context, templateID string, ov ApplyWorkflowOverrides) (*ApplyWorkflowResult, error) {
	if s.blueprints == nil {
		return nil, errors.New("工作流服务未配置，暂时不能应用工作流模板")
	}
	if s.apply.templates == nil {
		return nil, errors.New("模板服务未配置")
	}
	raw, err := s.apply.templates.LoadRaw(ctx, TemplateKindWorkflow, templateID)
	if err != nil {
		return nil, err
	}
	meta, specAny, err := parseTemplate(raw)
	if err != nil {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, err.Error(), map[string]any{"id": templateID})
	}
	wf, ok := specAny.(*workflowSpec)
	if !ok {
		return nil, NewCodedErrorDetail(CodeTemplateInvalid, "模板不是 workflow-template", map[string]any{"id": templateID})
	}

	owner, err := s.workflowOwner(ctx, wf.Squad, ov.SquadID)
	if err != nil {
		return nil, err
	}
	ids, err := s.squadAgentIDs(ctx, owner)
	if err != nil {
		return nil, err
	}
	graph := wf.Graph
	if strings.TrimSpace(graph.Name) == "" {
		graph.Name = strings.TrimSpace(ov.Name)
	}
	if strings.TrimSpace(graph.Name) == "" {
		graph.Name = meta.Name
	}
	for i := range graph.Nodes {
		n := &graph.Nodes[i]
		var assignee *string
		switch n.Type {
		case "task":
			if n.Task != nil {
				assignee = &n.Task.Assignee
			}
		case "spawn":
			if n.Spawn != nil {
				assignee = &n.Spawn.Assignee
			}
		}
		if assignee == nil || strings.TrimSpace(*assignee) == "" {
			continue
		}
		rewritten, rerr := rewriteWorkflowAssignee(*assignee, owner, ids)
		if rerr != nil {
			label := strings.TrimSpace(n.Title)
			if label == "" {
				label = n.ID
			}
			return nil, NewValidationError(fmt.Sprintf("节点「%s」：%v", label, rerr))
		}
		*assignee = rewritten
	}
	if problems := ValidateSpec(&graph); len(problems) > 0 {
		return nil, NewValidationError("工作流定义有误：" + strings.Join(problems, "；"))
	}
	content, err := json.Marshal(&graph)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(ov.Name)
	if name == "" {
		name = meta.Name
	}
	desc := strings.TrimSpace(ov.Description)
	if desc == "" {
		desc = meta.Description
	}
	bp, err := s.blueprints.CreateForSquad(ctx, owner.ID, name, desc, string(content), "template", templateID)
	if err != nil {
		return nil, err
	}
	out := &ApplyWorkflowResult{
		Blueprint: bp,
		Items:     []ApplyItem{{Kind: "workflow", Name: bp.Name, ID: bp.ID, Action: "created"}},
	}
	v, err := s.firstVersion(ctx, bp.ID)
	if err != nil {
		return out, err
	}
	out.Version = v
	if v != nil {
		out.Items = append(out.Items, ApplyItem{Kind: "workflow_version", Name: bp.Name, ID: v.ID, Action: "draft"})
	}

	publish := true
	if ov.Publish != nil {
		publish = *ov.Publish
	}
	if publish && v != nil {
		if pub, perr := s.blueprints.Publish(ctx, v.ID, "由模板 "+templateID+" 应用生成"); perr != nil {
			out.Warnings = append(out.Warnings,
				"已创建工作流草稿，但自动发布失败："+perr.Error()+"；请在工作流页检查后手动发布。")
		} else {
			out.Version = pub
			out.Published = true
			out.Items = append(out.Items, ApplyItem{Kind: "workflow_version", Name: bp.Name, ID: pub.ID, Action: "published"})
		}
	}
	if !out.Published {
		out.Warnings = append(out.Warnings, "工作流已落成草稿 v1；发布后才能绑定任务执行。")
	}
	// A squad's first real workflow should become its default; otherwise the
	// squad keeps running the two-node placeholder generated at creation.
	// Adopt only when no default exists or the current one is still that
	// pristine placeholder — a human-chosen default is not overwritten here
	// (the workflow page exposes the explicit switch for that).
	if out.Published && out.Blueprint != nil {
		if aerr := s.blueprints.AdoptDefaultWorkflow(ctx, owner.ID, out.Blueprint.ID); aerr != nil {
			logging.Warnf("template-apply: adopt workflow %s as squad %s default: %v", out.Blueprint.ID, owner.ID, aerr)
		}
	}
	s.apply.MarkApplied(ctx, TemplateKindWorkflow, templateID, bp.ID, bp.Name)
	return out, nil
}

// workflowOwner resolves the apply's owning squad: the explicit override wins,
// otherwise the template's spec.squad is matched by name (and finally id, so
// a template may carry either form).
func (s *PracticeImportService) workflowOwner(ctx context.Context, specSquad, override string) (*Squad, error) {
	if id := strings.TrimSpace(override); id != "" {
		sq, err := s.apply.squadSvc.Get(ctx, id)
		if err != nil {
			return nil, NewValidationError("归属小队不存在：" + id)
		}
		return sq, nil
	}
	ref := strings.TrimSpace(specSquad)
	if ref == "" {
		return nil, NewValidationError("工作流模板没有 spec.squad，应用时请选择一支归属小队")
	}
	if sq, err := s.apply.squadByName(ctx, ref); err != nil {
		return nil, err
	} else if sq != nil {
		return sq, nil
	}
	if sq, err := s.apply.squadSvc.Get(ctx, ref); err == nil {
		return sq, nil
	}
	return nil, NewValidationError(fmt.Sprintf("归属小队「%s」不存在：请先应用对应的小队模板，再应用这个工作流", ref))
}

// squadAgentIDs maps both agent names and ids of a squad's roster (leader +
// agent members) to the real id. The graph's placeholders are names, so a
// same-named agent in another squad can never be picked by mistake.
func (s *PracticeImportService) squadAgentIDs(ctx context.Context, sq *Squad) (map[string]string, error) {
	rows, err := s.apply.st.DB().QueryContext(ctx,
		`SELECT id, name FROM agent
		  WHERE id = ?
		     OR id IN (SELECT member_id FROM squad_member WHERE squad_id = ? AND member_type = 'agent')`,
		sq.LeaderID, sq.ID)
	if err != nil {
		return nil, fmt.Errorf("列出小队成员：%w", err)
	}
	defer rows.Close()
	ids := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		ids[name] = id
		ids[id] = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// rewriteWorkflowAssignee resolves one portable assignee against the owning
// squad. agent:<name|id> must be on that squad; squad:owner points at it;
// capability:<role> is left for compile-time resolution.
func rewriteWorkflowAssignee(assignee string, owner *Squad, ids map[string]string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(assignee), ":", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return "", fmt.Errorf("指派格式应为 agent:<成员名>、squad:owner 或 capability:<角色>（收到 %q）", assignee)
	}
	prefix, ref := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	switch prefix {
	case "capability":
		if !practiceCapabilityRe.MatchString(ref) {
			return "", fmt.Errorf("capability 名称 %q 只能包含小写字母、数字、下划线、点和连字符", ref)
		}
		return "capability:" + ref, nil
	case "agent":
		if id, ok := ids[ref]; ok {
			return "agent:" + id, nil
		}
		return "", fmt.Errorf("归属小队「%s」里没有名为 %q 的 Agent：先应用小队模板，或改用本队成员", owner.Name, ref)
	case "squad":
		if ref == "owner" || ref == owner.ID || ref == owner.Name {
			return "squad:" + owner.ID, nil
		}
		return "", fmt.Errorf("不能跨队分配：工作流归属「%s」，节点却指派给「%s」", owner.Name, ref)
	default:
		return "", fmt.Errorf("不支持的前缀 %q：只支持 agent:<名称>、squad:owner 或 capability:<角色>", prefix)
	}
}

// firstVersion returns the newest version row for a blueprint (” when the
// blueprint has none — CreateForSquad always writes v1).
func (s *PracticeImportService) firstVersion(ctx context.Context, blueprintID string) (*BlueprintVersion, error) {
	versions, err := s.blueprints.ListVersions(ctx, blueprintID)
	if err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		return nil, nil
	}
	v := versions[0]
	return &v, nil
}
