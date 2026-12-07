package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func proposerPatch(op string, payload string) string {
	return `{"ops":[` + payload + `],"expected_effect":"observable","retest_plan":"c1"}`
}

func TestParseAndStageAllPatchOps(t *testing.T) {
	es, _, st, frozen, base := patchClusterN(t, AcceptanceHITL, 7)
	ctx := context.Background()
	g := specOf(t, base.Content)
	newNode := SpecNode{ID: "n_extra", Type: "task", Title: "extra", Task: &SpecTask{
		Assignee: g.Nodes[0].Task.Assignee, Brief: "extra work",
	}}
	newNodeJSON, err := json.Marshal(newNode)
	if err != nil {
		t.Fatal(err)
	}
	newEdge := SpecEdge{Source: "n_extra", SourceHandle: "done", Target: "n9"}
	newEdgeJSON, err := json.Marshal(newEdge)
	if err != nil {
		t.Fatal(err)
	}
	type testOp struct {
		name    string
		payload string
	}
	ops := []testOp{
		{"add_node", `{"op":"add_node","node":` + string(newNodeJSON) + `},{"op":"add_edge","edge":` + string(newEdgeJSON) + `}`},
		{"update_node", `{"op":"update_node","id":"n2","node":{"id":"n2","type":"task","title":"updated","task":{"assignee":"` + g.Nodes[1].Task.Assignee + `","brief":"updated brief"}}}`},
		{"delete_node", `{"op":"delete_node","id":"n_extra"}`},
		{"add_edge", `{"op":"add_edge","edge":{"source":"n1","source_handle":"done","target":"n9"}}`},
		{"delete_edge", `{"op":"delete_edge","edge":{"source":"n1","source_handle":"done","target":"n9"}}`},
	}
	var stagedVersions []string
	for _, op := range ops {
		patch, err := ParsePatchJSON(proposerPatch(op.name, op.payload))
		if err != nil {
			t.Fatalf("%s: parse: %v", op.name, err)
		}
		staged, err := es.StageCandidate(ctx, frozen.ID, base.ID, *patch, PatchMain)
		if err != nil {
			t.Fatalf("%s: stage: %v", op.name, err)
		}
		if staged.VersionID == "" {
			t.Fatalf("%s: no staged version", op.name)
		}
		stagedVersions = append(stagedVersions, staged.VersionID)
	}
	if len(stagedVersions) != 5 {
		t.Fatalf("expected five staged versions, got %d", len(stagedVersions))
	}
	var n int
	if err := st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blueprint_version WHERE blueprint_id=? AND status='draft'`, base.BlueprintID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("draft count = %d, want 5", n)
	}
	if !strings.Contains(AskPrompt(frozen, base.Content, nil, "test", ""), "delete_node") {
		t.Fatal("proposer prompt must expose the shared delete_node enum")
	}
}
