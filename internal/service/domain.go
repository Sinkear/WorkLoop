package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// DomainMaterials is a scratch project's pinned input source (a benchmark or
// case repo). It is NOT a working repo: runs never commit or push to it; the
// machine materializes it read-only under the run workspace's materials/ dir.
// Ref should be a tag or commit SHA for reproducibility. A branch is allowed,
// but the goal's copy is materialized once: a later branch move does not change
// the inputs of a goal already in flight (a new goal resolves the new tip).
type DomainMaterials struct {
	GitURL string `json:"git_url"`
	Ref    string `json:"ref,omitempty"`
	// Path is the subdirectory to materialize ('' = the whole repo). The
	// destination keeps the same relative path under materials/, so
	// `materials/cases/<case>/…` references stay stable.
	Path string `json:"path,omitempty"`
}

// Domain is an asset/evolution domain: a shared repo (or a scratch project
// directory) plus its routing/acceptance configuration. type=repo is the M0
// default; type=scratch is a repo-less project directory.
type Domain struct {
	ID            string `json:"id"`
	Type          string `json:"type"` // repo (M0); others deferred
	Name          string `json:"name"`
	GitURL        string `json:"git_url"`
	DefaultBranch string `json:"default_branch"`
	GitIdentity   string `json:"git_identity"` // "name <email>" for commits
	// GitCredentials is the platform's REMOTE-OPERATION identity (decision
	// 3-5): the token used for issue comments/close AND git push — every
	// remote action appears under this account. Configure a dedicated
	// workloop-bot account's token (GitHub or GitCode — both platforms
	// render comments under the authenticating account) so the human's own
	// identity stays clean; commits are separately authored by git_identity.
	GitCredentials    string `json:"git_credentials"`
	MaxRunDuration    int    `json:"max_run_duration"`    // seconds per run
	IssueRepo         string `json:"issue_repo"`          // M4-B: "owner/repo" whose open issues auto-become goals ('' = none)
	IssueAssignee     string `json:"issue_assignee"`      // M4-B: agent|squad id handling this repo's issues ('' = don't auto-create)
	IssueAssigneeType string `json:"issue_assignee_type"` // M4-B: agent | squad (default agent)
	IssueProvider     string `json:"issue_provider"`      // M4-B: github | gitcode (default github)
	PullAssignee      string `json:"pull_assignee"`       // M4-B PR pull: agent|squad id handling this repo's pull requests ('' = don't pull PRs)
	PullAssigneeType  string `json:"pull_assignee_type"`  // M4-B PR pull: agent | squad (default agent)
	// AcceptanceLevel is the project-level acceptance mode (验收级别):
	// "" = 待定/未设置 (unset), "hitl" = human-in-the-loop (park completed
	// goals in review), "hootl" = human-out-of-the-loop (auto approve).
	// Repo webhook/poller-created goals inherit it (see issue.Poller).
	AcceptanceLevel string `json:"acceptance_level"`
	// Materials is the scratch project's pinned input source. nil = no
	// materials. Repo domains must keep it nil (their inputs are the repo).
	Materials *DomainMaterials `json:"materials,omitempty"`
	// WebhookSecret is the repo-level webhook signing secret. '' = fall back
	// to the platform secret (app_settings platform.webhook_secret).
	WebhookSecret string `json:"webhook_secret"`
	CreatedAt     string `json:"created_at"`
	// ScratchDir is the scratch domain's persistent project root on disk
	// ('' for repo domains) — the UI shows it so the human can find the
	// artifacts.
	ScratchDir string `json:"scratch_dir,omitempty"`
}

// domainScratchMu serializes the sanitized-root check with the insert/update.
// The DB has no unique constraint on the lossy scratch root yet; a process-wide
// lock is the smallest correct guard for the single-daemon model.
var domainScratchMu sync.Mutex

type DomainService struct {
	st  *store.Store
	bus *events.Bus
}

func NewDomainService(st *store.Store, bus *events.Bus) *DomainService {
	return &DomainService{st: st, bus: bus}
}

