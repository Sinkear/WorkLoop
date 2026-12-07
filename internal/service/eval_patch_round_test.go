package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/store"
)

// roleExecutor decides per staged draft by its changelog role — the only
// version-keyed signal available before the staged ids exist.
type roleExecutor struct {
	st       *store.Store
	passRole string // staged role that passes; everything else fails
	allPass  bool
}

// roleExecutor always reports real usage so the fail-closed efficiency gate
// can judge the actual pass/fail script rather than missing telemetry.

func (e *roleExecutor) passes(versionID string) bool {
	if e.allPass {
		return true
	}
	var log string
	if err := e.st.DB().QueryRow(`SELECT changelog FROM blueprint_version WHERE id=?`, versionID).Scan(&log); err != nil {
		panic(err)
	}
	return strings.Contains(log, e.passRole+" patch staged")
}

func (e *roleExecutor) RunCase(_ context.Context, in CaseInput) (CaseOutput, error) {
	return CaseOutput{Artifact: "art", CostUSD: 1}, nil
}

func (e *roleExecutor) JudgeCase(_ context.Context, in CaseInput, _ string, points []EvalPoint) ([]PointVerdict, error) {
	ok := e.passes(in.BlueprintVersionID)
	out := make([]PointVerdict, 0, len(points))
	for _, p := range points {
		out = append(out, PointVerdict{PointID: p.ID, Verdict: verdictOf(ok), Evidence: []string{"art"}})
	}
	return out, nil
}

func TestPatchRoundAdmitsMainWithoutBurningBackup(t *testing.T) {
	es, _, st, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ex := &roleExecutor{st: st, passRole: "main"}
	out, err := es.RunPatchRound(context.Background(), PatchRoundInput{
		SuiteID: frozen.ID, BaseVersionID: v.ID,
		Patches:  []RSIPatch{briefPatch(t, v.Content, "a"), briefPatch(t, v.Content, "b")},
		Config:   RoundConfig{SmokeCases: 1},
		Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("patch round: %v", err)
	}
	if out.AdmittedPatch != PatchMain || out.Backup != nil {
		t.Fatalf("main admitted must not run the backup: admitted=%q backup=%v", out.AdmittedPatch, out.Backup)
	}
	if out.Main.PatchStatus != "admitted" {
		t.Fatalf("main status = %s", out.Main.PatchStatus)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM eval_round WHERE suite_id=?`, frozen.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("rounds = %d, want 1", n)
	}
}

func TestPatchRoundRescuesWithBackup(t *testing.T) {
	es, _, st, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ex := &roleExecutor{st: st, passRole: "backup"}
	out, err := es.RunPatchRound(context.Background(), PatchRoundInput{
		SuiteID: frozen.ID, BaseVersionID: v.ID,
		Patches:  []RSIPatch{briefPatch(t, v.Content, "a"), briefPatch(t, v.Content, "b")},
		Config:   RoundConfig{SmokeCases: 1},
		Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("patch round: %v", err)
	}
	if out.AdmittedPatch != PatchBackup || out.Backup == nil || out.Backup.PatchStatus != "admitted" {
		t.Fatalf("backup must rescue the round: admitted=%q backup=%+v", out.AdmittedPatch, out.Backup)
	}
	if out.Main.PatchStatus != "rejected" {
		t.Fatalf("main must be recorded as rejected, got %s", out.Main.PatchStatus)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM eval_round WHERE suite_id=?`, frozen.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("rounds = %d, want 2 (main + backup)", n)
	}
}

func TestPatchRoundStopsWhenBothLose(t *testing.T) {
	es, _, st, frozen, v := patchClusterN(t, AcceptanceHITL, 7)
	ex := &roleExecutor{st: st, passRole: "backup"}
	out, err := es.RunPatchRound(context.Background(), PatchRoundInput{
		SuiteID: frozen.ID, BaseVersionID: v.ID,
		Patches:  []RSIPatch{briefPatch(t, v.Content, "a")},
		Config:   RoundConfig{SmokeCases: 1},
		Executor: ex, Judge: ex,
	})
	if err != nil {
		t.Fatalf("patch round: %v", err)
	}
	if out.AdmittedPatch != "" || out.Backup != nil {
		t.Fatalf("no backup exists for a single patch: admitted=%q backup=%v", out.AdmittedPatch, out.Backup)
	}
	if out.MainResult.Accepted {
		t.Fatalf("a candidate that fails every case must not be admitted")
	}
}
