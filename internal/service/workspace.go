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

// ErrWorkspaceUnsupported means the goal belongs to a repo project: its
// durable work lives on git branches, not in a browsable directory. The
// workspace view is the scratch-project counterpart (materials in, outputs
// out) and is intentionally not a second view over the bare repo in v1.
var ErrWorkspaceUnsupported = errors.New("workspace view is only available for scratch projects")

// WorkspaceEntry is one file/dir row in a goal workspace listing.
type WorkspaceEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"` // relative to the goal root
	Dir        bool   `json:"dir"`
	Symlink    bool   `json:"symlink,omitempty"`
	Size       int64  `json:"size,omitempty"`
	ModifiedAt string `json:"modified_at,omitempty"`
}

// WorkspaceListing is one directory page under a goal's workspace.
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

// WorkspaceService reads a scratch goal's persistent project directory. The
// directory is the machine-side path: in a single-machine deployment the
// daemon can read it directly. Remote-machine projects need an artifact/
// file-transfer channel (phase 2), so v1 returns Exists=false there.
type WorkspaceService struct {
	st *store.Store
}

func NewWorkspaceService(st *store.Store) *WorkspaceService {
	return &WorkspaceService{st: st}
}

// GoalRoot resolves a goal's workspace root. It rejects repo projects and
// unknown goals.
func (s *WorkspaceService) GoalRoot(ctx context.Context, goalID string) (string, error) {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return "", NewFieldRequiredError("goal id")
	}
	var domainName, domainType string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(d.name,''), COALESCE(d.type,'')
		 FROM goal g JOIN domain d ON d.id = g.domain_id WHERE g.id=?`, goalID).
		Scan(&domainName, &domainType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load goal workspace: %w", err)
	}
	if domainType != "scratch" {
		return "", ErrWorkspaceUnsupported
	}
	return ScratchGoalDir(domainName, goalID), nil
}

// List returns one directory page. relPath is relative to the goal root;
// "" = root. Missing directories are reported as Exists=false (a goal that
// has not run yet), never as an error.
func (s *WorkspaceService) List(ctx context.Context, goalID, relPath string, limit int) (*WorkspaceListing, error) {
	root, err := s.GoalRoot(ctx, goalID)
	if err != nil {
		return nil, err
	}
	clean, err := cleanWorkspaceRel(relPath)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return &WorkspaceListing{Exists: false, Path: clean, Entries: []WorkspaceEntry{}}, nil
	}
	target := filepath.Join(root, clean)
	if err := ensureInside(root, target); err != nil {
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
		if strings.HasPrefix(name, ".workloop-") {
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
			if err := ensureInside(root, full); err != nil {
				continue // a symlink escaping the goal root is not ours to show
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

// ReadFile reads one regular file from the goal workspace. Symlinks are
// resolved and must remain inside the goal root; size is capped so a runaway
// artifact cannot exhaust the HTTP layer.
func (s *WorkspaceService) ReadFile(ctx context.Context, goalID, relPath string, maxBytes int64) (*WorkspaceFile, error) {
	root, err := s.GoalRoot(ctx, goalID)
	if err != nil {
		return nil, err
	}
	clean, err := cleanWorkspaceRel(relPath)
	if err != nil {
		return nil, err
	}
	if clean == "" {
		return nil, NewValidationError("请选择一个文件")
	}
	target := filepath.Join(root, clean)
	if err := ensureInside(root, target); err != nil {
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
// absolute paths / any attempt to leave the goal root lexically.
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

// ensureInside resolves symlinks (when the target exists) and checks the real
// path stays under root. A lexical check alone would let `materials/../../..`
// or a crafted symlink escape.
func ensureInside(root, target string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		realTarget = target
	}
	rootClean := filepath.Clean(realRoot)
	targetClean := filepath.Clean(realTarget)
	if targetClean != rootClean && !strings.HasPrefix(targetClean, rootClean+string(os.PathSeparator)) {
		return NewValidationError("工作区路径不能跳出任务目录")
	}
	return nil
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