// validateAcceptanceLevel validates the project-level acceptance mode
// (验收级别): "" = 待定/未设置, "hitl" = 人工验收, "hootl" = 自动验收.
// Stored verbatim; an empty level means "unset" — goals created from the
// domain then fall back to the goal service's default (hitl).
func validateAcceptanceLevel(level string) error {
	switch level {
	case "", "hitl", "hootl":
		return nil
	default:
		return NewValidationError(`acceptance_level must be "" (待定/未设置), hitl, or hootl`)
	}
}

// validateDomainMaterials checks the materials descriptor shape: only a
// scratch project may carry one, git_url is required, and every field is
// normalized (ref defaults to main).
func validateDomainMaterials(domainType string, m *DomainMaterials) (*DomainMaterials, error) {
	if m == nil {
		return nil, nil
	}
	if domainType != "scratch" {
		return nil, NewValidationError("materials 只用于 scratch 项目：repo 项目的输入就是它自己的仓库")
	}
	url := strings.TrimSpace(m.GitURL)
	if url == "" {
		return nil, NewFieldRequiredError("materials.git_url")
	}
	ref := strings.TrimSpace(m.Ref)
	if ref == "" {
		ref = "main"
	}
	path := strings.Trim(strings.TrimSpace(m.Path), "/")
	if strings.Contains(path, "..") {
		return nil, NewValidationError("materials.path 不能包含 ..")
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".git" {
			return nil, NewValidationError("materials.path 不能指向 .git")
		}
	}
	return &DomainMaterials{GitURL: url, Ref: ref, Path: path}, nil
}

// encodeDomainMaterials is the DB shape ("" = none).
func encodeDomainMaterials(m *DomainMaterials) (string, error) {
	if m == nil {
		return "", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode materials: %w", err)
	}
	return string(b), nil
}

// decodeDomainMaterials tolerates an old/corrupt value: materials are inputs,
// not authority, so a bad row degrades to "no materials" instead of bricking
// the project list.
func decodeDomainMaterials(raw string) *DomainMaterials {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var m DomainMaterials
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	if strings.TrimSpace(m.GitURL) == "" {
		return nil
	}
	return &m
}

// validateScratchRootUnique rejects names that sanitize to the same scratch
// directory as another project. The human-facing name stays free-form, but the
// on-disk root is lossy; without this check two projects could share (and
// delete) one materials/assets tree.
func (s *DomainService) validateScratchRootUnique(ctx context.Context, selfID, name, typ string) error {
	if typ != "scratch" {
		return nil
	}
	want := SanitizeDirName(name)
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id, name FROM domain WHERE type='scratch' AND id<>?`, selfID)
	if err != nil {
		return fmt.Errorf("check scratch root: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, other string
		if err := rows.Scan(&id, &other); err != nil {
			return err
		}
		if SanitizeDirName(other) == want {
			return NewConflictError(fmt.Sprintf("项目名 %q 的 scratch 目录 %q 与项目 %q 冲突；请换一个名字", name, want, other))
		}
	}
	return rows.Err()
}

func (s *DomainService) Create(ctx context.Context, d Domain) (*Domain, error) {
	domainScratchMu.Lock()
	defer domainScratchMu.Unlock()
	if d.Name == "" {
		return nil, NewFieldRequiredError("name")
	}
	if err := validateAcceptanceLevel(d.AcceptanceLevel); err != nil {
		return nil, err
	}
	if d.Type == "" {
		d.Type = "repo"
	}
	switch d.Type {
	case "repo":
		if d.GitURL == "" {
			return nil, NewFieldRequiredError("git_url")
		}
	case "scratch":
		// A scratch domain has NO shared repository — its persistent home is
		// runs/scratch/<name>/ (the human-maintained shared root + per-goal
		// directories). git_url is meaningless here.
	default:
		return nil, NewValidationError("domain type must be repo or scratch")
	}
	materials, err := validateDomainMaterials(d.Type, d.Materials)
	if err != nil {
		return nil, err
	}
	d.Materials = materials
	if err := s.validateScratchRootUnique(ctx, "", d.Name, d.Type); err != nil {
		return nil, err
	}
	if d.DefaultBranch == "" {
		d.DefaultBranch = "main"
	}
	// Issue tracking identity is DERIVED from the repo URL — the human
	// already gave the URL; asking for owner/repo + platform again is
	// double entry. Explicit values (edit-form corrections) win.
	if d.IssueRepo == "" && d.GitURL != "" {
		d.IssueRepo, d.IssueProvider = deriveIssueSource(d.GitURL)
	}
	if d.MaxRunDuration == 0 {
		d.MaxRunDuration = 7200 // 2h (DESIGN.md §4)
	}
	// M4-B: issue tracking needs a repo AND an assignee (git_credentials is
	// independently valid — it also serves commit identity). Reject
	// half-configured issue tracking loudly instead of silently never
	// polling. The assignee may be an agent or a squad (issue_assignee_type).
	if err := s.validateIssueTracking(ctx, &d); err != nil {
		return nil, err
	}
	d.ID = newID()
	d.CreatedAt = now()
	materialsJSON, err := encodeDomainMaterials(d.Materials)
	if err != nil {
		return nil, err
	}
	_, err = s.st.DB().ExecContext(ctx,
		`INSERT INTO domain (id,type,name,git_url,default_branch,git_identity,git_credentials,max_run_duration,issue_repo,issue_assignee,issue_assignee_type,issue_provider,pull_assignee,pull_assignee_type,webhook_secret,acceptance_level,materials,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Type, d.Name, d.GitURL, d.DefaultBranch, d.GitIdentity, d.GitCredentials, d.MaxRunDuration, d.IssueRepo, d.IssueAssignee, d.IssueAssigneeType, d.IssueProvider, d.PullAssignee, d.PullAssigneeType, d.WebhookSecret, d.AcceptanceLevel, materialsJSON, d.CreatedAt)
	if err != nil {
		if ve := dupNameCodedError(err, CodeDomainNameExists, "domain", d.Name); ve != nil {
			return nil, ve
		}
		return nil, fmt.Errorf("insert domain: %w", err)
	}
	// Squads are public resources: routing to a squad does not create a
	// project↔squad membership (there is no such concept anymore).
	s.bus.Publish(ctx, events.Event{Topic: "domain:created", Payload: d})
	return &d, nil
}

