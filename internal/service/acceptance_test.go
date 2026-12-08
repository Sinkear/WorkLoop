package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

func mustSpec(t *testing.T, content string) *SpecGraph {
	t.Helper()
	var g SpecGraph
	if err := json.Unmarshal([]byte(content), &g); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	return &g
}

// TestValidateAgainstAcceptance: V7 is mode-aware — a gate is legal on a hitl
// project and illegal on a hootl one (nobody is there to answer it).
func TestValidateAgainstAcceptance(t *testing.T) {
	plain := mustSpec(t, `{"name":"p","nodes":[
		{"id":"n1","type":"task","title":"a","task":{"assignee":"agent:x","brief":"b"}},
		{"id":"n9","type":"end","title":"f"}],
		"edges":[{"source":"n1","source_handle":"done","target":"n9"}]}`)
	gated := mustSpec(t, gateJSON("x"))

	if got := ValidateAgainstAcceptance(plain, AcceptanceHOOTL); len(got) != 0 {
		t.Fatalf("gate-free hootl workflow must pass, got %v", got)
	}
	if got := ValidateAgainstAcceptance(gated, AcceptanceHITL); len(got) != 0 {
		t.Fatalf("hitl workflow may carry gates, got %v", got)
	}
	problems := ValidateAgainstAcceptance(gated, AcceptanceHOOTL)
	if len(problems) != 1 {
		t.Fatalf("hootl workflow with a gate must produce exactly one problem, got %v", problems)
	}
	p := problems[0]
	if !strings.HasPrefix(p, "V7:") {
		t.Fatalf("problem must be labelled V7, got %q", p)
	}
	for _, want := range []string{"hootl", "gate", "n_gate", "hitl"} {
		if !strings.Contains(p, want) {
			t.Fatalf("problem must mention %q (it is the actionable part), got %q", want, p)
		}
	}
	if ids := GateNodeIDs(gated); len(ids) != 1 || ids[0] != "n_gate" {
		t.Fatalf("GateNodeIDs = %v, want [n_gate]", ids)
	}
	if ids := GateNodeIDs(plain); len(ids) != 0 {
		t.Fatalf("GateNodeIDs on a gate-free spec = %v, want none", ids)
	}
}

