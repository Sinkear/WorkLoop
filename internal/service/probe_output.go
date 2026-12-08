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
	if st == nil || strings.TrimSpace(goalID) == "" {
		return ProbeOutput{}, nil
	}
	if out, err := collectProbeResultSummaries(ctx, st, goalID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeArtifacts(ctx, st, goalID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeReportFiles(ctx, st, goalID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	if out, err := collectProbeGoalComment(ctx, st, goalID); err != nil {
		return ProbeOutput{}, err
	} else if !out.Empty() {
		return out, nil
	}
	return ProbeOutput{}, nil
}

// collectProbeResultSummaries preserves the original collect() behavior:
// every non-empty run summary in order, joined by a blank line.
func collectProbeResultSummaries(ctx context.Context, st *store.Store, goalID string) (ProbeOutput, error) {
	rows, err := st.DB().QueryContext(ctx,
		`SELECT id, result_summary FROM run WHERE goal_id=? ORDER BY created_at, rowid`, goalID)
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("list probe runs: %w", err)
	}
	defer rows.Close()
	var parts []string
	lastRun := ""
	for rows.Next() {
		var runID, summary string
		if err := rows.Scan(&runID, &summary); err != nil {
			return ProbeOutput{}, fmt.Errorf("scan probe run: %w", err)
		}
		if strings.TrimSpace(summary) == "" {
			continue
		}
		lastRun = runID
		parts = append(parts, summary)
	}
	if err := rows.Err(); err != nil {
		return ProbeOutput{}, fmt.Errorf("iterate probe runs: %w", err)
	}
	return ProbeOutput{Text: strings.Join(parts, "\n\n"), Source: ProbeOutputResultSummary, RunID: lastRun}, nil
}

// collectProbeArtifacts reads the frozen declared outputs registered for the
// goal. Artifacts are stored as utf8 or base64 content; the latter is decoded
// so the caller receives plain text.
func collectProbeArtifacts(ctx context.Context, st *store.Store, goalID string) (ProbeOutput, error) {
	rows, err := st.DB().QueryContext(ctx,
		`SELECT run_id, name, content, encoding FROM run_artifact WHERE goal_id=? ORDER BY created_at, rowid`, goalID)
	if err != nil {
		if isMissingTableErr(err) {
			return ProbeOutput{}, nil
		}
		return ProbeOutput{}, fmt.Errorf("list probe artifacts: %w", err)
	}
	defer rows.Close()
	var parts []string
	lastRun := ""
	for rows.Next() {
		var runID, name, content, encoding string
		if err := rows.Scan(&runID, &name, &content, &encoding); err != nil {
			return ProbeOutput{}, fmt.Errorf("scan probe artifact: %w", err)
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		text := content
		if encoding == "base64" {
			decoded, derr := base64.StdEncoding.DecodeString(content)
			if derr != nil {
				logging.Warnf("rsi: probe artifact %q for goal %s is not valid base64 — skipped: %v", name, shortID(goalID), derr)
				continue
			}
			text = string(decoded)
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		lastRun = runID
		parts = append(parts, text)
	}
	if err := rows.Err(); err != nil {
		return ProbeOutput{}, fmt.Errorf("iterate probe artifacts: %w", err)
	}
	return ProbeOutput{Text: strings.Join(parts, "\n\n"), Source: ProbeOutputRunArtifact, RunID: lastRun}, nil
}

// collectProbeReportFiles reads the agent's own workdir reports
// (reports_*.json). A report that does not parse as JSON is logged and skipped
// so the caller degrades to the next source instead of trusting corrupt bytes.
func collectProbeReportFiles(ctx context.Context, st *store.Store, goalID string) (ProbeOutput, error) {
	rows, err := st.DB().QueryContext(ctx,
		`SELECT id, workdir FROM run WHERE goal_id=? AND workdir != '' ORDER BY created_at, rowid`, goalID)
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
		sort.Strings(matches)
		for _, path := range matches {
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

// collectProbeGoalComment is the last resort: the newest non-empty goal
// comment. It is what the intake path already reads (the agent communicates
// results via goal comment).
func collectProbeGoalComment(ctx context.Context, st *store.Store, goalID string) (ProbeOutput, error) {
	var content string
	err := st.DB().QueryRowContext(ctx,
		`SELECT content FROM comment WHERE goal_id=? AND content != '' ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		goalID).Scan(&content)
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
	return ProbeOutput{Text: content, Source: ProbeOutputGoalComment}, nil
}

func isMissingTableErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}