// fillScratchDir computes the on-disk project root for a scratch domain.
func fillScratchDir(d *Domain) {
	if d.Type == "scratch" {
		d.ScratchDir = ScratchDomainRoot(d.Name)
	}
}

func (s *DomainService) List(ctx context.Context) ([]Domain, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,type,name,git_url,default_branch,git_identity,git_credentials,max_run_duration,issue_repo,issue_assignee,issue_assignee_type,issue_provider,pull_assignee,pull_assignee_type,webhook_secret,acceptance_level,COALESCE(materials,''),created_at
		 FROM domain ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Domain{}
	for rows.Next() {
		var d Domain
		var materialsRaw string
		if err := rows.Scan(&d.ID, &d.Type, &d.Name, &d.GitURL, &d.DefaultBranch, &d.GitIdentity, &d.GitCredentials, &d.MaxRunDuration, &d.IssueRepo, &d.IssueAssignee, &d.IssueAssigneeType, &d.IssueProvider, &d.PullAssignee, &d.PullAssigneeType, &d.WebhookSecret, &d.AcceptanceLevel, &materialsRaw, &d.CreatedAt); err != nil {
			return nil, err
		}
		d.Materials = decodeDomainMaterials(materialsRaw)
		out = append(out, d)
	}
	for i := range out {
		fillScratchDir(&out[i])
	}
	return out, rows.Err()
}

