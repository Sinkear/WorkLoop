// Project inputs for scratch runs: materials (read-only, pinned source) and
// assets (project-durable, promoted).
//
// Layering (the hierarchy the agent works inside):
//
//	runs/scratch/<project>/
//	  materials/versions/<key>/   immutable copies of the pinned source
//	  materials/current -> versions/<key>
//	  assets/versions/<n>/        immutable promoted asset snapshots
//	  assets/current -> versions/<n>
//	  goals/<goalID>/
//	    .workloop-inputs.json     pinned versions this goal started from
//	    work/                     the only writable sandbox
//	      materials -> ../../materials/versions/<key>
//	      assets    -> ../../assets/versions/<n>
//	      outputs/ ...
//
// A goal pins its input versions at first run: a later project ref change or a
// promotion does NOT mutate an in-flight goal's inputs. Nothing is ever pushed
// back to the source repo.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sinkear/workloop/internal/gitutil"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
)

const (
	materialsSourceMarker = ".workloop-materials.json"
	goalInputsMarker      = ".workloop-inputs.json"
	projectOwnerMarker    = ".workloop-project-id"
)

var fullSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ensureProjectOwner writes/verifies the immutable project-id marker at the
// project root. A copied or stale tree with another owner is refused.
func ensureProjectOwner(projectRoot, projectID string) error {
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		return fmt.Errorf("inputs: create project root: %w", err)
	}
	path := filepath.Join(projectRoot, projectOwnerMarker)
	if b, err := os.ReadFile(path); err == nil {
		if got := strings.TrimSpace(string(b)); got != projectID {
			return fmt.Errorf("inputs: project root belongs to %q, not %q", got, projectID)
		}
		return nil
	}
	tmp := path + ".tmp-" + uniqueSuffix()
	if err := os.WriteFile(tmp, []byte(projectID), 0o644); err != nil {
		return fmt.Errorf("inputs: write project owner: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("inputs: publish project owner: %w", err)
	}
	return nil
}

// projectInputs is the goal's pinned view of project-level inputs.
type projectInputs struct {
	MaterialsDir string // absolute version dir ('' = the project has no materials)
	MaterialsKey string
	MaterialsSHA string
	AssetsDir    string // absolute version dir
	AssetsVer    int
}

// prepareProjectInputs resolves (and pins on first run) the material and asset
// versions the goal works from. The fetch/copy happens only when the project
// has no version yet; every subsequent run reuses the pinned directories.
func prepareProjectInputs(ctx context.Context, p link.RunDispatchParams) (*projectInputs, error) {
	if p.GoalID == "" || p.ProjectID == "" || p.DomainName == "" {
		return nil, fmt.Errorf("inputs: run has no goal/project identity")
	}
	project := paths.ScratchDomain(p.ProjectID)
	goalRoot := paths.ScratchGoal(p.ProjectID, p.GoalID)
	if err := os.MkdirAll(goalRoot, 0o755); err != nil {
		return nil, fmt.Errorf("inputs: create goal root: %w", err)
	}
	if err := ensureProjectOwner(project, p.ProjectID); err != nil {
		return nil, err
	}
	in := &projectInputs{}

	if p.Materials != nil && strings.TrimSpace(p.Materials.GitURL) != "" {
		dir, key, sha, err := pinGoalMaterials(ctx, p, goalRoot)
		if err != nil {
			return nil, err
		}
		in.MaterialsDir, in.MaterialsKey, in.MaterialsSHA = dir, key, sha
	}
	assetsDir, assetsVer, err := pinGoalAssets(p.ProjectID, goalRoot, p.ProjectAssetsVersion, p.ProjectAssetsPinned)
	if err != nil {
		return nil, err
	}
	in.AssetsDir, in.AssetsVer = assetsDir, assetsVer
	if err := writeGoalInputsMarker(goalRoot, in); err != nil {
		return nil, err
	}
	return in, nil
}

