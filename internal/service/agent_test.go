package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sinkear/workloop/internal/acp"
	"github.com/Sinkear/workloop/internal/events"
)

// TestDeleteAgentCancelsItsSubGoals: deleting an agent cancels the
// non-terminal sub-goals it executes or verifies — a sub_goal row has no FK
// on assignee/verifier, and a dangling id would make the next enqueue hit
// the run FK and stall the work item forever. Terminal history stays.
func TestDeleteAgentCancelsItsSubGoals(t *testing.T) {
	gs, _, _, st := newTestCluster(t)
	ctx := context.Background()
	owner := seedAgent(t, st, "owner")
	worker := seedAgent(t, st, "worker")
	verifier := seedAgent(t, st, "verifier")
	domID := seedDomain(t, st)

	g, err := gs.Create(ctx, Goal{Title: "g", AssigneeType: "agent", AssigneeID: owner, Status: "active", ProjectID: domID})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	sgRunning, err := gs.CreateSubGoal(ctx, g.ID, "work", "do it", worker, verifier, nil, "agent", owner)
	if err != nil {
		t.Fatalf("create sub-goal: %v", err)
	}
	sgDone, err := gs.CreateSubGoal(ctx, g.ID, "finished", "already verified", worker, "", nil, "agent", owner)
	if err != nil {
		t.Fatalf("create second sub-goal: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE sub_goal SET status='verified' WHERE id=?`, sgDone.ID); err != nil {
		t.Fatal(err)
	}
	// CreateSubGoal enqueues owner runs for the sub-goal assignee; a queued
	// run is live work and would (correctly) block the delete. Finish worker's
	// runs so only the sub-goal cleanup is under test here.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run SET status='completed' WHERE agent_id=? AND status IN ('queued','running')`, worker); err != nil {
		t.Fatal(err)
	}

	// Deleting the worker cancels the running one and leaves verified history.
	bus := events.NewBus()
	as := NewAgentService(st, bus)
	if err := as.Delete(ctx, worker); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	sg1, _ := gs.GetSubGoal(ctx, sgRunning.ID)
	if sg1.Status != "cancelled" {
		t.Fatalf("running sub-goal must be cancelled with its assignee, got %q", sg1.Status)
	}
	sg2, _ := gs.GetSubGoal(ctx, sgDone.ID)
	if sg2.Status != "verified" {
		t.Fatalf("terminal sub-goal history must survive, got %q", sg2.Status)
	}

	// Deleting the VERIFIER likewise stops a sub-goal awaiting its verdict.
	sg3, err := gs.CreateSubGoal(ctx, g.ID, "pending verdict", "x", owner, verifier, nil, "agent", owner)
	if err != nil {
		t.Fatalf("create verifier sub-goal: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE sub_goal SET status='verifying' WHERE id=?`, sg3.ID); err != nil {
		t.Fatal(err)
	}
	if err := as.Delete(ctx, verifier); err != nil {
		t.Fatalf("delete verifier: %v", err)
	}
	sg3After, _ := gs.GetSubGoal(ctx, sg3.ID)
	if sg3After.Status != "cancelled" {
		t.Fatalf("verifying sub-goal must be cancelled with its verifier, got %q", sg3After.Status)
	}
}

// TestSeedStewardForRuntime_Create covers the happy path: no steward exists,
// an active hwcloud runtime is present → SeedStewardForRuntime creates the
// steward agent bound to that exact runtime.
func TestSeedStewardForRuntime_Create(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	bus := events.NewBus()
	agentSvc := NewAgentService(st, bus)

	// Seed a machine + an active runtime named "hwcloud@laptop".
	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rt, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed runtime: %v", err)
	}

	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}

	steward, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward after seed: %v", err)
	}
	if steward.Type != "steward" {
		t.Fatalf("steward type = %q, want steward", steward.Type)
	}
	if steward.RuntimeID != rt.ID {
		t.Fatalf("steward runtime_id = %q, want %q", steward.RuntimeID, rt.ID)
	}
	if steward.Name != "AI SHELL" {
		t.Fatalf("steward name = %q, want AI SHELL", steward.Name)
	}
}

