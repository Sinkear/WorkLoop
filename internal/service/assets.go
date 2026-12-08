package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/store"
)

// ProjectAssetVersion is one immutable promotion of a goal artifact into the
// project's durable assets. Versions are copy-on-write snapshots under
// assets/versions/<n>; `assets/current` points at the active one.
type ProjectAssetVersion struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	Version    int    `json:"version"`
	ArtifactID string `json:"artifact_id"`
	Path       string `json:"path"`
	Note       string `json:"note"`
	CreatedAt  string `json:"created_at"`
}

// AssetService promotes a goal's frozen artifact into project-level assets.
// A promotion is an explicit human act: the goal sandbox and its artifacts are
// immutable, and only this path changes what later goals inherit.
type AssetService struct {
	st *store.Store
	// Promotions are copy + symlink-switch operations on one project tree.
	// Process-local serialization is enough: there is exactly one daemon.
	mu sync.Mutex
}

func NewAssetService(st *store.Store) *AssetService {
	return &AssetService{st: st}
}

// Promote copies the artifact content into a NEW immutable asset version and
// makes it current. It returns the new version number.
func (s *AssetService) Promote(ctx context.Context, projectID, artifactID, targetPath, note string) (int, error) {
	projectID = strings.TrimSpace(projectID)
	artifactID = strings.TrimSpace(artifactID)
	if projectID == "" {
		return 0, NewFieldRequiredError("project id")
	}
	if artifactID == "" {
		return 0, NewFieldRequiredError("artifact id")
	}
	target, err := cleanAssetPath(targetPath)
	if err != nil {
		return 0, err
	}
	var name, typ string
	err = s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(name,''), COALESCE(type,'') FROM domain WHERE id=?`, projectID).
		Scan(&name, &typ)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("load asset project: %w", err)
	}
	if typ != "scratch" {
		return 0, ErrWorkspaceUnsupported
	}
	art, err := NewArtifactService(s.st).Get(ctx, artifactID)
	if err != nil {
		return 0, err
	}
	if art.ProjectID != projectID {
		return 0, NewValidationError("交付物不属于该项目")
	}
	data, err := art.Decode()
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	root := ScratchProjectAssetsDir(name)
	versions := filepath.Join(root, "versions")
	if err := os.MkdirAll(versions, 0o755); err != nil {
		return 0, fmt.Errorf("assets: create versions: %w", err)
	}
	// Derive the next version from BOTH the DB and the filesystem, so an
	// orphan version left by a crash is never reused (which would wedge every
	// later promotion on a non-empty destination).
	dbMax, fsMax, err := s.maxAssetVersion(ctx, projectID, root)
	if err != nil {
		return 0, err
	}
	// FS versions above the recorded maximum are crash or stale-deploy orphans:
	// they are quarantined, never used as the copy base. Current is aligned to
	// the recorded max before a new version is exposed.
	if err := quarantineAssetOrphans(root, dbMax); err != nil {
		return 0, err
	}
	if err := switchCurrent(root, dbMax); err != nil {
		return 0, err
	}
	currentDir := filepath.Join(versions, strconv.Itoa(dbMax))
	if info, serr := os.Stat(currentDir); serr != nil || !info.IsDir() {
		if err := os.MkdirAll(currentDir, 0o755); err != nil {
			return 0, fmt.Errorf("assets: create v%d: %w", dbMax, err)
		}
	}
	markAssetTreeReadOnly(currentDir)
	next := dbMax + 1
	_ = fsMax // only used to detect orphans; they are quarantined above
	tmp := filepath.Join(versions, ".tmp-"+strconv.Itoa(next)+"-"+uniqueSuffix())
	_ = os.RemoveAll(tmp)
	if err := copyAssetTree(currentDir, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("assets: copy v%d: %w", dbMax, err)
	}
	dst := filepath.Join(tmp, filepath.FromSlash(target))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("assets: write %s: %w", target, err)
	}
	final := filepath.Join(versions, strconv.Itoa(next))
	if err := os.Rename(tmp, final); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("assets: publish v%d: %w", next, err)
	}
	// Record the version BEFORE exposing it through current. If the record
	// fails, remove the directory so history and filesystem stay aligned.
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO project_asset_version (id,project_id,version,artifact_id,path,note,created_at)
		 VALUES (?,?,?,?,?,?,?)`,
		newID(), projectID, next, artifactID, target, strings.TrimSpace(note), now()); err != nil {
		removeAssetVersion(final)
		return 0, fmt.Errorf("assets: record v%d: %w", next, err)
	}
	markAssetTreeReadOnly(final)
	if err := switchCurrent(root, next); err != nil {
		// Roll the record back; the version dir is removed as well.
		_, _ = s.st.DB().ExecContext(ctx,
			`DELETE FROM project_asset_version WHERE project_id=? AND version=?`, projectID, next)
		removeAssetVersion(final)
		return 0, err
	}
	return next, nil
}