// pinGoalMaterials returns the goal's pinned materials version, materializing
// the project-level version first when this goal (or the project) has none.
func pinGoalMaterials(ctx context.Context, p link.RunDispatchParams, goalRoot string) (dir, key, sha string, err error) {
	matsRoot := paths.ScratchProjectMaterials(p.ProjectID)
	projectMarker := filepath.Join(matsRoot, materialsSourceMarker)
	goalMarker := filepath.Join(goalRoot, materialsSourceMarker)
	// The goal marker is the authority for an in-flight goal: a project ref /
	// URL edit (or a retry/sub-goal after that edit) must not move its inputs.
	// It is accepted whenever its pinned dir is an existing version under this
	// project's materials tree; the current dispatch config is not consulted.
	if v, rerr := readMaterialMarker(goalMarker); rerr == nil && v.Dir != "" && materialVersionDirValid(matsRoot, v.Dir) {
		if v.Key == "" {
			v.Key = filepath.Base(v.Dir)
		}
		scrubMaterialMarker(&v)
		scrubProjectMarker(projectMarker)
		return writeGoalMaterialPin(goalMarker, v)
	}
	ref := strings.TrimSpace(p.Materials.Ref)
	if ref == "" {
		ref = "main"
	}
	sub := strings.Trim(strings.TrimSpace(p.Materials.Path), "/")
	urlHash := hashURL(p.Materials.GitURL)
	if strings.Contains(sub, "..") {
		return "", "", "", fmt.Errorf("inputs: invalid materials path %q", p.Materials.Path)
	}
	for _, part := range strings.Split(sub, "/") {
		if part == ".git" {
			return "", "", "", fmt.Errorf("inputs: materials.path must not include .git")
		}
	}
	if v, err := readMaterialMarker(projectMarker); err == nil && v.Ref == ref && v.Path == sub {
		// Legacy markers predate url_hash: their git_url field still holds the
		// raw URL. Match it once, then rewrite the marker sanitized so the
		// credential is never persisted again and the pinned version does not
		// silently move to the current branch tip.
		if v.URLHash == urlHash || (v.URLHash == "" && v.DisplayURL == p.Materials.GitURL) {
			if info, serr := os.Stat(v.Dir); serr == nil && info.IsDir() {
				v.DisplayURL = gitutil.SanitizeURL(p.Materials.GitURL)
				v.URLHash = urlHash
				if err := writeMaterialMarker(projectMarker, v); err != nil {
					return "", "", "", err
				}
				return writeGoalMaterialPin(goalMarker, v)
			}
		}
	}

	url := gitutil.CloneURL(p.Materials.GitURL, p.GitCredentials)
	cacheKey := hashMaterialsKey(p.Materials.GitURL, ref)
	cache := paths.MaterialsCache(cacheKey)
	// Fetch + copy run under the SAME cache lock: releasing it after checkout
	// would let another run fetch a different commit into the worktree before
	// this run has finished copying it.
	var versionDir, resolved string
	err = withFileLock(cache+".lock", func() error {
		var e error
		resolved, e = ensureMaterialsCacheLocked(ctx, cache, url, ref)
		if e != nil {
			return fmt.Errorf("fetch %s@%s: %w", gitutil.SanitizeURL(p.Materials.GitURL), ref, e)
		}
		// The version identity includes the declared subtree: the checkout cache
		// is shared by URL/ref, but two paths at the same URL/ref must never
		// share one version dir.
		key = hashMaterialsVersion(p.Materials.GitURL, ref, sub)[:8] + "-" + resolved[:12]
		versionDir = filepath.Join(matsRoot, "versions", key)
		if info, serr := os.Stat(versionDir); serr == nil && info.IsDir() {
			return nil
		}
		if err := os.MkdirAll(filepath.Join(matsRoot, "versions"), 0o755); err != nil {
			return fmt.Errorf("create materials versions: %w", err)
		}
		tmp := versionDir + ".tmp-" + uniqueSuffix()
		_ = os.RemoveAll(tmp)
		src, dst := cache, tmp
		if sub != "" {
			src = filepath.Join(cache, sub)
			dst = filepath.Join(tmp, sub)
		}
		if err := copyMaterialsTree(src, dst); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("copy %s: %w", sub, err)
		}
		if err := os.Rename(tmp, versionDir); err != nil {
			_ = os.RemoveAll(tmp)
			if info, serr := os.Stat(versionDir); serr != nil || !info.IsDir() {
				return fmt.Errorf("publish materials version: %w", err)
			}
		}
		markMaterialsReadOnly(versionDir)
		return nil
	})
	if err != nil {
		return "", "", "", fmt.Errorf("inputs: %w", err)
	}
	if err := updateCurrentSymlink(matsRoot, filepath.Join("versions", key)); err != nil {
		return "", "", "", err
	}
	v := materialMarker{DisplayURL: gitutil.SanitizeURL(p.Materials.GitURL), URLHash: urlHash, Ref: ref, Path: sub, Dir: versionDir, Key: key, SHA: resolved}
	if err := writeMaterialMarker(projectMarker, v); err != nil {
		return "", "", "", err
	}
	return writeGoalMaterialPin(goalMarker, v)
}