// TestSeedStewardForRuntime_Idempotent covers the idempotent path: a steward
// already exists (even on a different runtime) → SeedStewardForRuntime is a
// no-op, the existing steward is unchanged.
func TestSeedStewardForRuntime_Idempotent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	bus := events.NewBus()
	agentSvc := NewAgentService(st, bus)

	// Seed a machine + two runtimes.
	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rtClaude, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "claude@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed claude runtime: %v", err)
	}
	_, err = NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed hwcloud runtime: %v", err)
	}

	// Pre-create a steward on the claude runtime.
	if err := agentSvc.SeedStewardForRuntime(ctx, "claude@laptop"); err != nil {
		t.Fatalf("pre-seed steward on claude: %v", err)
	}
	steward, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward after pre-seed: %v", err)
	}
	originalRuntimeID := steward.RuntimeID

	// Now call with hwcloud — must be a no-op.
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("second seed (should be no-op): %v", err)
	}
	steward2, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward after second seed: %v", err)
	}
	if steward2.RuntimeID != originalRuntimeID {
		t.Fatalf("steward runtime changed: %q → %q (must be unchanged)", originalRuntimeID, steward2.RuntimeID)
	}
	if steward2.RuntimeID != rtClaude.ID {
		t.Fatalf("steward should still be on claude runtime, got %q", steward2.RuntimeID)
	}
}

// TestSeedStewardForRuntime_RuntimeNotFound covers the error path: the named
// runtime doesn't exist or isn't active → SeedStewardForRuntime returns an
// error, no steward is created.
func TestSeedStewardForRuntime_RuntimeNotFound(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	// No runtime at all.
	err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@ghost")
	if err == nil {
		t.Fatal("expected error for non-existent runtime, got nil")
	}

	// Steward must not have been created.
	if _, err := agentSvc.GetSteward(ctx); err == nil {
		t.Fatal("steward should not exist after failed seed")
	}

	// Runtime exists but is absent (not active).
	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO runtime (id,name,machine_id,status,created_at) VALUES ('rt1','hwcloud@laptop','m1','absent',?)`,
		now()); err != nil {
		t.Fatalf("seed absent runtime: %v", err)
	}
	err = agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop")
	if err == nil {
		t.Fatal("expected error for absent runtime, got nil")
	}
	if _, err := agentSvc.GetSteward(ctx); err == nil {
		t.Fatal("steward should not exist after failed seed on absent runtime")
	}
}

// TestSeedStewardForRuntime_PublishesAgentCreated verifies the bug fix: the
// steward is seeded AFTER daemon startup (when a machine registers via
// server.go seedStewardIfCLI), so recoverWorkers — which ran once at boot
// before the steward existed — will not build its worker. The only live-create
// signal is the agent:created event (same as the user-facing Create path); if
// insertSteward forgets to publish it, the steward's runs queue forever
// (dispatchOnce only claims for agents with a worker in d.workers).
func TestSeedStewardForRuntime_PublishesAgentCreated(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	bus := events.NewBus()
	agentSvc := NewAgentService(st, bus)

	// Capture agent:created events. Publish fans out in its own goroutine, so a
	// buffered channel + a brief wait keeps the assertion deterministic.
	got := make(chan Agent, 4)
	bus.Subscribe("agent:created", func(_ context.Context, e events.Event) {
		if a, ok := e.Payload.(Agent); ok {
			got <- a
		}
	})

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rt, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed runtime: %v", err)
	}

	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}

	// The seed must have published exactly one agent:created carrying the
	// steward row (id + type + runtime binding) — the same contract as Create,
	// so onAgentCreated can build the worker.
	select {
	case a := <-got:
		if a.Type != "steward" {
			t.Fatalf("event agent type = %q, want steward", a.Type)
		}
		if a.Name != "AI SHELL" {
			t.Fatalf("event agent name = %q, want AI SHELL", a.Name)
		}
		if a.RuntimeID != rt.ID {
			t.Fatalf("event agent runtime_id = %q, want %q", a.RuntimeID, rt.ID)
		}
		if a.MaxConcurrent != 3 {
			t.Fatalf("event agent max_concurrent = %d, want 3", a.MaxConcurrent)
		}
		// The id must match the persisted row — onAgentCreated keys the worker
		// by this id, so a stale/mismatched id would build a worker nobody can
		// claim through.
		steward, err := agentSvc.GetSteward(ctx)
		if err != nil {
			t.Fatalf("get steward after seed: %v", err)
		}
		if a.ID != steward.ID {
			t.Fatalf("event agent id = %q, want persisted %q", a.ID, steward.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("agent:created not published after seed — steward worker will not be built")
	}

	// A second seed is a self-heal check (steward already exists on an active
	// runtime): it must NOT republish, or the daemon would rebuild a worker
	// that already exists.
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("second seed (should be no-op): %v", err)
	}
	select {
	case extra := <-got:
		t.Fatalf("idempotent seed republished agent:created for %q — should be silent", extra.ID)
	default:
	}
}

// TestSeedStewardForRuntime_SelfHealsWhenRuntimeAbsent covers the machine-
// rename case: the steward was bound to hwcloud@old (now absent), a fresh
// hwcloud@new is active. SeedStewardForRuntime must reassign the steward to
// an active runtime instead of leaving it on the dead one (the claim gate
// would block its runs forever).
func TestSeedStewardForRuntime_SelfHealsWhenRuntimeAbsent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rtOld, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@old", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed old runtime: %v", err)
	}
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@old"); err != nil {
		t.Fatalf("seed steward on old: %v", err)
	}
	steward, _ := agentSvc.GetSteward(ctx)
	if steward.RuntimeID != rtOld.ID {
		t.Fatalf("steward runtime = %q, want %q", steward.RuntimeID, rtOld.ID)
	}

	// The machine renames: old runtime goes absent, new one appears active.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE runtime SET status='absent' WHERE id=?`, rtOld.ID); err != nil {
		t.Fatal(err)
	}
	rtNew, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@new", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed new runtime: %v", err)
	}

	// The register/probe_update path calls this with the NEW runtime name.
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@new"); err != nil {
		t.Fatalf("self-heal seed: %v", err)
	}
	stewardAfter, _ := agentSvc.GetSteward(ctx)
	if stewardAfter.RuntimeID != rtNew.ID {
		t.Fatalf("steward runtime = %q, want %q (self-heal should reassign to the active runtime)",
			stewardAfter.RuntimeID, rtNew.ID)
	}
}

