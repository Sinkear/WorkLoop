// Materials materialization for scratch runs.
//
// A scratch project may point at a PINNED input source (a benchmark / case
// repo). The executor clones it into a machine-local cache and copies the
// configured subdirectory into the goal's persistent workspace under
// materials/. Nothing is ever committed or pushed back: materials are inputs,
// the workspace is the output. The source is marked read-only (files) so an
// agent cannot silently mutate the benchmark between turns.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Sinkear/workloop/internal/gitutil"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
)

// materialsSourceMarker records which (url, ref, resolved sha, path) the goal
// workspace was materialized from. A different value re-materializes.
const materialsSourceMarker = ".workloop-source"

var fullSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// materializeMaterials prepares <goalRoot>/materials for a scratch run and
// links the run's workdir to it. It returns the goal-level materials dir (for
// WORKLOOP_MATERIALS_DIR), or "" when the project declares no materials.
//
// The goal dir is shared by owner and sub-goal runs; the copy happens once
// per (url, ref, path, resolved sha) and sub-goals get a symlink into it.
func materializeMaterials(ctx context.Context, p link.RunDispatchParams, workdir string) (string, error) {
	if p.Materials == nil || strings.TrimSpace(p.Materials.GitURL) == "" {
		return "", nil
	}
	if p.GoalID == "" || p.DomainName == "" {
		return "", fmt.Errorf("materials: run has no goal/domain identity")
	}
	ref := strings.TrimSpace(p.Materials.Ref)
	if ref == "" {
		ref = "main"
	}
	sub := strings.Trim(strings.TrimSpace(p.Materials.Path), "/")
	if strings.Contains(sub, "..") {
		return "", fmt.Errorf("materials: invalid path %q", p.Materials.Path)
	}
	url := gitutil.CloneURL(p.Materials.GitURL, p.GitCredentials)

	cacheKey := hashMaterialsKey(p.Materials.GitURL, ref)
	cache := paths.MaterialsCache(cacheKey)

	goalRoot := paths.ScratchGoal(sanitizeName(p.DomainName), p.GoalID)
	goalMaterials := filepath.Join(goalRoot, "materials")
	markerPath := filepath.Join(goalMaterials, materialsSourceMarker)

	// The goal copy is the durable artifact; once it matches (url, ref,
	// path) there is nothing to fetch. This keeps the 7 sub-goal runs of a
	// workflow from re-cloning the same benchmark seven times.
	upToDate := false
	if current, err := os.ReadFile(markerPath); err == nil {
		lines := strings.Split(strings.TrimSpace(string(current)), "\n")
		if len(lines) == 3 && lines[0] == cacheKey && lines[2] == sub {
			upToDate = true
		}
	}
	if !upToDate {
		resolved, err := ensureMaterialsCache(ctx, cache, url, ref)
		if err != nil {
			return "", fmt.Errorf("materials: fetch %s@%s: %w", gitutil.SanitizeURL(p.Materials.GitURL), ref, err)
		}
		if err := os.RemoveAll(goalMaterials); err != nil {
			return "", fmt.Errorf("materials: reset workspace copy: %w", err)
		}
		src := cache
		dst := goalMaterials
		if sub != "" {
			src = filepath.Join(cache, sub)
			dst = filepath.Join(goalMaterials, sub)
		}
		if err := copyMaterialsTree(src, dst); err != nil {
			return "", fmt.Errorf("materials: copy %s: %w", sub, err)
		}
		if err := os.MkdirAll(goalMaterials, 0o755); err != nil {
			return "", fmt.Errorf("materials: create workspace dir: %w", err)
		}
		want := strings.Join([]string{cacheKey, resolved, sub}, "\n") + "\n"
		if err := os.WriteFile(markerPath, []byte(want), 0o644); err != nil {
			return "", fmt.Errorf("materials: write marker: %w", err)
		}
		markMaterialsReadOnly(goalMaterials)
	}

	// Sub-goal workdirs live under .../sg/<id>/; give each a symlink to the
	// goal-level materials so every run sees the same relative path.
	if filepath.Clean(workdir) != filepath.Clean(goalRoot) {
		linkPath := filepath.Join(workdir, "materials")
		if info, err := os.Lstat(linkPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
				if err := os.RemoveAll(linkPath); err != nil {
					return "", fmt.Errorf("materials: clear old link: %w", err)
				}
			}
		}
		rel, err := filepath.Rel(workdir, goalMaterials)
		if err != nil {
			return "", fmt.Errorf("materials: relative link path: %w", err)
		}
		if err := os.Symlink(rel, linkPath); err != nil {
			return "", fmt.Errorf("materials: link into workdir: %w", err)
		}
	}
	return goalMaterials, nil
}

// ensureMaterialsCache fetches (url, ref) into cache and returns the resolved
// commit SHA. A full SHA cache hit needs no network; a branch/tag is refreshed
// every run so a moved ref is observed (pin a tag/SHA for stable benchmarks).
func ensureMaterialsCache(ctx context.Context, cache, url, ref string) (string, error) {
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
		if rel == ".git" {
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

// markMaterialsReadOnly keeps files from being edited in place (directories
// stay writable so the next re-materialization can replace the tree). Agents
// can still chmod if they try; this is a guard, not a sandbox.
func markMaterialsReadOnly(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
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
