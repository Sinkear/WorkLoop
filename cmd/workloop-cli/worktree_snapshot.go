package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/link"
)

// Worktree snapshot (A-alternative + B, 决策 6-6 延伸 + 决策 4-4 revised):
// a forced handoff cuts the old owner's run BEFORE commitAndPush, so its
// uncommitted work stays in that (goal, agent)-keyed worktree while the
// successor checks out the branch HEAD in a different directory. This
// capture is the bridge: repo-relative path names + diff-stat numbers ONLY
// (never file contents, never the absolute workdir) ride the terminal report
// so the successor can see WHAT was in flight without editing the old
// workspace. Best-effort: any git failure is recorded in the snapshot and
// must never fail the run.
const (
	worktreeSnapshotDirtyLimit   = 40
	worktreeSnapshotChangedLimit = 20
	worktreeSnapshotErrorLimit   = 400
	worktreeSnapshotTimeout      = 5 * time.Second
)

// captureWorktreeSnapshot returns the JSON snapshot ("" when not applicable).
// Writable git-domain runs only: a completed run publishes its state through
// commitAndPush, and scratch/proc/read-only worktrees are not handoff surface.
// The read uses its OWN deadline — ctx is the (possibly already-cancelled)
// run context, and a cancel must not abort the forensic read.
func captureWorktreeSnapshot(_ context.Context, workdir, branch string, p link.RunDispatchParams) string {
	if workdir == "" || p.Scratch || p.Proc {
		return ""
	}
	if p.Role != "owner" && p.Role != "subgoal" {
		return ""
	}
	readCtx, cancel := context.WithTimeout(context.Background(), worktreeSnapshotTimeout)
	defer cancel()

	snap := link.WorktreeSnapshot{
		RunID:        p.RunID,
		AgentID:      p.AgentID,
		Branch:       branch,
		DirtyFiles:   []string{},
		ChangedFiles: []link.WorktreeChangedFile{},
		CapturedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	var errs []string

	// HEAD is informational: an unborn branch (no commit yet) legitimately has
	// no sha, so its failure is ignored rather than recorded as a git error.
	if out, err := gitSnapshotOut(readCtx, workdir, "rev-parse", "--verify", "HEAD"); err == nil {
		snap.HeadSHA = strings.TrimSpace(string(out))
	}

	// Default porcelain (NO --ignored): .env and friends stay out of the
	// handoff surface by construction.
	if out, err := gitSnapshotOut(readCtx, workdir, "status", "--porcelain=v1", "-z"); err != nil {
		errs = append(errs, "status: "+snapshotGitError(out, workdir))
	} else {
		snap.DirtyFiles = parseStatusPorcelainZ(out)
	}
	if out, err := gitSnapshotOut(readCtx, workdir, "diff", "--numstat", "-z", "HEAD"); err != nil {
		errs = append(errs, "diff: "+snapshotGitError(out, workdir))
	} else {
		snap.ChangedFiles = parseNumstatZ(out)
	}
	if len(errs) > 0 {
		snap.Error = truncateSnapshotError(strings.Join(errs, "; "))
	}

	// Caps: dirty paths keep their status order; changed files rank by churn
	// (added+deleted) so the top N are the ones that mattered most.
	sort.SliceStable(snap.ChangedFiles, func(i, j int) bool {
		si := snap.ChangedFiles[i].Added + snap.ChangedFiles[i].Deleted
		sj := snap.ChangedFiles[j].Added + snap.ChangedFiles[j].Deleted
		if si != sj {
			return si > sj
		}
		return snap.ChangedFiles[i].Path < snap.ChangedFiles[j].Path
	})
	if len(snap.DirtyFiles) > worktreeSnapshotDirtyLimit {
		snap.DirtyFiles = snap.DirtyFiles[:worktreeSnapshotDirtyLimit]
		snap.Truncated = true
	}
	if len(snap.ChangedFiles) > worktreeSnapshotChangedLimit {
		snap.ChangedFiles = snap.ChangedFiles[:worktreeSnapshotChangedLimit]
		snap.Truncated = true
	}

	// Serialized-size cap: drop the lowest-churn changed entries first, then
	// dirty tail entries, marking the bundle truncated. A single 64 KiB+ JSON
	// must never reach the terminal report / DB.
	for {
		b, err := json.Marshal(snap)
		if err != nil {
			return ""
		}
		if len(b) <= link.WorktreeSnapshotMaxBytes {
			return string(b)
		}
		snap.Truncated = true
		if n := len(snap.ChangedFiles); n > 0 {
			snap.ChangedFiles = snap.ChangedFiles[:n-1]
			continue
		}
		if n := len(snap.DirtyFiles); n > 0 {
			snap.DirtyFiles = snap.DirtyFiles[:n-1]
			continue
		}
		if snap.Error != "" {
			if snap.Error == "snapshot exceeded the size cap" {
				return ""
			}
			snap.Error = "snapshot exceeded the size cap"
			continue
		}
		// Only fixed-width fields remain; this is unreachable for real paths,
		// but returning "" is safer than sending an oversized snapshot.
		return ""
	}
}

// gitSnapshotOut runs git with an argv (never a shell) and returns combined
// output for diagnostics.
func gitSnapshotOut(ctx context.Context, workdir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", workdir}, args...)...)
	return cmd.CombinedOutput()
}

// parseStatusPorcelainZ parses `git status --porcelain=v1 -z`. Records are
// NUL-terminated; a rename/copy record is followed by a second bare path
// (the source) that must be skipped. Output form: "XY path" with the leading
// space of an unstaged-only status trimmed. Ignored ("!!") entries are
// skipped defensively even though the invocation does not request them.
func parseStatusPorcelainZ(out []byte) []string {
	records := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(records))
	for i := 0; i < len(records); i++ {
		rec := string(records[i])
		if len(rec) < 3 || rec[2] != ' ' {
			continue
		}
		xy := rec[:2]
		if strings.TrimSpace(xy) == "!!" {
			continue
		}
		files = append(files, strings.TrimSpace(xy)+" "+rec[3:])
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++ // the extra NUL entry is the rename/copy source path
		}
	}
	return files
}