// TestEffectiveAcceptanceLevel: unset means hitl; only the two literals are
// meaningful.
func TestEffectiveAcceptanceLevel(t *testing.T) {
	for in, want := range map[string]string{"": AcceptanceHITL, "hitl": AcceptanceHITL, "hootl": AcceptanceHOOTL, "wild": AcceptanceHITL} {
		if got := EffectiveAcceptanceLevel(in); got != want {
			t.Fatalf("EffectiveAcceptanceLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

func seedLevelDomain(t *testing.T, st *store.Store, name, level string) string {
	t.Helper()
	d, err := NewDomainService(st, events.NewBus()).Create(context.Background(), Domain{
		Name: name, GitURL: "https://example.com/" + name + ".git", AcceptanceLevel: level,
	})
	if err != nil {
		t.Fatalf("seed domain: %v", err)
	}
	return d.ID
}

// TestEffectiveDomainLevel: a missing project reports found=false (the caller
// still lets the goal through — domain existence is validated elsewhere), an
// unset project is hitl.
func TestEffectiveDomainLevel(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	level, found, err := effectiveDomainLevel(ctx, st.DB(), "no-such-domain")
	if err != nil || found || level != AcceptanceHITL {
		t.Fatalf("missing domain: level=%q found=%v err=%v", level, found, err)
	}
	id := seedLevelDomain(t, st, "p-unset", "")
	if level, found, err = effectiveDomainLevel(ctx, st.DB(), id); err != nil || !found || level != AcceptanceHITL {
		t.Fatalf("unset domain: level=%q found=%v err=%v", level, found, err)
	}
	id = seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)
	if level, found, err = effectiveDomainLevel(ctx, st.DB(), id); err != nil || !found || level != AcceptanceHOOTL {
		t.Fatalf("hootl domain: level=%q found=%v err=%v", level, found, err)
	}
}

// TestCreateGoalRejectsGatePinOnHootlProject: the create-time half of V7. The
// goal never gets a run, so it cannot park forever on an unwatched gate.
func TestCreateGoalRejectsGatePinOnHootlProject(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	owner := seedAgent(t, st, "owner")
	v := seedPublishedContent(t, bs, "gate-pin", gateJSON(worker))

	hootl := seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)
	_, err := gs.Create(ctx, Goal{
		Title: "pinned on hootl", Description: "d", ProjectID: hootl,
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog",
		BlueprintVersionID: v.ID,
	})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("hootl project + gate workflow must be ErrValidation, got %v", err)
	}
	if !strings.Contains(err.Error(), "V7") {
		t.Fatalf("error must name V7 so the caller can fix it, got %v", err)
	}

	// The same pin is legal on a hitl project.
	hitl := seedLevelDomain(t, st, "p-hitl", AcceptanceHITL)
	if _, err := gs.Create(ctx, Goal{
		Title: "pinned on hitl", Description: "d", ProjectID: hitl,
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog",
		BlueprintVersionID: v.ID,
	}); err != nil {
		t.Fatalf("hitl project + gate workflow must be allowed: %v", err)
	}
}

// TestActivateRejectsGatePinAfterLevelFlip: the compile-time half of V7 — a
// project that flips to hootl after the goal was created still cannot activate
// a gate-bearing pin (activation compiles the workflow).
func TestActivateRejectsGatePinAfterLevelFlip(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	owner := seedAgent(t, st, "owner")
	v := seedPublishedContent(t, bs, "gate-pin", gateJSON(worker))
	dom := seedLevelDomain(t, st, "p", AcceptanceHITL)

	g, err := gs.Create(ctx, Goal{
		Title: "created under hitl", Description: "d", ProjectID: dom,
		AssigneeType: "agent", AssigneeID: owner, Status: "backlog",
		BlueprintVersionID: v.ID,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A legacy/racy flip: D4 refuses this through the service while the goal is
	// in flight, so write the column directly to model a row that predates the
	// guard (or a concurrent writer). Activation must still refuse to compile.
	mustExec(t, st, `UPDATE domain SET acceptance_level='hootl' WHERE id=?`, dom)
	if _, err := gs.Activate(ctx, g.ID); err == nil {
		t.Fatalf("activation must refuse a gate workflow on a hootl project")
	} else if !strings.Contains(err.Error(), "V7") {
		t.Fatalf("activation error must name V7, got %v", err)
	}
	if got, _ := gs.Get(ctx, g.ID); got.Status != "backlog" {
		t.Fatalf("a refused activation must leave the goal in backlog, got %q", got.Status)
	}
}

// TestListBySquadForDomainFiltersGates: the picker never offers a gate-bearing
// workflow to a hootl project (the user cannot make that mistake, and the
// create-time V7 stays a backstop).
func TestListBySquadForDomainFiltersGates(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	plain := strings.ReplaceAll(bpJSON("x", "y"), "agent:WORKER", "agent:"+worker)
	seedPublishedContent(t, bs, "plain", plain)
	seedPublishedContent(t, bs, "gated", gateJSON(worker))

	hootl := seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)
	hitl := seedLevelDomain(t, st, "p-hitl", AcceptanceHITL)

	all, err := bs.ListBySquadForDomain(ctx, "", hitl)
	if err != nil {
		t.Fatalf("hitl list: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("a hitl project must see both workflows, got %d", len(all))
	}
	kept, err := bs.ListBySquadForDomain(ctx, "", hootl)
	if err != nil {
		t.Fatalf("hootl list: %v", err)
	}
	if len(kept) != 1 {
		t.Fatalf("a hootl project must only see the gate-free workflow, got %d", len(kept))
	}
	if kept[0].Name != "plain" {
		t.Fatalf("filtered list kept %q, want plain", kept[0].Name)
	}
	// No domain scope (or an unknown one) means no filtering — the caller's
	// choice, not a silent widening.
	if got, err := bs.ListBySquadForDomain(ctx, "", ""); err != nil || len(got) != 2 {
		t.Fatalf("unscoped list = %d/%v, want 2", len(got), err)
	}
	if got, err := bs.ListBySquadForDomain(ctx, "", "no-such-domain"); err != nil || len(got) != 2 {
		t.Fatalf("unknown domain list = %d/%v, want 2", len(got), err)
	}
}

// TestAuditAcceptanceDrift: pre-D1 rows are reported, never rewritten. The
// audit joins to the project and reports both the category disagreement and
// the "hootl goal pinned to a gate workflow" pair; a human then decides.
func TestAuditAcceptanceDrift(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	worker := seedAgent(t, st, "worker")
	owner := seedAgent(t, st, "owner")
	v := seedPublishedContent(t, bs, "gated", gateJSON(worker))

	hootl := seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)
	hitl := seedLevelDomain(t, st, "p-hitl", AcceptanceHITL)

	// Pre-D1 shape written straight to the table (the service would refuse
	// these now — that is exactly the point of the audit).
	mustExec(t, st, `INSERT INTO goal (id,title,description,project_id,assignee_type,assignee_id,status,category,created_by_type,created_at,blueprint_version_id)
		VALUES ('g-legacy-hitl','legacy','d',?,'agent',?,'active','hitl','human',?, '')`, hootl, owner, now())
	mustExec(t, st, `INSERT INTO goal (id,title,description,project_id,assignee_type,assignee_id,status,category,created_by_type,created_at,blueprint_version_id)
		VALUES ('g-hootl-gate','gated','d',?,'agent',?,'backlog','hootl','human',?,?)`, hootl, owner, now(), v.ID)
	mustExec(t, st, `INSERT INTO goal (id,title,description,project_id,assignee_type,assignee_id,status,category,created_by_type,created_at,blueprint_version_id)
		VALUES ('g-ok','ok','d',?,'agent',?,'active','hootl','human',?, '')`, hootl, owner, now())
	mustExec(t, st, `INSERT INTO schedule (id,name,title_template,description,assignee_type,assignee_id,project_id,category,cron_expression,timezone,created_at)
		VALUES ('s-legacy','s','t','d','agent',?,?,'hitl','0 9 * * *','UTC',?)`, owner, hitl, now())
	mustExec(t, st, `INSERT INTO schedule (id,name,title_template,description,assignee_type,assignee_id,project_id,category,cron_expression,timezone,created_at)
		VALUES ('s-ok','s','t','d','agent',?,?,'hitl','0 9 * * *','UTC',?)`, owner, hitl, now())

	drift, err := AuditAcceptanceDrift(ctx, st)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if len(drift.Goals) != 1 || drift.Goals[0] != "g-legacy-hitl" {
		t.Fatalf("category drift goals = %v, want [g-legacy-hitl]", drift.Goals)
	}
	if len(drift.HootlGates) != 1 || drift.HootlGates[0] != "g-hootl-gate" {
		t.Fatalf("hootl gate pins = %v, want [g-hootl-gate]", drift.HootlGates)
	}
	if len(drift.Schedules) != 0 {
		t.Fatalf("schedules = %v, want none (s-legacy matches its hitl project)", drift.Schedules)
	}
	// Nothing was rewritten: the legacy row still says what it said.
	var cat string
	if err := st.DB().QueryRowContext(ctx, `SELECT category FROM goal WHERE id='g-legacy-hitl'`).Scan(&cat); err != nil || cat != "hitl" {
		t.Fatalf("audit must not rewrite rows: category=%q err=%v", cat, err)
	}
	if drift.Count() != 2 || !drift.Empty() == false {
		t.Fatalf("count/empty disagree: count=%d", drift.Count())
	}
}

// TestFlipToHootlRefusesInFlightWork: D4 — the project's human commitment
// cannot be revoked under work that was promised a human review. Tightening
// (hootl→hitl) always passes.
func TestFlipToHootlRefusesInFlightWork(t *testing.T) {
	gs, _, _, st := bpCluster(t)
	ctx := context.Background()
	owner := seedAgent(t, st, "owner")
	dom := seedLevelDomain(t, st, "p", AcceptanceHITL)
	ds := NewDomainService(st, events.NewBus())

	if _, err := gs.Create(ctx, Goal{
		Title: "running", Description: "d", ProjectID: dom,
		AssigneeType: "agent", AssigneeID: owner, Status: "active",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := ds.SetAcceptanceLevel(ctx, dom, AcceptanceHOOTL); !errors.Is(err, ErrValidation) {
		t.Fatalf("flip under in-flight work must be ErrValidation, got %v", err)
	}
	if got, _ := ds.Get(ctx, dom); EffectiveAcceptanceLevel(got.AcceptanceLevel) != AcceptanceHITL {
		t.Fatalf("a refused flip must not write, level=%q", got.AcceptanceLevel)
	}

	// Terminal work no longer blocks the flips.
	mustExec(t, st, `UPDATE goal SET status='done' WHERE project_id=?`, dom)
	if _, err := ds.SetAcceptanceLevel(ctx, dom, AcceptanceHOOTL); err != nil {
		t.Fatalf("flip after work settles: %v", err)
	}
	if _, err := ds.SetAcceptanceLevel(ctx, dom, AcceptanceHITL); err != nil {
		t.Fatalf("tightening back to hitl must always pass: %v", err)
	}
}

// TestHootlSquadDefaultWorkflowDegrades: a gate-bearing SQUAD DEFAULT (not a
// caller choice) must not brick creation on a hootl project — the pin is
// dropped and the task auto-decomposes, with a warning. An explicit pin still
// fails, because that is a choice the caller can fix.
func TestHootlSquadDefaultWorkflowDegrades(t *testing.T) {
	gs, _, bs, st := bpCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, st, "leader")
	v := seedPublishedContent(t, bs, "gated", gateJSON(leader))
	hootl := seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)

	sq, err := NewSquadService(st, events.NewBus()).Create(ctx, Squad{Name: "crew", LeaderID: leader})
	if err != nil {
		t.Fatalf("create squad: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE squad SET default_workflow_id=? WHERE id=?`, v.BlueprintID, sq.ID); err != nil {
		t.Fatalf("set default workflow: %v", err)
	}

	g, err := gs.Create(ctx, Goal{
		Title: "squad task", Description: "d", ProjectID: hootl,
		AssigneeType: "squad", AssigneeID: sq.ID, Status: "backlog",
	})
	if err != nil {
		t.Fatalf("hootl project must still accept a squad task when the default is unusable: %v", err)
	}
	if g.BlueprintVersionID != "" {
		t.Fatalf("the gate-bearing default must be dropped, pin=%q", g.BlueprintVersionID)
	}
	if g.ExecutionMode != "infer" {
		t.Fatalf("dropping the default must fall back to infer, got %q", g.ExecutionMode)
	}

	// Even an explicit "train" must not survive dropping the pin: there is no
	// subject workflow left to optimise.
	g2, err := gs.Create(ctx, Goal{
		Title: "train", Description: "d", ProjectID: hootl,
		AssigneeType: "squad", AssigneeID: sq.ID, Status: "backlog",
		ExecutionMode: "train",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if g2.BlueprintVersionID != "" || g2.ExecutionMode != "infer" {
		t.Fatalf("dropped default must force infer, pin=%q mode=%q", g2.BlueprintVersionID, g2.ExecutionMode)
	}

	// The same version pinned EXPLICITLY is still a 400.
	if _, err := gs.Create(ctx, Goal{
		Title: "explicit", Description: "d", ProjectID: hootl,
		AssigneeType: "squad", AssigneeID: sq.ID, Status: "backlog",
		BlueprintVersionID: v.ID,
	}); !errors.Is(err, ErrValidation) {
		t.Fatalf("explicit gate pin on hootl must be ErrValidation, got %v", err)
	}
}

// TestScheduleCannotPinGateOnHootlProject: a schedule is a promise too — the
// pin is validated once at save (V7), so it cannot quietly start a run that
// would park on a human gate in a project with nobody staffing one.
func TestScheduleCannotPinGateOnHootlProject(t *testing.T) {
	_, _, bs, st := bpCluster(t)
	ctx := context.Background()
	leader := seedAgent(t, st, "leader")
	v := seedPublishedContent(t, bs, "gated", gateJSON(leader))
	hootl := seedLevelDomain(t, st, "p-hootl", AcceptanceHOOTL)
	sq, err := NewSquadService(st, events.NewBus()).Create(ctx, Squad{Name: "crew", LeaderID: leader})
	if err != nil {
		t.Fatalf("create squad: %v", err)
	}

	_, err = NewScheduleService(st, events.NewBus()).Create(ctx, Schedule{
		Name: "nightly", TitleTemplate: "t", ProjectID: hootl,
		AssigneeType: "squad", AssigneeID: sq.ID,
		BlueprintVersionID: v.ID, CronExpression: "0 9 * * *", Timezone: "UTC",
	})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("gate pin on a hootl schedule must be ErrValidation, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "V7") {
		t.Fatalf("error must name V7, got %v", err)
	}
}
