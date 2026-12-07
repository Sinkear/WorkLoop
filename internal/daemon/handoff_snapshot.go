package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Sinkear/workloop/internal/link"
)

// handoffSnapshotBlock renders the successor owner's read-only handoff memory
// (A-alternative + B, 决策 6-6 延伸 + 决策 4-4 revised). It is assembled from
// the comment feed (a bounded digest of the previous owner's latest report)
// and the structured worktree snapshot captured on the execution machine
// (repo-relative dirty paths + diff stats). Raw result_summary is NEVER
// injected — decision 4-4 revised retired that.
//
// Returns "" when this run is not the successor recorded by a handoff event
// (nothing to reconstruct). A handoff event with an empty from_run_id falls
// back to the latest terminal owner run before the event; no previous run →
// no block (never fabricate).
func (d *Daemon) handoffSnapshotBlock(ctx context.Context, goalID, newRunID string) string {
	// Pin the event to THIS successor run. Assign back-fills to_run_id in the
	// same transaction that enqueues the new owner run, so a real handoff's
	// successor always matches; Reopen/Relaunch reuse goal.handoff_note but
	// insert no handoff_event, and older events belong to older runs. No row
	// here means no handoff memory for this run.
	var handoffAt, fromRunID string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT created_at, from_run_id FROM handoff_event
		  WHERE goal_id=? AND to_run_id=?
		  ORDER BY created_at DESC LIMIT 1`,
		goalID, newRunID).Scan(&handoffAt, &fromRunID); err != nil {
		return ""
	}
	if fromRunID == "" {
		if err := d.st.DB().QueryRowContext(ctx,
			`SELECT id FROM run
			  WHERE goal_id=? AND role='owner' AND id!=?
			    AND status IN ('completed','failed','cancelled')
			    AND created_at < ?
			  ORDER BY finished_at DESC, created_at DESC LIMIT 1`,
			goalID, newRunID, handoffAt).Scan(&fromRunID); err != nil {
			return ""
		}
	}
	var agentID, agentName, status, finishedAt, snapshot, role string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT r.agent_id, COALESCE(a.name,''), r.status, r.finished_at, r.worktree_snapshot, r.role
		   FROM run r LEFT JOIN agent a ON a.id=r.agent_id WHERE r.id=?`,
		fromRunID).Scan(&agentID, &agentName, &status, &finishedAt, &snapshot, &role); err != nil {
		return ""
	}
	// Defense in depth: only an owner run may be rendered as "previous
	// owner". The handoff query and the fallback both select owner runs; a
	// corrupt/legacy event must not make a sub-goal/review agent the owner.
	if role != "owner" {
		return ""
	}
	if agentName == "" {
		agentName = "unknown agent"
	}
	if finishedAt == "" {
		finishedAt = "unknown"
	}

	var b strings.Builder
	b.WriteString("\n## Handoff snapshot (previous owner)\n")
	fmt.Fprintf(&b, "- Previous owner: %s (%s), run %s, ended %s at %s.\n",
		agentName, agentID, fromRunID, status, finishedAt)

	// Comment-feed half (A-alternative): the previous owner's own latest
	// report before the handoff, bounded, with its id as the pull anchor. No
	// comment → say so explicitly, never an empty quote.
	var commentID, commentContent string
	_ = d.st.DB().QueryRowContext(ctx,
		`SELECT id, content FROM comment
		  WHERE goal_id=? AND author_type='agent' AND author_id=? AND created_at < ?
		  ORDER BY created_at DESC LIMIT 1`,
		goalID, agentID, handoffAt).Scan(&commentID, &commentContent)
	if s := strings.TrimSpace(commentContent); s != "" {
		fmt.Fprintf(&b, "- Their latest report (comment %s; pull the full thread with `workloop goal comments --after %s`):\n",
			commentID, commentID)
		fmt.Fprintf(&b, "  > %s\n", strings.ReplaceAll(truncateIn(s, 2000), "\n", "\n  > "))
	} else {
		b.WriteString("- No agent report comment from the previous owner predates this handoff; pull the feed with `workloop goal comments`.\n")
	}

	// Structured half (B): repo-relative paths only. The snapshot never
	// contains the old workdir's absolute path, but filter defensively so a
	// malformed row cannot leak one into the prompt.
	var snap link.WorktreeSnapshot
	snapshotOK := snapshot != "" && json.Unmarshal([]byte(snapshot), &snap) == nil
	dirty := repoRelativePaths(snap.DirtyFiles)
	changed := repoRelativeChanged(snap.ChangedFiles)
	switch {
	case !snapshotOK || (snap.Error != "" && len(dirty) == 0 && len(changed) == 0):
		fmt.Fprintf(&b, "- Their worktree snapshot is unavailable (the run predates this feature or capture failed) — pull the feed with `workloop goal comments` and inspect run %s; do not guess at their files.\n", fromRunID)
	default:
		suffix := ""
		if snap.Truncated {
			suffix = " (truncated)"
		}
		if len(dirty) == 0 {
			b.WriteString("- Uncommitted changes left in their workspace (repo-relative): none captured.\n")
		} else {
			b.WriteString("- Uncommitted changes left in their workspace (repo-relative)" + suffix + ":\n")
			for _, f := range dirty {
				b.WriteString("  - " + f + "\n")
			}
		}
		if len(changed) == 0 {
			b.WriteString("- Files they were changing (diff stat, repo-relative): none captured.\n")
		} else {
			b.WriteString("- Files they were changing (diff stat, repo-relative)" + suffix + ":\n")
			for _, f := range changed {
				fmt.Fprintf(&b, "  - %s (+%d/-%d)\n", f.Path, f.Added, f.Deleted)
			}
		}
		if snap.Error != "" {
			fmt.Fprintf(&b, "- The capture reported an error, so the list may be incomplete — inspect run %s for details.\n", fromRunID)
		}
	}
	b.WriteString("- This is read-only forensics: you have your OWN workspace at a different path; use the list to see WHAT was in flight, not to edit the previous owner's workspace.\n")
	return b.String()
}