// parseNumstatZ parses `git diff --numstat -z HEAD`. A normal record is
// "added\tdeleted\tpath\0"; a rename/copy record is
// "added\tdeleted\t\0from\0to\0" (the destination is the current name).
// Binary entries ("-\t-") become 0/0 rather than being dropped — the path is
// still evidence of what changed.
func parseNumstatZ(out []byte) []link.WorktreeChangedFile {
	records := bytes.Split(out, []byte{0})
	changed := make([]link.WorktreeChangedFile, 0, len(records))
	for i := 0; i < len(records); i++ {
		rec := string(records[i])
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		added, deleted := 0, 0
		if parts[0] != "-" {
			added, _ = strconv.Atoi(parts[0])
		}
		if parts[1] != "-" {
			deleted, _ = strconv.Atoi(parts[1])
		}
		path := parts[2]
		if path == "" {
			// Rename/copy: source then destination follow as bare NUL fields.
			if i+2 >= len(records) {
				continue
			}
			path = string(records[i+2])
			i += 2
		}
		if path == "" {
			continue
		}
		changed = append(changed, link.WorktreeChangedFile{Path: path, Added: added, Deleted: deleted})
	}
	return changed
}

// snapshotGitError keeps git diagnostics bounded and strips the workdir's
// absolute path — the snapshot itself must never carry it (the prompt never
// quotes Error, but the invariant belongs to the payload too).
func snapshotGitError(out []byte, workdir string) string {
	s := strings.TrimSpace(strings.ReplaceAll(string(out), "\x00", " "))
	if workdir != "" {
		s = strings.ReplaceAll(s, workdir, ".")
	}
	if len(s) > worktreeSnapshotErrorLimit {
		s = s[:worktreeSnapshotErrorLimit] + "…"
	}
	if s == "" {
		return "git command failed"
	}
	return s
}

func truncateSnapshotError(s string) string {
	if len(s) <= worktreeSnapshotErrorLimit {
		return s
	}
	return s[:worktreeSnapshotErrorLimit] + "…"
}
