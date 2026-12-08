package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/store"
)

// ErrWorkspaceUnsupported means the project is a repo project: its durable
// work lives on git branches, not in a browsable directory. The workspace
// view is the scratch-project counterpart (materials/assets in, sandbox out)
// and is intentionally not a second view over the bare repo in v1.
var ErrWorkspaceUnsupported = errors.New("workspace view is only available for scratch projects")

// WorkspaceEntry is one file/dir row in a workspace listing.
type WorkspaceEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"` // relative to the listed root
	Dir        bool   `json:"dir"`
	Symlink    bool   `json:"symlink,omitempty"`
	Size       int64  `json:"size,omitempty"`
	ModifiedAt string `json:"modified_at,omitempty"`
}

// WorkspaceListing is one directory page.
type WorkspaceListing struct {
	Exists    bool             `json:"exists"`
	Path      string           `json:"path"` // relative path that was listed ("" = root)
	Entries   []WorkspaceEntry `json:"entries"`
	Truncated bool             `json:"truncated,omitempty"`
}

// WorkspaceFile is one file read result.
type WorkspaceFile struct {
	Path        string
	ContentType string
	Data        []byte
	ModifiedAt  string
}

// WorkspaceService reads the two scratch-project surfaces:
//
//	project root: materials/ (pinned inputs), assets/ (promoted, versioned),
//	              goals/ (each goal's record dir)
//	goal work:    the sandbox (materials/ + assets/ links, outputs/, sg/…)
//
// The directories are machine-side paths: in a single-machine deployment the
// daemon can read them directly. Remote-machine projects need an artifact/
// file-transfer channel (phase 2), so v1 returns Exists=false there.
type WorkspaceService struct {
	st *store.Store
}

func NewWorkspaceService(st *store.Store) *WorkspaceService {
	return &WorkspaceService{st: st}
}

// ProjectRoot resolves a scratch project's root and rejects repo projects.
func (s *WorkspaceService) ProjectRoot(ctx context.Context, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", NewFieldRequiredError("project id")
	}
	var typ string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(type,'') FROM domain WHERE id=?`, projectID).
		Scan(&typ)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load project workspace: %w", err)
	}
	if typ != "scratch" {
		return "", ErrWorkspaceUnsupported
	}
	root := ScratchDomainRoot(projectID)
	if info, err := os.Lstat(root); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return "", NewValidationError("项目工作区不是真实目录")
	}
	if err := verifyProjectOwner(root, projectID); err != nil {
		return "", err
	}
	return root, nil
}

// goalWorkRoot resolves the goal's sandbox plus the project-level input dirs
// its materials/assets links point at. Both must be readable through the
// workspace view even though they live outside the sandbox.
func (s *WorkspaceService) goalWorkRoot(ctx context.Context, goalID string) (string, []string, error) {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return "", nil, NewFieldRequiredError("goal id")
	}
	var projectID, domainType string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(d.id,''), COALESCE(d.type,'')
		 FROM goal g JOIN domain d ON d.id = g.project_id WHERE g.id=?`, goalID).
		Scan(&projectID, &domainType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, fmt.Errorf("load goal workspace: %w", err)
	}
	if domainType != "scratch" {
		return "", nil, ErrWorkspaceUnsupported
	}
	root := ScratchGoalWorkDir(projectID, goalID)
	projectRoot := ScratchDomainRoot(projectID)
	realProject, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		realProject = filepath.Clean(projectRoot)
	}
	// The sandbox itself must be a real directory at its canonical path. An
	// agent can write inside work/, so a replaced work/ (or goals/<id>)
	// symlink must not become an allowed read root.
	if err := verifyProjectOwner(projectRoot, projectID); err != nil {
		return "", nil, err
	}
	if info, lerr := os.Lstat(root); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", nil, NewValidationError("工作区沙箱不是真实目录")
		}
		realRoot, rerr := filepath.EvalSymlinks(root)
		wantRoot := filepath.Join(realProject, "goals", goalID, "work")
		if rerr != nil || filepath.Clean(realRoot) != filepath.Clean(wantRoot) {
			return "", nil, NewValidationError("工作区沙箱路径异常")
		}
	}
	allowed := []string{root}
	// The sandbox exposes materials/ and assets/ as links. Trust a link ONLY
	// when it resolves inside this project's own version trees; never use the
	// link target as an arbitrary read root.
	for _, name := range []string{"materials", "assets"} {
		real, lerr := filepath.EvalSymlinks(filepath.Join(root, name))
		if lerr != nil {
			continue
		}
		want := filepath.Join(realProject, name)
		if real == want || strings.HasPrefix(real, want+string(os.PathSeparator)) {
			allowed = append(allowed, real)
		}
	}
	return root, allowed, nil
}

// GoalRoot returns the goal's sandbox root (kept for callers that only need
// existence checks).
func (s *WorkspaceService) GoalRoot(ctx context.Context, goalID string) (string, error) {
	root, _, err := s.goalWorkRoot(ctx, goalID)
	return root, err
}

// ListGoal lists one directory page of a goal's sandbox.
func (s *WorkspaceService) ListGoal(ctx context.Context, goalID, relPath string, limit int) (*WorkspaceListing, error) {
	root, allowed, err := s.goalWorkRoot(ctx, goalID)
	if err != nil {
		return nil, err
	}
	return listInRoots(root, allowed, relPath, limit)
}

// ReadGoalFile reads one file from a goal's sandbox.
func (s *WorkspaceService) ReadGoalFile(ctx context.Context, goalID, relPath string, maxBytes int64) (*WorkspaceFile, error) {
	root, allowed, err := s.goalWorkRoot(ctx, goalID)
	if err != nil {
		return nil, err
	}
	return readInRoots(root, allowed, relPath, maxBytes)
}