// maxAssetVersion reports the highest recorded version and the highest numeric
// directory. The DB is the copy base; the FS value is used only to choose a
// collision-free next number.
func (s *AssetService) maxAssetVersion(ctx context.Context, projectID, root string) (int, int, error) {
	var dbMax int
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version),0) FROM project_asset_version WHERE project_id=?`, projectID).Scan(&dbMax); err != nil {
		return 0, 0, fmt.Errorf("assets: current version: %w", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "versions"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, 0, fmt.Errorf("assets: scan versions: %w", err)
	}
	fsMax := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, err := strconv.Atoi(e.Name())
		if err == nil && n > fsMax {
			fsMax = n
		}
	}
	return dbMax, fsMax, nil
}

// quarantineAssetOrphans moves numeric version dirs above the recorded max
// into assets/quarantine. They have no DB history, so they must never become a
// copy base or current target.
func quarantineAssetOrphans(root string, dbMax int) error {
	versions := filepath.Join(root, "versions")
	entries, err := os.ReadDir(versions)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("assets: scan orphans: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, err := strconv.Atoi(e.Name())
		if err != nil || n <= dbMax {
			continue
		}
		qroot := filepath.Join(root, "quarantine")
		if err := os.MkdirAll(qroot, 0o755); err != nil {
			return fmt.Errorf("assets: create quarantine: %w", err)
		}
		dest := filepath.Join(qroot, strconv.Itoa(n)+"-"+uniqueSuffix())
		if err := os.Rename(filepath.Join(versions, e.Name()), dest); err != nil {
			return fmt.Errorf("assets: quarantine v%d: %w", n, err)
		}
	}
	return nil
}

func removeAssetVersion(dir string) {
	chmodAssetTreeWritable(dir)
	_ = os.RemoveAll(dir)
}

func chmodAssetTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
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

func uniqueSuffix() string {
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// ReconcileAll aligns each scratch project's assets/current with the recorded
// DB max and quarantines unrecorded orphan versions. Called on daemon boot so
// a crash between a version rename and its DB row cannot keep serving (or
// pinning) an unrecorded tree.
func (s *AssetService) ReconcileAll(ctx context.Context) error {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT id, name FROM domain WHERE type='scratch'`)
	if err != nil {
		return fmt.Errorf("assets: list projects: %w", err)
	}
	defer rows.Close()
	type proj struct{ id, name string }
	var projects []proj
	for rows.Next() {
		var p proj
		if err := rows.Scan(&p.id, &p.name); err != nil {
			return err
		}
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		dbMax, _, err := s.maxAssetVersion(ctx, p.id, ScratchProjectAssetsDir(p.name))
		if err != nil {
			return err
		}
		root := ScratchProjectAssetsDir(p.name)
		if err := quarantineAssetOrphans(root, dbMax); err != nil {
			return err
		}
		dir := filepath.Join(root, "versions", strconv.Itoa(dbMax))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		markAssetTreeReadOnly(dir)
		if err := switchCurrent(root, dbMax); err != nil {
			return err
		}
	}
	return nil
}