// materialVersionDirValid accepts only an existing version directory inside
// this project's materials/versions tree.
func materialVersionDirValid(matsRoot, dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	versions := filepath.Join(matsRoot, "versions")
	rel, err := filepath.Rel(versions, filepath.Clean(dir))
	if err != nil || filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	realVersions, verr := filepath.EvalSymlinks(versions)
	if verr != nil {
		realVersions = filepath.Clean(versions)
	}
	realDir, derr := filepath.EvalSymlinks(dir)
	if derr != nil {
		return false
	}
	realVersions = filepath.Clean(realVersions)
	realDir = filepath.Clean(realDir)
	return realDir == realVersions || strings.HasPrefix(realDir, realVersions+string(os.PathSeparator))
}

// scrubMaterialMarker removes any embedded credential from a marker and
// derives url_hash from the ORIGINAL (possibly raw) display value.
func scrubMaterialMarker(v *materialMarker) {
	raw := v.DisplayURL
	v.DisplayURL = gitutil.SanitizeURL(raw)
	if v.URLHash == "" && raw != "" {
		v.URLHash = hashURL(raw)
	}
}

// scrubProjectMarker upgrades a legacy project marker in place without
// replacing its own pinned version with the goal's older pin.
func scrubProjectMarker(path string) {
	if v, err := readMaterialMarker(path); err == nil {
		scrubMaterialMarker(&v)
		_ = writeMaterialMarker(path, v)
	}
}

func writeGoalMaterialPin(path string, v materialMarker) (dir, key, sha string, err error) {
	if err := writeMaterialMarker(path, v); err != nil {
		return "", "", "", err
	}
	return v.Dir, v.Key, v.SHA, nil
}

// pinGoalAssets returns the goal's pinned asset version. Version 0 is the
// empty baseline; promotions create immutable versions under assets/versions.
func pinGoalAssets(projectID, goalRoot string, dispatchVersion int, pinned bool) (dir string, version int, err error) {
	goalMarker := filepath.Join(goalRoot, "assets-version")
	if raw, err := os.ReadFile(goalMarker); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			d := filepath.Join(paths.ScratchProjectAssets(projectID), "versions", strconv.Itoa(n))
			if info, serr := os.Stat(d); serr == nil && info.IsDir() {
				return d, n, nil
			}
		}
	}
	v := dispatchVersion
	if !pinned {
		// A new CLI paired with an older daemon cannot know the recorded max;
		// fall back to the filesystem current pointer rather than pinning v0.
		var cerr error
		v, _, cerr = currentAssetsVersion(paths.ScratchProjectAssets(projectID))
		if cerr != nil {
			return "", 0, cerr
		}
	}
	dir = filepath.Join(paths.ScratchProjectAssets(projectID), "versions", strconv.Itoa(v))
	if _, serr := os.Stat(dir); serr != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", 0, fmt.Errorf("inputs: create assets v%d: %w", v, err)
		}
		markMaterialsReadOnly(dir)
	}
	tmp := goalMarker + ".tmp-" + uniqueSuffix()
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(v)), 0o644); err != nil {
		return "", 0, fmt.Errorf("inputs: pin assets version: %w", err)
	}
	if err := os.Rename(tmp, goalMarker); err != nil {
		return "", 0, fmt.Errorf("inputs: pin assets version: %w", err)
	}
	return dir, v, nil
}