// TestSeedStewardForRuntime_SelfHealWaitsWhenNoHwcloud covers the edge case:
// the steward's runtime is absent and NO other hwcloud runtime exists. The
// seed must return nil (the steward stays on the dead runtime, unavailable,
// waiting for hwcloud to reappear) rather than erroring or migrating to a
// non-hwcloud runtime.
func TestSeedStewardForRuntime_SelfHealWaitsWhenNoHwcloud(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rt, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE runtime SET status='absent' WHERE id=?`, rt.ID); err != nil {
		t.Fatal(err)
	}
	// No hwcloud runtime available — steward waits (nil, not error).
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("self-heal with no hwcloud should wait silently, got err: %v", err)
	}
	// Steward must still be on the dead runtime (not migrated, not deleted).
	steward, _ := agentSvc.GetSteward(ctx)
	if steward.RuntimeID != rt.ID {
		t.Fatalf("steward runtime = %q, want %q (should stay on dead runtime while waiting)",
			steward.RuntimeID, rt.ID)
	}
}

// TestEnsureStewardRuntime_NoSteward confirms EnsureStewardRuntime returns
// ErrNotFound (not a silent nil) when no steward exists — the probe_update
// path (seedStewardIfCLI's else branch) relies on this to distinguish "no
// steward to heal" from "healed successfully".
func TestEnsureStewardRuntime_NoSteward(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	err := agentSvc.EnsureStewardRuntime(ctx)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("EnsureStewardRuntime with no steward: err = %v, want ErrNotFound", err)
	}
}

// TestEnsureStewardRuntime_MigratesWhenMachineOffline covers the machine-
// offline case: the steward's runtime is still 'active' in the runtime table,
// but the owning machine went offline (heartbeat lost). EnsureStewardRuntime
// must see the machine is offline (via the LEFT JOIN, same as the claim gate)
// and migrate the steward to a runtime on a connected machine.
func TestEnsureStewardRuntime_MigratesWhenMachineOffline(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	// Machine A (will go offline) + Machine B (stays connected).
	if err := NewMachineService(st).Register(ctx, Machine{ID: "mA", Name: "hostA", Hostname: "hA"}, "[]"); err != nil {
		t.Fatalf("seed machine A: %v", err)
	}
	if err := NewMachineService(st).Register(ctx, Machine{ID: "mB", Name: "hostB", Hostname: "hB"}, "[]"); err != nil {
		t.Fatalf("seed machine B: %v", err)
	}
	rtA, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@hostA", MachineID: "mA"})
	if err != nil {
		t.Fatalf("seed runtime A: %v", err)
	}
	rtB, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@hostB", MachineID: "mB"})
	if err != nil {
		t.Fatalf("seed runtime B: %v", err)
	}

	// Steward starts on machine A's runtime.
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@hostA"); err != nil {
		t.Fatalf("seed steward on A: %v", err)
	}
	steward, _ := agentSvc.GetSteward(ctx)
	if steward.RuntimeID != rtA.ID {
		t.Fatalf("steward runtime = %q, want %q", steward.RuntimeID, rtA.ID)
	}

	// Machine A goes offline (heartbeat lost — MarkStale flips it).
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE machine SET status='offline' WHERE id='mA'`); err != nil {
		t.Fatal(err)
	}

	// EnsureStewardRuntime must see machine A is offline → migrate to B.
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("ensure steward runtime: %v", err)
	}
	stewardAfter, _ := agentSvc.GetSteward(ctx)
	if stewardAfter.RuntimeID != rtB.ID {
		t.Fatalf("steward runtime = %q, want %q (should migrate to connected machine B)",
			stewardAfter.RuntimeID, rtB.ID)
	}
}

