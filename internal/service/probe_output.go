package service

// Probe turns (proposer / judge / case-author and training probes) run through
// the same goal pipeline as ordinary work. The executor does not guarantee
// that a completed run stamped run.result_summary: the agent may communicate
// its product through a workdir report, a declared run_artifact, or a goal
// comment. Every asking-side identity must resolve the output through ONE
// contract, otherwise a turn that actually produced 18KB of cases is judged
// "finished with no output" (Issue #11).
//
// CollectProbeOutput is that contract: fixed priority, first non-empty source
// wins, and every degradation is observable.
//
//	run.result_summary → run_artifact → workdir reports_*.json → goal comment
//
// Two entry points share the same chain:
//   - CollectProbeOutput resolves a goal-wide answer (judge / eval read side).
//   - CollectProbeOutputForRun resolves a single run's product (write-side
//     backfill): every source is filtered to runID so a multi-attempt goal
//     cannot splice another attempt's text into this run's summary.
//
// Source scoping rules (all sources):
//   - Goal comment fallback only reads run-scoped agent comments
//     (author_type='agent' AND run_id != ''). Human instructions are not turn
//     products, and a leader dispatch comment is stored with agent identity but
//     an empty run_id (a trigger/context row) — neither may be judged as output.
//     This also keeps rsi's empty-probe guard from being bypassed by any stray
//     comment.
//   - run_artifact and reports_*.json scan newest-first: the latest attempt
//     wins, never the oldest.
//   - The two content sources return a SINGLE textual payload. Binary
//     artifacts (image/*, octet-stream, invalid UTF-8) are skipped with a
//     warning, and multiple JSON payloads are never concatenated into invalid
//     JSON.
//
// An all-empty result is returned as an empty ProbeOutput (not an error): the
// caller owns the wording of its own failure. Read errors are surfaced so a
// broken source cannot silently mask a later one.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/store"
)

// ProbeOutputSource names where a resolved turn output came from. It is
// persisted in logs so operators can tell a DB-stamped turn from a fallback.
type ProbeOutputSource string

const (
	ProbeOutputResultSummary ProbeOutputSource = "result_summary"
	ProbeOutputRunArtifact   ProbeOutputSource = "run_artifact"
	ProbeOutputReportFile    ProbeOutputSource = "reports_file"
	ProbeOutputGoalComment   ProbeOutputSource = "goal_comment"
)

// ProbeOutput is the normalized result of one goal-backed agent turn.
type ProbeOutput struct {
	Text   string
	Source ProbeOutputSource
	RunID  string
}

// Empty reports whether the turn produced no retrievable text.
func (o ProbeOutput) Empty() bool { return strings.TrimSpace(o.Text) == "" }

// CollectProbeOutput resolves the retrievable output of goalID in fixed
// priority order. The first source with non-empty content is returned.
func CollectProbeOutput(ctx context.Context, st *store.Store, goalID string) (ProbeOutput, error) {
	return collectProbeOutput(ctx, st, goalID, "")
}

// CollectProbeOutputForRun is the run-scoped variant used by the write-side
// backfill: every source is filtered to runID, so a completed run that reported
// no summary is filled from its OWN artifact/report/comment, never from a
// sibling attempt of the same goal (Issue #11 review).
func CollectProbeOutputForRun(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	return collectProbeOutput(ctx, st, goalID, strings.TrimSpace(runID))
}