// currentAssetsVersion resolves <assets>/current, creating version 0 on first
// use. The returned directory is immutable.
func currentAssetsVersion(assetsRoot string) (int, string, error) {
	current := filepath.Join(assetsRoot, "current")
	if target, err := os.Readlink(current); err == nil {
		base := filepath.Base(target)
		if n, err := strconv.Atoi(base); err == nil {
			dir := filepath.Join(assetsRoot, "versions", base)
			if info, serr := os.Stat(dir); serr == nil && info.IsDir() {
				return n, dir, nil
			}
		}
	}
	base := filepath.Join(assetsRoot, "versions", "0")
	if err := os.MkdirAll(base, 0o755); err != nil {
		return 0, "", fmt.Errorf("inputs: create assets v0: %w", err)
	}
	markMaterialsReadOnly(base)
	if err := updateCurrentSymlink(assetsRoot, filepath.Join("versions", "0")); err != nil {
		return 0, "", err
	}
	return 0, base, nil
}

func updateCurrentSymlink(root, target string) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("inputs: create root: %w", err)
	}
	tmp := filepath.Join(root, ".current.tmp-"+uniqueSuffix())
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("inputs: link current: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(root, "current")); err != nil {
		return fmt.Errorf("inputs: switch current: %w", err)
	}
	return nil
}

// linkGoalInputs wires the goal sandbox to the pinned project versions. Every
// run (owner and sub-goal) sees the same relative paths: materials/, assets/.
func linkGoalInputs(workdir string, in *projectInputs) error {
	if in.MaterialsDir != "" {
		if err := replaceSymlink(workdir, "materials", in.MaterialsDir); err != nil {
			return err
		}
	}
	if err := replaceSymlink(workdir, "assets", in.AssetsDir); err != nil {
		return err
	}
	return nil
}

func replaceSymlink(workdir, name, target string) error {
	linkPath := filepath.Join(workdir, name)
	if info, err := os.Lstat(linkPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			// Never delete a real directory (agent output or an upgrading
			// workspace); a real file is equally not ours to replace.
			return fmt.Errorf("inputs: %s exists as a real path; refusing to replace it", name)
		}
		if err := os.Remove(linkPath); err != nil {
			return fmt.Errorf("inputs: clear old link %s: %w", name, err)
		}
	}
	rel, err := filepath.Rel(workdir, target)
	if err != nil {
		return fmt.Errorf("inputs: relative link %s: %w", name, err)
	}
	if err := os.Symlink(rel, linkPath); err != nil {
		return fmt.Errorf("inputs: link %s: %w", name, err)
	}
	return nil
}

func writeGoalInputsMarker(goalRoot string, in *projectInputs) error {
	body := map[string]any{
		"materials": map[string]string{"key": in.MaterialsKey, "sha": in.MaterialsSHA},
		"assets":    map[string]int{"version": in.AssetsVer},
	}
	b, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return fmt.Errorf("inputs: encode marker: %w", err)
	}
	path := filepath.Join(goalRoot, goalInputsMarker)
	tmp := path + ".tmp-" + uniqueSuffix()
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type materialMarker struct {
	// DisplayURL is sanitized; URLHash is the only comparison key, so an
	// embedded credential can never be persisted in a browsable marker.
	DisplayURL string `json:"git_url,omitempty"`
	URLHash    string `json:"url_hash,omitempty"`
	Ref        string `json:"ref"`
	Path       string `json:"path"`
	Dir        string `json:"dir"`
	Key        string `json:"key"`
	SHA        string `json:"sha"`
}