func (s *DomainService) Get(ctx context.Context, id string) (*Domain, error) {
	var d Domain
	var materialsRaw string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,type,name,git_url,default_branch,git_identity,git_credentials,max_run_duration,issue_repo,issue_assignee,issue_assignee_type,issue_provider,pull_assignee,pull_assignee_type,webhook_secret,acceptance_level,COALESCE(materials,''),created_at
		 FROM domain WHERE id=?`, id).
		Scan(&d.ID, &d.Type, &d.Name, &d.GitURL, &d.DefaultBranch, &d.GitIdentity, &d.GitCredentials, &d.MaxRunDuration, &d.IssueRepo, &d.IssueAssignee, &d.IssueAssigneeType, &d.IssueProvider, &d.PullAssignee, &d.PullAssigneeType, &d.WebhookSecret, &d.AcceptanceLevel, &materialsRaw, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.Materials = decodeDomainMaterials(materialsRaw)
	fillScratchDir(&d)
	return &d, nil
}

func (s *DomainService) Delete(ctx context.Context, id string) error {
	// Refuse if goals reference this domain — deleting the domain would
	// silently orphan their worktrees and acceptance policies.
	var n int
	if err := s.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM goal WHERE project_id=?`, id).Scan(&n); err != nil {
		return fmt.Errorf("check goals: %w", err)
	}
	if n > 0 {
		// Resolve the name for a human-facing message — the id is opaque to
		// the operator. The query is best-effort (row may be gone in a race);
		// fall back to id so we never fail to report the conflict.
		var name string
		_ = s.st.DB().QueryRowContext(ctx, `SELECT name FROM domain WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeDomainHasGoals,
			fmt.Sprintf("domain %q has %d goal(s); delete its goals first", name, n),
			map[string]any{"name": name, "count": n})
	}
	// Refuse if schedules reference this domain — a schedule.project_id is a
	// required execution precondition (fired goals need the domain's worktree
	// and execution config), so deleting the domain would turn every
	// dependent schedule into a zombie that fails its next firing.
	if err := s.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schedule WHERE project_id=?`, id).Scan(&n); err != nil {
		return fmt.Errorf("check schedules: %w", err)
	}
	if n > 0 {
		var name string
		_ = s.st.DB().QueryRowContext(ctx, `SELECT name FROM domain WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeDomainHasSchedules,
			fmt.Sprintf("domain %q has %d schedule(s); delete or reassign them first", name, n),
			map[string]any{"name": name, "count": n})
	}
	// The name travels in the payload: the daemon removes a scratch
	// domain's project root after the row is gone.
	var name string
	_ = s.st.DB().QueryRowContext(ctx, `SELECT name FROM domain WHERE id=?`, id).Scan(&name)
	// project_squad and connection have no FK to domain (they are both
	// association tables, not children), so deleting the project row alone
	// would leave rows pointing at an ID that no longer exists. That is not
	// just stale data: SquadService.Delete refuses to delete a squad while
	// any project_squad row exists, and the project page that could remove it
	// is gone. Clean both here, in one transaction with the project row.
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete domain: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_squad WHERE project_id=?`, id); err != nil {
		return fmt.Errorf("delete domain: project memberships: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM connection WHERE project_id=?`, id); err != nil {
		return fmt.Errorf("delete domain: connections: %w", err)
	}
	// Project-level derived state: promoted asset versions and frozen
	// artifact snapshots are keyed by domain and have no FK (artifacts must
	// outlive goal cleanup). Delete them with the project so a recreated
	// project can never inherit stale rows.
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_asset_version WHERE project_id=?`, id); err != nil {
		return fmt.Errorf("delete domain: asset versions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_artifact WHERE project_id=?`, id); err != nil {
		return fmt.Errorf("delete domain: artifacts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM domain WHERE id=?`, id); err != nil {
		return fmt.Errorf("delete domain: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete domain: commit: %w", err)
	}
	s.bus.Publish(ctx, events.Event{Topic: "domain:deleted", Payload: map[string]string{"id": id, "name": name}})
	return nil
}

// validateIssueTracking validates the M4-B issue-tracking configuration
// (shared by Create and Update): a repo AND an assignee must come together,
// the platform token is required, the provider is github|gitcode, and the
// assignee may be an agent or a squad.
// deriveIssueSource infers the issue tracker identity (owner/repo +
// provider) from the repo URL: https://gitcode.com/workloop/test-repo.git →
// ("workloop/test-repo", "gitcode"). Handles https/http and ssh shapes.
func deriveIssueSource(gitURL string) (ownerRepo, provider string) {
	u := strings.TrimSpace(gitURL)
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	if i := strings.Index(u, "@"); i >= 0 { // git@host:owner/repo.git
		u = strings.Replace(u[i+1:], ":", "/", 1)
	}
	u = strings.TrimSuffix(u, ".git")
	parts := strings.Split(strings.Trim(u, "/"), "/")
	if len(parts) < 3 {
		return "", ""
	}
	host, owner, repo := parts[0], parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || repo == "" {
		return "", ""
	}
	switch {
	case strings.Contains(host, "gitcode"):
		provider = "gitcode"
	case strings.Contains(host, "github"):
		provider = "github"
	}
	return owner + "/" + repo, provider
}

func (s *DomainService) validateIssueTracking(ctx context.Context, d *Domain) error {
	if d.Type == "scratch" && (d.IssueRepo != "" || d.IssueAssignee != "" || d.PullAssignee != "") {
		return NewValidationError("issue tracking needs a repository — not available on a scratch domain")
	}
	if d.IssueAssignee != "" {
		// The ASSIGNEE is the opt-in switch: issue_repo is derived from the
		// repo URL (or corrected explicitly), so a repo domain always has
		// one — only a missing assignee-side pair is an error.
		if d.IssueRepo == "" {
			return NewValidationError("issue tracking needs an issue_repo (derivable from git_url)")
		}
		if d.GitCredentials == "" {
			return NewValidationError("issue tracking needs git_credentials (the platform token)")
		}
		if d.IssueProvider == "" {
			d.IssueProvider = "github"
		}
		if d.IssueProvider != "github" && d.IssueProvider != "gitcode" {
			return NewValidationError("issue_provider must be github or gitcode")
		}
		if d.IssueAssigneeType == "" {
			d.IssueAssigneeType = "agent"
		}
		switch d.IssueAssigneeType {
		case "agent":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM agent WHERE id=?`, d.IssueAssignee, "issue assignee"); err != nil {
				return err
			}
		case "squad":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM squad WHERE id=?`, d.IssueAssignee, "issue assignee squad"); err != nil {
				return err
			}
		default:
			return NewValidationError("issue_assignee_type must be agent or squad")
		}
	}
	// M4-B PR pull: mirrors the issue-tracking validation — the PR handler
	// reuses the issue tracking's repo/provider (one repo, one tracking
	// config), only the assignee side is new ('' = don't pull PRs).
	if d.PullAssignee != "" {
		if d.IssueRepo == "" {
			return NewValidationError("PR pulling needs a repository (derivable from git_url)")
		}
		if d.GitCredentials == "" {
			return NewValidationError("PR pulling needs git_credentials (the platform token)")
		}
		if d.IssueProvider == "" {
			d.IssueProvider = "github"
		}
		if d.IssueProvider != "github" && d.IssueProvider != "gitcode" {
			return NewValidationError("issue_provider must be github or gitcode")
		}
		if d.PullAssigneeType == "" {
			d.PullAssigneeType = "agent"
		}
		switch d.PullAssigneeType {
		case "agent":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM agent WHERE id=?`, d.PullAssignee, "PR assignee"); err != nil {
				return err
			}
		case "squad":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM squad WHERE id=?`, d.PullAssignee, "PR assignee squad"); err != nil {
				return err
			}
		default:
			return NewValidationError("pull_assignee_type must be agent or squad")
		}
	}
	return nil
}