func collectProbeOutput(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	if st == nil || strings.TrimSpace(goalID) == "" {
		return ProbeOutput{}, nil
	}
	if out, err := collectProbeResultSummaries(ctx, st, goalID, runID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeArtifacts(ctx, st, goalID, runID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeReportFiles(ctx, st, goalID, runID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeGoalComment(ctx, st, goalID, runID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	return ProbeOutput{}, nil
}

// runFilter appends an optional run-id constraint to a WHERE clause. A blank
// runID means goal-wide resolution (the read side); a non-blank runID narrows
// to a single run (the write-side backfill).
func runFilter(column, runID string) (string, []any) {
	if strings.TrimSpace(runID) == "" {
		return "", nil
	}
	return " AND " + column + "=?", []any{runID}
}

// collectProbeResultSummaries preserves the original collect() behavior:
// every non-empty run summary in order, joined by a blank line.
func collectProbeResultSummaries(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	extra, extraArgs := runFilter("id", runID)
	args := append([]any{goalID}, extraArgs...)
	rows, err := st.DB().QueryContext(ctx,
		`SELECT id, result_summary FROM run WHERE goal_id=?`+extra+` ORDER BY created_at, rowid`, args...)
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("list probe runs: %w", err)
	}
	defer rows.Close()
	var parts []string
	lastRun := ""
	for rows.Next() {
		var rid, summary string
		if err := rows.Scan(&rid, &summary); err != nil {
			return ProbeOutput{}, fmt.Errorf("scan probe run: %w", err)
		}
		if strings.TrimSpace(summary) == "" {
			continue
		}
		lastRun = rid
		parts = append(parts, summary)
	}
	if err := rows.Err(); err != nil {
		return ProbeOutput{}, fmt.Errorf("iterate probe runs: %w", err)
	}
	return ProbeOutput{Text: strings.Join(parts, "\n\n"), Source: ProbeOutputResultSummary, RunID: lastRun}, nil
}

// collectProbeArtifacts returns the newest textual declared output registered
// for the goal (or the given run). Only ONE artifact is returned: concatenating
// every attempt's JSON produced invalid JSON, and a binary artifact stored as
// base64 must not shadow the textual report that follows (Issue #11 review).
func collectProbeArtifacts(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	extra, extraArgs := runFilter("run_id", runID)
	args := append([]any{goalID}, extraArgs...)
	rows, err := st.DB().QueryContext(ctx,
		`SELECT run_id, name, content, encoding, media_type FROM run_artifact WHERE goal_id=?`+extra+
			` ORDER BY created_at DESC, rowid DESC`, args...)
	if err != nil {
		if isMissingTableErr(err) {
			return ProbeOutput{}, nil
		}
		return ProbeOutput{}, fmt.Errorf("list probe artifacts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid, name, content, encoding, mediaType string
		if err := rows.Scan(&rid, &name, &content, &encoding, &mediaType); err != nil {
			return ProbeOutput{}, fmt.Errorf("scan probe artifact: %w", err)
		}
		text, ok := decodeTextArtifact(name, content, encoding, mediaType, goalID)
		if !ok {
			continue
		}
		return ProbeOutput{Text: text, Source: ProbeOutputRunArtifact, RunID: rid}, nil
	}
	if err := rows.Err(); err != nil {
		return ProbeOutput{}, fmt.Errorf("iterate probe artifacts: %w", err)
	}
	return ProbeOutput{}, nil
}

// decodeTextArtifact turns one artifact row into plain text, or ok=false when
// it is empty, binary, or otherwise not a textual deliverable.
func decodeTextArtifact(name, content, encoding, mediaType, goalID string) (string, bool) {
	if strings.TrimSpace(content) == "" {
		return "", false
	}
	text := content
	if strings.EqualFold(strings.TrimSpace(encoding), "base64") {
		decoded, derr := base64.StdEncoding.DecodeString(content)
		if derr != nil {
			logging.Warnf("rsi: probe artifact %q for goal %s is not valid base64 — skipped: %v", name, shortID(goalID), derr)
			return "", false
		}
		text = string(decoded)
	}
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	if !isTextMediaType(mediaType) {
		logging.Warnf("rsi: probe artifact %q for goal %s has non-text media type %q — skipped", name, shortID(goalID), mediaType)
		return "", false
	}
	if !utf8.ValidString(text) {
		logging.Warnf("rsi: probe artifact %q for goal %s is not valid UTF-8 (binary) — skipped", name, shortID(goalID))
		return "", false
	}
	return text, true
}

// isTextMediaType reports whether a media type describes a textual payload.
// An empty media type is treated as text so callers that never set it still
// work; the UTF-8 validity check guards the actual bytes.
func isTextMediaType(mediaType string) bool {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if mt == "" {
		return true
	}
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	if mt == "application/json" || strings.HasSuffix(mt, "+json") {
		return true
	}
	if mt == "application/xml" || strings.HasSuffix(mt, "+xml") {
		return true
	}
	if mt == "application/x-yaml" || mt == "application/yaml" {
		return true
	}
	return false
}

// collectProbeReportFiles reads the agent's own workdir reports
// (reports_*.json). Runs are scanned newest-first so a retried goal reads the
// current attempt's report, not an earlier attempt's; within one run the newest
// valid report wins. A report that does not parse as JSON is logged and skipped
// so the caller degrades to the next source instead of trusting corrupt bytes.
func collectProbeReportFiles(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	extra, extraArgs := runFilter("id", runID)
	args := append([]any{goalID}, extraArgs...)
	rows, err := st.DB().QueryContext(ctx,
		`SELECT id, workdir FROM run WHERE goal_id=? AND workdir != ''`+extra+
			` ORDER BY created_at DESC, rowid DESC`, args...)
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("list probe workdirs: %w", err)
	}
	defer rows.Close()
	type workdirRow struct{ runID, dir string }
	var dirs []workdirRow
	for rows.Next() {
		var r workdirRow
		if err := rows.Scan(&r.runID, &r.dir); err != nil {
			return ProbeOutput{}, fmt.Errorf("scan probe workdir: %w", err)
		}
		dirs = append(dirs, r)
	}
	if err := rows.Err(); err != nil {
		return ProbeOutput{}, fmt.Errorf("iterate probe workdirs: %w", err)
	}
	for _, wd := range dirs {
		matches, gerr := filepath.Glob(filepath.Join(wd.dir, "reports_*.json"))
		if gerr != nil {
			logging.Warnf("rsi: probe goal %s: glob reports in %q: %v", shortID(goalID), wd.dir, gerr)
			continue
		}
		for _, path := range newestFirst(matches) {
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				logging.Warnf("rsi: probe goal %s: read report %q: %v", shortID(goalID), path, rerr)
				continue
			}
			if !json.Valid(data) {
				logging.Warnf("rsi: probe goal %s: report %q is not valid JSON — skipped", shortID(goalID), path)
				continue
			}
			if strings.TrimSpace(string(data)) == "" {
				continue
			}
			return ProbeOutput{Text: string(data), Source: ProbeOutputReportFile, RunID: wd.runID}, nil
		}
	}
	return ProbeOutput{}, nil
}

// reportCandidate lets newestFirst order reports by modification time, with the
// file name as a deterministic tie-break.
type reportCandidate struct {
	path string
	mod  time.Time
}

func newestFirst(paths []string) []string {
	cands := make([]reportCandidate, 0, len(paths))
	for _, p := range paths {
		var mod time.Time
		if info, err := os.Stat(p); err == nil {
			mod = info.ModTime()
		}
		cands = append(cands, reportCandidate{path: p, mod: mod})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].mod.Equal(cands[j].mod) {
			return cands[i].mod.After(cands[j].mod)
		}
		return cands[i].path > cands[j].path
	})
	ordered := make([]string, len(cands))
	for i, c := range cands {
		ordered[i] = c.path
	}
	return ordered
}