// CurrentVersion returns the active asset version (0 when nothing has ever
// been promoted).
func (s *AssetService) CurrentVersion(ctx context.Context, projectID string) (int, error) {
	var n int
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version),0) FROM project_asset_version WHERE project_id=?`, projectID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("assets: current version: %w", err)
	}
	return n, nil
}

// ListVersions returns the promotion history, newest first.
func (s *AssetService) ListVersions(ctx context.Context, projectID string) ([]ProjectAssetVersion, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,project_id,version,artifact_id,path,note,created_at
		 FROM project_asset_version WHERE project_id=? ORDER BY version DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("assets: list versions: %w", err)
	}
	defer rows.Close()
	out := []ProjectAssetVersion{}
	for rows.Next() {
		var v ProjectAssetVersion
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.Version, &v.ArtifactID, &v.Path, &v.Note, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// cleanAssetPath keeps promotion targets inside the asset tree and away from
// platform markers / the versions machinery.
func cleanAssetPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", NewFieldRequiredError("path")
	}
	if strings.Contains(raw, "\\") {
		return "", NewValidationError("资产路径必须使用 / 分隔")
	}
	if strings.HasPrefix(raw, "/") {
		return "", NewValidationError("资产路径必须是相对路径")
	}
	clean := path.Clean(raw)
	if path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", NewValidationError("资产路径不能跳出项目资产目录")
	}
	switch clean {
	case "current", "versions", "materials":
		return "", NewValidationError("资产路径不能占用保留目录")
	}
	if strings.HasPrefix(clean, "versions/") || strings.HasPrefix(clean, "materials/") {
		return "", NewValidationError("资产路径不能占用保留目录")
	}
	if strings.HasPrefix(path.Base(clean), ".workloop-") {
		return "", NewValidationError("资产路径不能使用平台保留文件名")
	}
	return clean, nil
}

// ensureCurrentAssets resolves assets/current, creating the empty v0 baseline
// on first use.
func ensureCurrentAssets(root string) (int, string, error) {
	current := filepath.Join(root, "current")
	if target, err := os.Readlink(current); err == nil {
		base := filepath.Base(target)
		if n, err := strconv.Atoi(base); err == nil {
			dir := filepath.Join(root, "versions", base)
			if info, serr := os.Stat(dir); serr == nil && info.IsDir() {
				return n, dir, nil
			}
		}
	}
	v0 := filepath.Join(root, "versions", "0")
	if err := os.MkdirAll(v0, 0o755); err != nil {
		return 0, "", fmt.Errorf("assets: create v0: %w", err)
	}
	markAssetTreeReadOnly(v0)
	if err := switchCurrent(root, 0); err != nil {
		return 0, "", err
	}
	return 0, v0, nil
}

func switchCurrent(root string, version int) error {
	tmp := filepath.Join(root, ".current.tmp-"+uniqueSuffix())
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("versions", strconv.Itoa(version)), tmp); err != nil {
		return fmt.Errorf("assets: link current: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(root, "current")); err != nil {
		return fmt.Errorf("assets: switch current: %w", err)
	}
	return nil
}

// markAssetTreeReadOnly makes a promoted asset version non-writable. The
// sandbox links to it, so an agent cannot mutate project state by writing
// through assets/ (it can still chmod deliberately; this is a guard).
func markAssetTreeReadOnly(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o555)
		} else {
			_ = os.Chmod(p, 0o444)
		}
		return nil
	})
}

// copyAssetTree copies regular files/dirs; symlinks and special files are
// rejected (assets are plain project documents).
func copyAssetTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.MkdirAll(dst, 0o755)
		}
		return err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("assets: symlink %s is not allowed", rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