// Update edits a domain's mutable configuration — the issue handler can be
// changed after creation (e.g. a single agent → a squad, the whole point of
// the edit path).
func (s *DomainService) Update(ctx context.Context, id string, d Domain) (*Domain, error) {
	domainScratchMu.Lock()
	defer domainScratchMu.Unlock()
	// The edit path never changes type — repo/scratch is fixed at creation.
	// Fetching the old domain both checks existence and yields the DB's real
	// type for validation. The frontend edit form omits type, so the decoded
	// d.Type is "" and the scratch guard in validateIssueTracking would never
	// fire against that empty value — letting a scratch domain silently absorb
	// issue tracking config (a type ↔ capability contradiction). Overlaying the
	// real type makes the guard evaluate against the true domain type.
	old, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.Type != "" && d.Type != old.Type {
		return nil, NewValidationError("domain type cannot be changed after creation (repo ↔ scratch is not supported)")
	}
	d.Type = old.Type
	d.ID = old.ID
	// Name: the edit form may rename a domain. An EMPTY incoming name means
	// "unchanged" (partial Domains built elsewhere never blank the row); a
	// non-empty name must stay unique — the UNIQUE constraint is enforced on
	// UPDATE and surfaces Create's coded duplicate-name error.
	if d.Name == "" {
		d.Name = old.Name
	}
	if err := s.validateScratchRootUnique(ctx, old.ID, d.Name, d.Type); err != nil {
		return nil, err
	}
	// Acceptance level round-trips like webhook_secret: an EMPTY incoming
	// value means "unchanged", never "clear" — an unrelated edit must not
	// silently reset the project's 验收级别. Clearing back to 待定 is the
	// explicit SetAcceptanceLevel endpoint's job.
	if d.AcceptanceLevel == "" {
		d.AcceptanceLevel = old.AcceptanceLevel
	}
	if err := validateAcceptanceLevel(d.AcceptanceLevel); err != nil {
		return nil, err
	}
	// Webhook secret round-trips through Update, but an EMPTY incoming value
	// means "unchanged", never "clear": the edit form and the template apply
	// path build partial Domains that do not carry webhook_secret, so treating
	// '' as clear would silently drop a repo-level secret on every unrelated
	// edit (the domain would fall back to the platform secret without anyone
	// asking). Setting a non-empty value works normally.
	if d.WebhookSecret == "" {
		d.WebhookSecret = old.WebhookSecret
	}
	// Materials belong to the project type/apply path, not the generic edit
	// form (which cannot express them). A nil incoming value means
	// "unchanged"; a repo domain must never gain materials.
	if d.Materials == nil {
		d.Materials = old.Materials
	}
	materials, err := validateDomainMaterials(d.Type, d.Materials)
	if err != nil {
		return nil, err
	}
	d.Materials = materials
	materialsJSON, err := encodeDomainMaterials(d.Materials)
	if err != nil {
		return nil, err
	}
	// Issue/PR routing is owned by the explicit SetAssignees endpoint (the
	// project "接入" tab). The generic edit form round-trips the values it was
	// given, but a repo edit must never silently re-route work — and it must
	// not be blocked just because a webhook-only project has no polling token.
	// Preserve the stored routing, skip the token-requiring check, and run the
	// routing-shape check instead.
	d.IssueAssignee = old.IssueAssignee
	d.IssueAssigneeType = old.IssueAssigneeType
	d.IssueProvider = old.IssueProvider
	d.PullAssignee = old.PullAssignee
	d.PullAssigneeType = old.PullAssigneeType
	if err := s.validateAssigneeRouting(ctx, &d); err != nil {
		return nil, err
	}
	_, err = s.st.DB().ExecContext(ctx,
		`UPDATE domain SET name=?, git_url=?, default_branch=?, git_identity=?, git_credentials=?, issue_repo=?, issue_assignee=?, issue_assignee_type=?, issue_provider=?, pull_assignee=?, pull_assignee_type=?, webhook_secret=?, acceptance_level=?, materials=? WHERE id=?`,
		d.Name, d.GitURL, d.DefaultBranch, d.GitIdentity, d.GitCredentials, d.IssueRepo, d.IssueAssignee, d.IssueAssigneeType, d.IssueProvider, d.PullAssignee, d.PullAssigneeType, d.WebhookSecret, d.AcceptanceLevel, materialsJSON, id)
	if err != nil {
		if ve := dupNameCodedError(err, CodeDomainNameExists, "domain", d.Name); ve != nil {
			return nil, ve
		}
		return nil, fmt.Errorf("update domain: %w", err)
	}
	return s.Get(ctx, id)
}