// TestEnsureStewardRuntime_NoMigrationWhenMachineConnected is the regression
// guard: when the steward's runtime is active AND its machine is connected,
// EnsureStewardRuntime must be a no-op (don't migrate a healthy steward).
func TestEnsureStewardRuntime_NoMigrationWhenMachineConnected(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rt, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}
	steward, _ := agentSvc.GetSteward(ctx)
	if steward.RuntimeID != rt.ID {
		t.Fatalf("steward runtime = %q, want %q", steward.RuntimeID, rt.ID)
	}

	// Machine is connected, runtime is active — no-op.
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("ensure steward runtime: %v", err)
	}
	stewardAfter, _ := agentSvc.GetSteward(ctx)
	if stewardAfter.RuntimeID != rt.ID {
		t.Fatalf("steward runtime changed: %q → %q (healthy steward must not migrate)",
			rt.ID, stewardAfter.RuntimeID)
	}
}

// TestEnsureStewardRuntime_WaitsWhenOnlyMachineOffline verifies that when
// the steward's runtime is on an offline machine and no other hwcloud
// runtime on a connected machine exists, EnsureStewardRuntime returns nil
// (the steward waits, staying on the dead runtime) rather than erroring.
func TestEnsureStewardRuntime_WaitsWhenOnlyMachineOffline(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	// One machine, offline, with an active hwcloud runtime.
	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	if _, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"}); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE machine SET status='offline' WHERE id='m1'`); err != nil {
		t.Fatal(err)
	}

	// Steward on the offline machine's runtime → EnsureStewardRuntime tries
	// firstHwcloudRuntimeID → no hwcloud on a connected machine → wait (nil).
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("expected nil when no hwcloud on connected machine, got: %v", err)
	}
}