// repoRelativePaths keeps only safe repo-relative dirty entries. The platform
// must never turn a corrupt snapshot into an absolute path in a prompt.
func repoRelativePaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		// Entries are "XY path"; validate the PATH half, not the whole line
		// (filepath.IsAbs("M /abs") is false because of the status prefix).
		if _, path, ok := strings.Cut(p, " "); ok && repoRelativePath(path) {
			// Escape control characters at render time: Git allows them in
			// path names, and a raw newline would forge a prompt line.
			out = append(out, sanitizeSnapshotPath(p))
		}
	}
	return out
}

func repoRelativeChanged(files []link.WorktreeChangedFile) []link.WorktreeChangedFile {
	out := make([]link.WorktreeChangedFile, 0, len(files))
	for _, f := range files {
		if repoRelativePath(f.Path) {
			f.Path = sanitizeSnapshotPath(f.Path)
			out = append(out, f)
		}
	}
	return out
}

// sanitizeSnapshotPath makes one path (or one "XY path" dirty entry) safe for
// a single prompt line. Git permits newlines, carriage returns, tabs and
// other C0 controls in file names; JSON escaping protects the DB, but a raw
// control rendered into the prompt could forge a list item or instruction
// line. Common whitespace controls get readable escapes; any other C0/DEL
// becomes \xNN. The stored snapshot itself stays unchanged.
func sanitizeSnapshotPath(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// repoRelativePath rejects absolute POSIX/Windows paths. Git's own output is
// always relative to the worktree root; this is a corruption guard. Control
// characters are intentionally accepted (git allows them): dropping such a
// path would hide real WIP, so sanitizeSnapshotPath renders it safely instead.
func repoRelativePath(p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) {
		return false
	}
	if len(p) >= 2 && p[1] == ':' {
		return false // Windows drive ("C:\...")
	}
	return true
}