// ListProject lists one directory page of the project root (materials/assets/
// goals).
func (s *WorkspaceService) ListProject(ctx context.Context, projectID, relPath string, limit int) (*WorkspaceListing, error) {
	root, err := s.ProjectRoot(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return listInRoots(root, []string{root}, relPath, limit)
}

// ReadProjectFile reads one file under the project root.
func (s *WorkspaceService) ReadProjectFile(ctx context.Context, projectID, relPath string, maxBytes int64) (*WorkspaceFile, error) {
	root, err := s.ProjectRoot(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return readInRoots(root, []string{root}, relPath, maxBytes)
}

func listInRoots(root string, allowed []string, relPath string, limit int) (*WorkspaceListing, error) {
	clean, err := cleanWorkspaceRel(relPath)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return &WorkspaceListing{Exists: false, Path: clean, Entries: []WorkspaceEntry{}}, nil
	}
	target := filepath.Join(root, clean)
	if err := ensureInsideAny(allowed, target); err != nil {
		return nil, err
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		return nil, NewValidationError("只能列出目录")
	}
	entries, err := os.ReadDir(target)
	if errors.Is(err, os.ErrNotExist) {
		return &WorkspaceListing{Exists: false, Path: clean, Entries: []WorkspaceEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read workspace: %w", err)
	}
	if limit <= 0 {
		limit = 500
	}
	out := &WorkspaceListing{Exists: true, Path: clean, Entries: make([]WorkspaceEntry, 0, len(entries))}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".workloop-") || strings.HasPrefix(name, ".current.tmp") {
			continue // platform markers, not user output
		}
		full := filepath.Join(target, name)
		info, statErr := os.Stat(full)
		if statErr != nil {
			continue // race with a running agent deleting the file
		}
		symlink := false
		if li, lerr := os.Lstat(full); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
			symlink = true
			if err := ensureInsideAny(allowed, full); err != nil {
				continue // a symlink escaping the allowed roots is not ours to show
			}
		}
		if len(out.Entries) >= limit {
			out.Truncated = true
			break
		}
		out.Entries = append(out.Entries, WorkspaceEntry{
			Name:       name,
			Path:       filepath.ToSlash(filepath.Join(clean, name)),
			Dir:        info.IsDir(),
			Symlink:    symlink,
			Size:       info.Size(),
			ModifiedAt: info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		if out.Entries[i].Dir != out.Entries[j].Dir {
			return out.Entries[i].Dir
		}
		return strings.ToLower(out.Entries[i].Name) < strings.ToLower(out.Entries[j].Name)
	})
	return out, nil
}

func readInRoots(root string, allowed []string, relPath string, maxBytes int64) (*WorkspaceFile, error) {
	clean, err := cleanWorkspaceRel(relPath)
	if err != nil {
		return nil, err
	}
	if clean == "" {
		return nil, NewValidationError("请选择一个文件")
	}
	for _, part := range strings.Split(clean, string(os.PathSeparator)) {
		if strings.HasPrefix(part, ".workloop-") || strings.HasPrefix(part, ".current.tmp") {
			return nil, NewValidationError("平台保留文件不可读取")
		}
	}
	target := filepath.Join(root, clean)
	if err := ensureInsideAny(allowed, target); err != nil {
		return nil, err
	}
	info, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("stat workspace file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, NewValidationError("只能读取普通文件")
	}
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	if info.Size() > maxBytes {
		return nil, NewValidationError(fmt.Sprintf("文件超过 %d KB，暂不支持在页面预览", maxBytes/1024))
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("read workspace file: %w", err)
	}
	contentType := mime.TypeByExtension(filepath.Ext(clean))
	if contentType == "" {
		if isLikelyText(data) {
			contentType = "text/plain; charset=utf-8"
		} else {
			contentType = "application/octet-stream"
		}
	}
	return &WorkspaceFile{
		Path:        filepath.ToSlash(clean),
		ContentType: contentType,
		Data:        data,
		ModifiedAt:  info.ModTime().UTC().Format(time.RFC3339),
	}, nil
}

// cleanWorkspaceRel normalizes a client-supplied relative path and rejects
// absolute paths / any attempt to leave the root lexically.
func cleanWorkspaceRel(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	rel = strings.TrimPrefix(rel, "/")
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || rel == "." {
		return "", nil
	}
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", NewValidationError("工作区路径不能跳出任务目录")
	}
	return clean, nil
}

// ensureInsideAny resolves symlinks (when the target exists) and checks the
// real path stays under one of the allowed roots. A lexical check alone would
// let `materials/../../..` or a crafted symlink escape.
func ensureInsideAny(roots []string, target string) error {
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		realTarget = target
	}
	realTarget = filepath.Clean(realTarget)
	for _, root := range roots {
		realRoot, rerr := filepath.EvalSymlinks(root)
		if rerr != nil {
			realRoot = root
		}
		realRoot = filepath.Clean(realRoot)
		if realTarget == realRoot || strings.HasPrefix(realTarget, realRoot+string(os.PathSeparator)) {
			return nil
		}
	}
	return NewValidationError("工作区路径不能跳出任务目录")
}

func isLikelyText(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	sample := data
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	for _, b := range sample {
		if b == 0 {
			return false
		}
	}
	return true
}

// verifyProjectOwner rejects a tree whose owner marker names another project.
// Missing markers are allowed (new root before first run / pre-migration).
func verifyProjectOwner(root, projectID string) error {
	b, err := os.ReadFile(filepath.Join(root, ".workloop-project-id"))
	if err != nil {
		return nil
	}
	if got := strings.TrimSpace(string(b)); got != projectID {
		return NewValidationError("项目工作区属于其它项目")
	}
	return nil
}