// TestEnsureStewardRuntime_NoMigrationToNonHwcloud verifies that when the
// steward's hwcloud runtime is absent and only a non-hwcloud runtime (e.g.
// claude) is active on a connected machine, EnsureStewardRuntime does NOT
// migrate to it — the steward waits for hwcloud to reappear.
func TestEnsureStewardRuntime_NoMigrationToNonHwcloud(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	rtHwcloud, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed hwcloud runtime: %v", err)
	}
	rtClaude, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "claude@laptop", MachineID: "m1"})
	if err != nil {
		t.Fatalf("seed claude runtime: %v", err)
	}

	// Steward starts on hwcloud.
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}
	steward, _ := agentSvc.GetSteward(ctx)
	if steward.RuntimeID != rtHwcloud.ID {
		t.Fatalf("steward runtime = %q, want %q", steward.RuntimeID, rtHwcloud.ID)
	}

	// hwcloud goes absent; claude is still active + connected.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE runtime SET status='absent' WHERE id=?`, rtHwcloud.ID); err != nil {
		t.Fatal(err)
	}

	// EnsureStewardRuntime must NOT migrate to claude — return nil, stay on dead hwcloud.
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("ensure steward runtime: %v", err)
	}
	stewardAfter, _ := agentSvc.GetSteward(ctx)
	if stewardAfter.RuntimeID != rtHwcloud.ID {
		t.Fatalf("steward must stay on dead hwcloud runtime, got %q (must not migrate to non-hwcloud %q)",
			stewardAfter.RuntimeID, rtClaude.ID)
	}
}

// TestStewardPromptMigration: the platform persona now lives in the chat
// prefix, not in the agent row. A fresh steward must store an empty prompt; an
// old row that carries only the historical default must be cleared on boot; a
// user-authored addendum must survive untouched.
func TestStewardPromptMigration(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := NewMachineService(st).Register(ctx, Machine{ID: "m1", Name: "laptop", Hostname: "h"}, "[]"); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	if _, err := NewRuntimeService(st).Create(ctx, Runtime{Name: "hwcloud@laptop", MachineID: "m1"}); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	if err := agentSvc.SeedStewardForRuntime(ctx, "hwcloud@laptop"); err != nil {
		t.Fatalf("seed steward: %v", err)
	}
	steward, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward: %v", err)
	}
	if steward.SystemPrompt != "" {
		t.Fatalf("new steward DB prompt = %q, want empty (platform prefix owns the persona)", steward.SystemPrompt)
	}

	setPrompt := func(value string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`UPDATE agent SET system_prompt=? WHERE id=?`, value, steward.ID); err != nil {
			t.Fatalf("set prompt: %v", err)
		}
	}
	getPrompt := func() string {
		t.Helper()
		got, err := agentSvc.GetSteward(ctx)
		if err != nil {
			t.Fatalf("get steward: %v", err)
		}
		return got.SystemPrompt
	}

	setPrompt(legacyStewardSystemPrompt)
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE agent SET description=? WHERE id=?`, legacyStewardDescription, steward.ID); err != nil {
		t.Fatalf("set legacy description: %v", err)
	}
	if err := agentSvc.SeedSteward(ctx); err != nil {
		t.Fatalf("migrate legacy prompt: %v", err)
	}
	if got := getPrompt(); got != "" {
		t.Fatalf("legacy default prompt survived migration: %q", got)
	}
	reloaded, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward after description migration: %v", err)
	}
	if reloaded.Description != stewardDescription {
		t.Fatalf("legacy description = %q, want %q", reloaded.Description, stewardDescription)
	}

	const custom = "用户自定义补充：回答前先列证据。"
	setPrompt(custom)
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE agent SET description=? WHERE id=?`, "用户自定义管家描述", steward.ID); err != nil {
		t.Fatalf("set custom description: %v", err)
	}
	if err := agentSvc.SeedSteward(ctx); err != nil {
		t.Fatalf("reseed with custom prompt: %v", err)
	}
	if got := getPrompt(); got != custom {
		t.Fatalf("custom prompt = %q, want %q", got, custom)
	}
	reloaded, err = agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward after custom reseed: %v", err)
	}
	if reloaded.Description != "用户自定义管家描述" {
		t.Fatalf("custom description = %q, want preserved", reloaded.Description)
	}
}