// SetAcceptanceLevel is the explicit endpoint for the project-level acceptance
// mode (验收级别). Unlike Update — where an empty value means "unchanged" —
// this path can clear the level back to "" (待定/未设置); it is the ONLY way
// to unset it. A missing domain reports ErrNotFound (the UPDATE's
// RowsAffected==0). Values are validated before the write.
func (s *DomainService) SetAcceptanceLevel(ctx context.Context, id, level string) (*Domain, error) {
	if err := validateAcceptanceLevel(level); err != nil {
		return nil, err
	}
	// D4 (RSI-SCOPE-2026-12): promoting a project to hootl removes the human
	// checkpoint it promised when the current work was created. That promise
	// cannot be revoked under running work — finish or cancel first. The
	// opposite direction (hootl→hitl) tightens, so it always passes.
	//
	// The read, the count and the write run in ONE transaction: with a single
	// sqlite connection a check outside the write would still let a concurrent
	// create slip a fresh hitl goal in between, which is exactly the window
	// this guard exists to close.
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("set domain acceptance level: %w", err)
	}
	defer tx.Rollback()
	var stored string
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(acceptance_level,'') FROM domain WHERE id=?`, id).Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load domain acceptance level: %w", err)
	}
	if level == AcceptanceHOOTL && EffectiveAcceptanceLevel(stored) != AcceptanceHOOTL {
		var inFlight int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM goal WHERE project_id=? AND status NOT IN ('done','failed','cancelled')`,
			id).Scan(&inFlight); err != nil {
			return nil, fmt.Errorf("count in-flight goals: %w", err)
		}
		if inFlight > 0 {
			return nil, NewValidationError(fmt.Sprintf(
				"cannot switch the project to hootl while %d goal(s) are still in flight: finish or cancel them first — they were created under a human-reviewed commitment",
				inFlight))
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE domain SET acceptance_level=? WHERE id=?`, level, id)
	if err != nil {
		return nil, fmt.Errorf("set domain acceptance level: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("set domain acceptance level: %w", err)
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("set domain acceptance level: %w", err)
	}
	return s.Get(ctx, id)
}

// WebhookDelivery is one row of the inbound-delivery log (webhook_delivery) —
// the ground truth for the setup panel's "did the host actually deliver?".
type WebhookDelivery struct {
	Event      string `json:"event"`
	Action     string `json:"action"`
	Repo       string `json:"repo"`
	OK         bool   `json:"ok"`
	Error      string `json:"error"`
	ReceivedAt string `json:"received_at"`
}

// ListWebhookDeliveries returns a domain's most recent deliveries, newest
// first (the panel shows the last 20). Always a non-nil slice.
func (s *DomainService) ListWebhookDeliveries(ctx context.Context, projectID string, limit int) ([]WebhookDelivery, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT event, action, repo, ok, COALESCE(error,''), received_at
		   FROM webhook_delivery WHERE project_id=?
		  ORDER BY received_at DESC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("list webhook deliveries: %w", err)
	}
	defer rows.Close()
	out := []WebhookDelivery{}
	for rows.Next() {
		var d WebhookDelivery
		var ok int
		if err := rows.Scan(&d.Event, &d.Action, &d.Repo, &ok, &d.Error, &d.ReceivedAt); err != nil {
			return nil, fmt.Errorf("scan webhook delivery: %w", err)
		}
		d.OK = ok != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetAssignees edits ONLY the four routing fields (issue/PR assignee + type)
// and deliberately skips the git-connectivity gate that updateDomain enforces.
// It also does not require git_credentials: a project can receive webhook
// events without a polling token. Assignee existence/shape is still checked.
func (s *DomainService) SetAssignees(ctx context.Context, id, issueAssignee, issueAssigneeType, pullAssignee, pullAssigneeType string) (*Domain, error) {
	d, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// Connections own issue/PR routing for this repo: the poller skips any
	// domain that has one, and legacy webhook dispatch no-ops. Reject a
	// non-empty legacy assignee instead of silently storing a value that
	// nothing will ever act on.
	var connCount int
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM connection WHERE project_id=?`, id).Scan(&connCount); err != nil {
		return nil, fmt.Errorf("count domain connections: %w", err)
	}
	if connCount > 0 && (issueAssignee != "" || pullAssignee != "") {
		return nil, NewValidationError("该仓库已有旧的小队级仓库连接接管 issue/PR 路由；请先在项目的「接入」页移除旧连接，再配置项目级派发")
	}
	d.IssueAssignee = issueAssignee
	d.IssueAssigneeType = issueAssigneeType
	d.PullAssignee = pullAssignee
	d.PullAssigneeType = pullAssigneeType
	if d.IssueAssigneeType == "" {
		d.IssueAssigneeType = "agent"
	}
	if d.PullAssigneeType == "" {
		d.PullAssigneeType = "agent"
	}
	// Types are checked even when the assignee is empty: a bogus type with no
	// assignee must still be a 400, not a silently stored value.
	if d.IssueAssigneeType != "agent" && d.IssueAssigneeType != "squad" {
		return nil, NewValidationError("issue_assignee_type must be agent or squad")
	}
	if d.PullAssigneeType != "agent" && d.PullAssigneeType != "squad" {
		return nil, NewValidationError("pull_assignee_type must be agent or squad")
	}
	if err := s.validateAssigneeRouting(ctx, d); err != nil {
		return nil, err
	}
	if _, err := s.st.DB().ExecContext(ctx,
		`UPDATE domain SET issue_assignee=?, issue_assignee_type=?, pull_assignee=?, pull_assignee_type=? WHERE id=?`,
		d.IssueAssignee, d.IssueAssigneeType, d.PullAssignee, d.PullAssigneeType, id); err != nil {
		return nil, fmt.Errorf("set domain assignees: %w", err)
	}
	return s.Get(ctx, id)
}

