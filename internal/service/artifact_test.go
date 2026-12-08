package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
)

func mustSHA(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestArtifactServiceSaveListGet(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	dom, err := NewDomainService(st, events.NewBus()).Create(ctx, Domain{Name: "artifact-domain", GitURL: "https://example.com/a.git"})
	if err != nil {
		t.Fatalf("create domain: %v", err)
	}
	worker := seedAgent(t, st, "artifact-worker")
	for _, q := range []string{
		`INSERT INTO goal (id,title,project_id,assignee_type,assignee_id,status,created_at)
		 VALUES ('g-art','交付','` + dom.ID + `','agent','` + worker + `','active','t')`,
		`INSERT INTO sub_goal (id,goal_id,title,assignee_id,status,created_at)
		 VALUES ('sg-art','g-art','写报告','` + worker + `','running','t')`,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,status,role,sub_goal_id,attempt,queued_at,created_at)
		 VALUES ('r-art','g-art','` + worker + `','worker','running','subgoal','sg-art',2,'t','t')`,
		`INSERT INTO blueprint_node (id,goal_id,node_key,node_type,sub_goal_id,state,resolved_config,created_at)
		 VALUES ('bn-art','g-art','n_report','task','sg-art','running',
		   '{"assignee_spec":"agent:` + worker + `","artifacts":"[{\"name\":\"report\",\"path\":\"outputs/report.md\",\"media_type\":\"text/markdown\",\"required\":true},{\"name\":\"raw\",\"path\":\"outputs/raw.json\"}]"}',
		   't')`,
	} {
		if _, err := st.DB().ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	svc := NewArtifactService(st)
	report := "# 报告\n"
	bin := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff}

	// 1. Text inline, required.
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{{
		Name: "report", Path: "outputs/report.md", MediaType: "text/markdown",
		Encoding: "utf8", Content: report,
	}}); err != nil {
		t.Fatalf("save text artifact: %v", err)
	}
	// 2. A second save that omits the required report must fail without
	// touching the existing snapshot.
	var missing *MissingArtifactsError
	err = svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{{
		Name: "raw", Path: "outputs/raw.json", Encoding: "base64",
		Content: base64.StdEncoding.EncodeToString(bin),
	}})
	if !errors.As(err, &missing) || len(missing.Missing) != 1 || missing.Missing[0] != "outputs/report.md" {
		t.Fatalf("wrong missing error: %+v", err)
	}
	// An older CLI uploads no artifacts at all: the required contract must
	// still fail (the daemon now calls SaveRunArtifacts for every completed
	// sub-goal, regardless of artifacts_checked).
	{
		var nilMissing *MissingArtifactsError
		if err := svc.SaveRunArtifacts(ctx, "r-art", nil); !errors.As(err, &nilMissing) {
			t.Fatalf("empty upload must fail the required contract, got %v", err)
		}
	}

	// 3. A wrong hash is refused before any write.
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{
		{Name: "report", Path: "outputs/report.md", Content: report, Encoding: "utf8"},
		{Name: "raw", Path: "outputs/raw.json", Encoding: "base64", Content: base64.StdEncoding.EncodeToString(bin), SHA256: "deadbeef"},
	}); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("wrong sha must be rejected, got %v", err)
	}
	// 4. The valid pair.
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{
		{Name: "report", Path: "outputs/report.md", Content: report, Encoding: "utf8"},
		{Name: "raw", Path: "outputs/raw.json", Encoding: "base64", Content: base64.StdEncoding.EncodeToString(bin), SHA256: mustSHA(t, bin)},
	}); err != nil {
		t.Fatalf("save pair: %v", err)
	}

	// Re-uploading identical content is a no-op; changing a frozen snapshot's
	// bytes is refused.
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{
		{Name: "report", Path: "outputs/report.md", Content: report, Encoding: "utf8"},
		{Name: "raw", Path: "outputs/raw.json", Encoding: "base64", Content: base64.StdEncoding.EncodeToString(bin), SHA256: mustSHA(t, bin)},
	}); err != nil {
		t.Fatalf("identical retry must be a no-op: %v", err)
	}
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{
		{Name: "report", Path: "outputs/report.md", Content: "# changed\n", Encoding: "utf8"},
		{Name: "raw", Path: "outputs/raw.json", Encoding: "base64", Content: base64.StdEncoding.EncodeToString(bin), SHA256: mustSHA(t, bin)},
	}); err == nil {
		t.Fatalf("different bytes for a frozen artifact must be refused")
	}

	list, err := svc.ListByGoal(ctx, "g-art")
	if err != nil || len(list) != 2 {
		t.Fatalf("list by goal: %d %v", len(list), err)
	}
	for _, a := range list {
		if a.NodeKey != "n_report" || a.Attempt != 2 || a.SubGoalID != "sg-art" {
			t.Fatalf("snapshot metadata lost: %+v", a)
		}
	}
	byRun, err := svc.ListByRun(ctx, "r-art")
	if err != nil || len(byRun) != 2 {
		t.Fatalf("list by run: %d %v", len(byRun), err)
	}
	var raw *RunArtifact
	for i := range byRun {
		if byRun[i].Name == "raw" {
			raw = &byRun[i]
		}
	}
	if raw == nil {
		t.Fatalf("raw artifact missing: %+v", byRun)
	}
	got, err := svc.Get(ctx, raw.ID)
	if err != nil {
		t.Fatalf("get artifact: %v", err)
	}
	decoded, err := got.Decode()
	if err != nil || string(decoded) != string(bin) {
		t.Fatalf("decode: %v %v", decoded, err)
	}

	// 4b. The project catalog sees the same snapshots, and a goal filter works.
	all, err := svc.ListByProject(ctx, dom.ID, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("list by domain: %d %v", len(all), err)
	}
	for _, a := range all {
		if a.ProjectID != dom.ID {
			t.Fatalf("artifact lost its project id: %+v", a)
		}
	}
	filtered, err := svc.ListByProject(ctx, dom.ID, "g-art")
	if err != nil || len(filtered) != 2 {
		t.Fatalf("list by domain+goal: %d %v", len(filtered), err)
	}
	if none, err := svc.ListByProject(ctx, dom.ID, "no-such-goal"); err != nil || len(none) != 0 {
		t.Fatalf("goal filter should be empty: %d %v", len(none), err)
	}

	// 5. A path that does not match the frozen contract is refused.
	if err := svc.SaveRunArtifacts(ctx, "r-art", []ArtifactInput{{
		Name: "report", Path: "outputs/other.md", Content: "x", Encoding: "utf8",
	}}); err == nil {
		t.Fatal("path mismatch must be refused")
	}

	// 6. A read-only review run on the same sub-goal owes no artifacts.
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO run (id,goal_id,agent_id,run_kind,status,role,sub_goal_id,attempt,queued_at,created_at)
		 VALUES ('r-review','g-art','`+worker+`','worker','completed','review','sg-art',1,'t','t')`); err != nil {
		t.Fatal(err)
	}
	if err := svc.SaveRunArtifacts(ctx, "r-review", nil); err != nil {
		t.Fatalf("review run must be a no-op: %v", err)
	}
}