// Create accepts an empty runtime_id (the agent is not dispatchable yet) and
// always creates an ordinary user agent, never a builtin role.
func TestCreateAgentAllowsEmptyRuntime(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	a, err := agentSvc.Create(ctx, Agent{Name: "pending", RuntimeID: ""})
	if err != nil {
		t.Fatalf("create agent without runtime: %v", err)
	}
	if a.RuntimeID != "" {
		t.Fatalf("runtime_id = %q, want empty", a.RuntimeID)
	}
	if a.BuiltinRole != "" {
		t.Fatalf("builtin_role = %q, want empty", a.BuiltinRole)
	}
	got, err := agentSvc.Get(ctx, a.ID)
	if err != nil {
		t.Fatalf("get created agent: %v", err)
	}
	if got.RuntimeID != "" || got.BuiltinRole != "" {
		t.Fatalf("reloaded agent = %+v, want empty runtime and builtin role", got)
	}
	// A non-empty but unknown runtime still fails.
	if _, err := agentSvc.Create(ctx, Agent{Name: "bad", RuntimeID: "rt-missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown runtime: err = %v, want ErrNotFound", err)
	}
}

// Update accepts clearing the runtime to an empty string and cannot repurpose
// a builtin role through the API.
func TestUpdateAgentAllowsEmptyRuntimeAndKeepsBuiltinRole(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO runtime (id,name,args,env,status,created_at)
		 VALUES ('rt-hw','hwcloud@box','[]','{}','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	agentSvc := NewAgentService(st, events.NewBus())
	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	list, _ := agentSvc.List(ctx)
	var executor *Agent
	for i := range list {
		if list[i].BuiltinRole == BuiltinRoleExecutor {
			executor = &list[i]
			break
		}
	}
	if executor == nil {
		t.Fatalf("executor not seeded: %+v", list)
	}
	updated, err := agentSvc.Update(ctx, executor.ID, Agent{
		Name:          executor.Name,
		Type:          "steward",
		BuiltinRole:   BuiltinRoleProposer,
		Description:   executor.Description,
		RuntimeID:     "",
		SystemPrompt:  "",
		Env:           map[string]string{},
		McpServers:    []acp.McpServer{},
		Skills:        []string{},
		MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatalf("update executor: %v", err)
	}
	if updated.RuntimeID != "" {
		t.Fatalf("runtime_id = %q, want empty (cleared)", updated.RuntimeID)
	}
	if updated.BuiltinRole != BuiltinRoleExecutor {
		t.Fatalf("builtin_role = %q, want executor (API must not rewrite it)", updated.BuiltinRole)
	}
	if updated.Type != "standard" {
		t.Fatalf("type = %q, want standard (builtin type is immutable)", updated.Type)
	}
}

// The daemon boot path creates all four global roles even with no runtime.
// A second call is idempotent and never overwrites user-edited copy.
func TestSeedBuiltinAgentsWithoutRuntimeIsIdempotent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())

	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	list, err := agentSvc.List(ctx)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("seeded %d agents, want 4: %+v", len(list), list)
	}
	byRole := map[string]*Agent{}
	for i := range list {
		a := &list[i]
		byRole[a.BuiltinRole] = a
		if a.RuntimeID != "" {
			t.Fatalf("%s runtime_id = %q, want empty without a runtime", a.BuiltinRole, a.RuntimeID)
		}
	}
	for _, role := range []string{BuiltinRoleSteward, BuiltinRoleExecutor, BuiltinRoleJudge, BuiltinRoleProposer} {
		if byRole[role] == nil {
			t.Fatalf("builtin role %q was not seeded: %+v", role, list)
		}
	}
	if byRole[BuiltinRoleSteward].Name != "AI SHELL" {
		t.Fatalf("steward name = %q, want AI SHELL", byRole[BuiltinRoleSteward].Name)
	}
	if byRole[BuiltinRoleExecutor].Name != "执行器" ||
		byRole[BuiltinRoleJudge].Name != "判读者" ||
		byRole[BuiltinRoleProposer].Name != "提案者" {
		t.Fatalf("builtin names = %q/%q/%q", byRole[BuiltinRoleExecutor].Name, byRole[BuiltinRoleJudge].Name, byRole[BuiltinRoleProposer].Name)
	}
	if byRole[BuiltinRoleExecutor].Description == "" ||
		byRole[BuiltinRoleJudge].Description == "" ||
		byRole[BuiltinRoleProposer].Description == "" {
		t.Fatalf("builtin descriptions must be seeded: %+v", list)
	}

	// User edits survive a reseed: name, description and system_prompt.
	executor := byRole[BuiltinRoleExecutor]
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE agent SET name=?, description=?, system_prompt=? WHERE id=?`,
		"我的执行器", "用户改过的描述", "用户改过的提示词", executor.ID); err != nil {
		t.Fatalf("edit executor: %v", err)
	}
	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("reseed builtin agents: %v", err)
	}
	got, err := agentSvc.Get(ctx, executor.ID)
	if err != nil {
		t.Fatalf("reload executor: %v", err)
	}
	if got.Name != "我的执行器" || got.Description != "用户改过的描述" || got.SystemPrompt != "用户改过的提示词" {
		t.Fatalf("reseed overwrote user copy: %+v", got)
	}
	again, _ := agentSvc.List(ctx)
	if len(again) != 4 {
		t.Fatalf("reseed created duplicates: %d agents", len(again))
	}
}

// With an active hwcloud runtime, all four seeded agents are bound to it.
func TestSeedBuiltinAgentsBindsAvailableRuntime(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO runtime (id,name,args,env,status,created_at)
		 VALUES ('rt-hw','hwcloud@box','[]','{}','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	agentSvc := NewAgentService(st, events.NewBus())
	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	list, _ := agentSvc.List(ctx)
	if len(list) != 4 {
		t.Fatalf("seeded %d agents, want 4", len(list))
	}
	for _, a := range list {
		if a.RuntimeID != "rt-hw" {
			t.Fatalf("%s runtime_id = %q, want rt-hw", a.BuiltinRole, a.RuntimeID)
		}
	}
}

// A user agent that already owns a builtin name is not hijacked: the builtin
// role is recorded under a suffixed name and the user's row stays ordinary.
func TestSeedBuiltinAgentsDoesNotHijackUserName(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())
	user, err := agentSvc.Create(ctx, Agent{Name: "执行器", RuntimeID: ""})
	if err != nil {
		t.Fatalf("create user agent: %v", err)
	}
	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	list, _ := agentSvc.List(ctx)
	var builtin *Agent
	for i := range list {
		if list[i].BuiltinRole == BuiltinRoleExecutor {
			builtin = &list[i]
		}
	}
	if builtin == nil {
		t.Fatalf("executor role not seeded: %+v", list)
	}
	if builtin.ID == user.ID || builtin.Name != "执行器（内置）" {
		t.Fatalf("builtin executor = %+v, want separate row named 执行器（内置）", builtin)
	}
	reloadedUser, err := agentSvc.Get(ctx, user.ID)
	if err != nil {
		t.Fatalf("reload user agent: %v", err)
	}
	if reloadedUser.Name != "执行器" || reloadedUser.BuiltinRole != "" {
		t.Fatalf("user agent was hijacked: %+v", reloadedUser)
	}
}

// A steward row seeded before builtin_role existed is tagged by the seed and
// reused, not duplicated.
func TestSeedBuiltinAgentsBackfillsLegacySteward(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,runtime_id,created_at)
		 VALUES ('legacy-steward','AI SHELL','steward','','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy steward: %v", err)
	}
	agentSvc := NewAgentService(st, events.NewBus())
	if err := agentSvc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	steward, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward: %v", err)
	}
	if steward.ID != "legacy-steward" || steward.BuiltinRole != BuiltinRoleSteward {
		t.Fatalf("legacy steward = %+v, want tagged in place", steward)
	}
	list, _ := agentSvc.List(ctx)
	if len(list) != 4 {
		t.Fatalf("seeded %d agents, want 4 (legacy steward reused)", len(list))
	}
}

// SeedSteward creates an empty-runtime steward when no runtime exists, and
// EnsureStewardRuntime stays quiet until one appears, then binds it.
func TestSeedStewardWithoutRuntime(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	agentSvc := NewAgentService(st, events.NewBus())
	if err := agentSvc.SeedSteward(ctx); err != nil {
		t.Fatalf("seed steward without runtime: %v", err)
	}
	steward, err := agentSvc.GetSteward(ctx)
	if err != nil {
		t.Fatalf("get steward: %v", err)
	}
	if steward.RuntimeID != "" {
		t.Fatalf("steward runtime_id = %q, want empty", steward.RuntimeID)
	}
	if steward.BuiltinRole != BuiltinRoleSteward {
		t.Fatalf("steward builtin_role = %q, want steward", steward.BuiltinRole)
	}
	// No runtime to fill: quietly wait, do not report a dead runtime.
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("ensure steward runtime without a runtime: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO runtime (id,name,args,env,status,created_at)
		 VALUES ('rt-late','hwcloud@late','[]','{}','active','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed late runtime: %v", err)
	}
	if err := agentSvc.EnsureStewardRuntime(ctx); err != nil {
		t.Fatalf("ensure steward runtime after runtime appears: %v", err)
	}
	steward, _ = agentSvc.GetSteward(ctx)
	if steward.RuntimeID != "rt-late" {
		t.Fatalf("steward runtime_id = %q, want rt-late", steward.RuntimeID)
	}
}

// Creating type=steward through the API adopts the singleton builtin identity
// when none exists, and rejects a second steward. This keeps GetSteward's
// single-instance invariant intact even on a manual/legacy setup path.
func TestCreateStewardAdoptsBuiltinRoleAndRejectsSecond(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	svc := NewAgentService(st, events.NewBus())

	first, err := svc.Create(ctx, Agent{Name: "manual steward", Type: "steward"})
	if err != nil {
		t.Fatalf("create first steward: %v", err)
	}
	if first.BuiltinRole != BuiltinRoleSteward {
		t.Fatalf("first steward builtin_role = %q, want %q", first.BuiltinRole, BuiltinRoleSteward)
	}
	got, err := svc.GetSteward(ctx)
	if err != nil || got.ID != first.ID {
		t.Fatalf("GetSteward = %+v err=%v, want %s", got, err, first.ID)
	}

	if _, err := svc.Create(ctx, Agent{Name: "second steward", Type: "steward"}); err == nil {
		t.Fatal("a second steward create must be rejected")
	}
}

// GetSteward resolves by builtin_role first. A user row with type=steward and
// no builtin_role (created before the migration) must not shadow the singleton
// even if it is older.
func TestGetStewardPrefersBuiltinRoleOverLegacyType(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,builtin_role,runtime_id,max_concurrent,created_at)
		 VALUES ('user-steward','user steward','steward','','',1,'2020-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy user steward: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,builtin_role,runtime_id,max_concurrent,created_at)
		 VALUES ('builtin-steward','AI SHELL','steward','steward','',1,'2021-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed builtin steward: %v", err)
	}

	got, err := NewAgentService(st, events.NewBus()).GetSteward(ctx)
	if err != nil {
		t.Fatalf("GetSteward: %v", err)
	}
	if got.ID != "builtin-steward" {
		t.Fatalf("GetSteward picked %q, want the builtin_role=steward row", got.ID)
	}
}

// Builtin roles are global singletons: Delete refuses them and DeleteImpact
// surfaces the same reason to the confirm dialog.
func TestDeleteRejectsBuiltinRole(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	svc := NewAgentService(st, events.NewBus())
	if err := svc.SeedBuiltinAgents(ctx); err != nil {
		t.Fatalf("seed builtin agents: %v", err)
	}
	executor, err := svc.getByBuiltinRole(ctx, BuiltinRoleExecutor)
	if err != nil {
		t.Fatalf("load builtin executor: %v", err)
	}

	err = svc.Delete(ctx, executor.ID)
	if err == nil {
		t.Fatal("deleting a builtin role must be rejected")
	}
	if code := codedCode(err); code != CodeValidation {
		t.Fatalf("delete error code = %q, want %q (err=%v)", code, CodeValidation, err)
	}

	imp, err := svc.DeleteImpact(ctx, executor.ID)
	if err != nil {
		t.Fatalf("delete impact: %v", err)
	}
	if imp.CanDelete || len(imp.Blockers) == 0 || imp.Blockers[0].Kind != "builtin_role" {
		t.Fatalf("delete impact must report builtin_role blocker, got %+v", imp)
	}
}