// validateAssigneeRouting checks the routing shape only: the repo must exist
// and the assignee must be a real agent/squad. It deliberately does NOT require
// git_credentials — webhook deliveries can create goals without a polling
// token, and routing should not be blocked by a missing platform token.
func (s *DomainService) validateAssigneeRouting(ctx context.Context, d *Domain) error {
	if d.Type == "scratch" && (d.IssueRepo != "" || d.IssueAssignee != "" || d.PullAssignee != "") {
		return NewValidationError("issue tracking needs a repository — not available on a scratch domain")
	}
	if d.IssueAssignee != "" {
		if d.IssueRepo == "" {
			return NewValidationError("issue tracking needs an issue_repo (derivable from git_url)")
		}
		if d.IssueProvider == "" {
			d.IssueProvider = "github"
		}
		if d.IssueProvider != "github" && d.IssueProvider != "gitcode" {
			return NewValidationError("issue_provider must be github or gitcode")
		}
		if d.IssueAssigneeType == "" {
			d.IssueAssigneeType = "agent"
		}
		switch d.IssueAssigneeType {
		case "agent":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM agent WHERE id=?`, d.IssueAssignee, "issue assignee"); err != nil {
				return err
			}
		case "squad":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM squad WHERE id=?`, d.IssueAssignee, "issue assignee squad"); err != nil {
				return err
			}
		default:
			return NewValidationError("issue_assignee_type must be agent or squad")
		}
	}
	if d.PullAssignee != "" {
		if d.IssueRepo == "" {
			return NewValidationError("PR pulling needs a repository (derivable from git_url)")
		}
		if d.IssueProvider == "" {
			d.IssueProvider = "github"
		}
		if d.IssueProvider != "github" && d.IssueProvider != "gitcode" {
			return NewValidationError("issue_provider must be github or gitcode")
		}
		if d.PullAssigneeType == "" {
			d.PullAssigneeType = "agent"
		}
		switch d.PullAssigneeType {
		case "agent":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM agent WHERE id=?`, d.PullAssignee, "PR assignee"); err != nil {
				return err
			}
		case "squad":
			if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM squad WHERE id=?`, d.PullAssignee, "PR assignee squad"); err != nil {
				return err
			}
		default:
			return NewValidationError("pull_assignee_type must be agent or squad")
		}
	}
	return nil
}

// SetWebhookSecret sets or clears the repo-level webhook secret. Values are
// only trimmed; an empty (or whitespace-only) secret clears it so verification
// falls back to the platform-level platform.webhook_secret. A missing domain
// reports ErrNotFound.
func (s *DomainService) SetWebhookSecret(ctx context.Context, id, secret string) (*Domain, error) {
	secret = strings.TrimSpace(secret)
	res, err := s.st.DB().ExecContext(ctx,
		`UPDATE domain SET webhook_secret=? WHERE id=?`, secret, id)
	if err != nil {
		return nil, fmt.Errorf("set webhook secret: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("set webhook secret: %w", err)
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, id)
}