// collectProbeGoalComment is the last resort: the newest run-scoped agent goal
// comment (author_type='agent' AND run_id != ”). Human instructions are not
// turn products; leader dispatch comments are stored with agent identity but an
// empty run_id (a trigger/context row) — requiring a non-empty run_id excludes
// both, so a stray comment can neither be judged as output nor defeat rsi's
// empty-probe guard.
func collectProbeGoalComment(ctx context.Context, st *store.Store, goalID, runID string) (ProbeOutput, error) {
	extra, extraArgs := runFilter("run_id", runID)
	args := append([]any{goalID}, extraArgs...)
	var content, rid string
	err := st.DB().QueryRowContext(ctx,
		`SELECT content, run_id FROM comment WHERE goal_id=? AND author_type='agent' AND run_id != '' AND content != ''`+extra+
			` ORDER BY created_at DESC, rowid DESC LIMIT 1`, args...).Scan(&content, &rid)
	if err != nil {
		if err == sql.ErrNoRows {
			return ProbeOutput{}, nil
		}
		if isMissingTableErr(err) {
			return ProbeOutput{}, nil
		}
		return ProbeOutput{}, fmt.Errorf("load probe goal comment: %w", err)
	}
	if strings.TrimSpace(content) == "" {
		return ProbeOutput{}, nil
	}
	return ProbeOutput{Text: content, Source: ProbeOutputGoalComment, RunID: rid}, nil
}

func isMissingTableErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}