func readMaterialMarker(path string) (materialMarker, error) {
	var v materialMarker
	b, err := os.ReadFile(path)
	if err != nil {
		return v, err
	}
	return v, json.Unmarshal(b, &v)
}

func writeMaterialMarker(path string, v materialMarker) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("inputs: encode marker: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp-" + uniqueSuffix()
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// withFileLock serializes one materials cache across concurrent CLI runs on
// the same machine. Flock is released by the OS if the process dies.
func withFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

var tempSeq uint64

func uniqueSuffix() string {
	n := atomic.AddUint64(&tempSeq, 1)
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.FormatUint(n, 36)
}

func ensureMaterialsCacheLocked(ctx context.Context, cache, url, ref string) (string, error) {
	// The cache's .git/config must never keep a credentialed URL on disk.
	defer func() {
		_, _ = runGit(context.Background(), cache, "remote", "set-url", "origin", gitutil.SanitizeURL(url))
	}()
	if _, err := os.Stat(filepath.Join(cache, ".git")); err != nil {
		if err := os.RemoveAll(cache); err != nil {
			return "", err
		}
		if err := os.MkdirAll(cache, 0o755); err != nil {
			return "", err
		}
		if out, err := runGit(ctx, cache, "init", "-q"); err != nil {
			return "", fmt.Errorf("init: %v: %s", err, out)
		}
		if out, err := runGit(ctx, cache, "remote", "add", "origin", url); err != nil {
			return "", fmt.Errorf("remote add: %v: %s", err, sanitizeGitOut(out, url))
		}
	}
	if fullSHARe.MatchString(ref) {
		if out, err := runGit(ctx, cache, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil && strings.TrimSpace(out) == ref {
			return ref, nil
		}
	}
	// Credentials can rotate, and a tag/branch can move: refresh both.
	if out, err := runGit(ctx, cache, "remote", "set-url", "origin", url); err != nil {
		return "", fmt.Errorf("remote set-url: %v: %s", err, sanitizeGitOut(out, url))
	}
	if out, err := runGit(ctx, cache, "fetch", "--depth", "1", "origin", ref); err != nil {
		return "", fmt.Errorf("fetch: %v: %s", err, sanitizeGitOut(out, url))
	}
	if out, err := runGit(ctx, cache, "checkout", "-f", "--detach", "FETCH_HEAD"); err != nil {
		return "", fmt.Errorf("checkout: %v: %s", err, out)
	}
	out, err := runGit(ctx, cache, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("rev-parse: %v: %s", err, out)
	}
	return strings.TrimSpace(out), nil
}

// copyMaterialsTree copies src to dst, skipping the cache's top-level .git.
// Symlinks/sockets are skipped: materials must be plain files so the
// workspace reader cannot escape the goal root.
func copyMaterialsTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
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
		return os.WriteFile(dst, data, info.Mode().Perm()|0o400)
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm()|0o400)
	})
}

// markMaterialsReadOnly makes a version tree non-writable (dirs 0555, files
// 0444). Agents can still chmod if they try; this is a guard, not a sandbox.
// Project deletion chmods the tree back before removing it.
func markMaterialsReadOnly(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(path, info.Mode().Perm()&0o555|0o555)
			return nil
		}
		_ = os.Chmod(path, info.Mode().Perm()&0o555|0o444)
		return nil
	})
}

func hashMaterialsKey(url, ref string) string {
	sum := sha256.Sum256([]byte(url + "\x00" + ref))
	return hex.EncodeToString(sum[:])[:16]
}

func hashMaterialsVersion(url, ref, sub string) string {
	sum := sha256.Sum256([]byte(url + "\x00" + ref + "\x00" + sub))
	return hex.EncodeToString(sum[:])[:16]
}

func hashURL(url string) string {
	sum := sha256.Sum256([]byte(url))
	return hex.EncodeToString(sum[:])
}
