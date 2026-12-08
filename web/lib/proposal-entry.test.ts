import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { isGoalTerminal, proposalEntryVisible, proposalHref } from "./proposal-entry.ts";

describe("isGoalTerminal", () => {
  it("only done/failed/cancelled are terminal", () => {
    assert.equal(isGoalTerminal("done"), true);
    assert.equal(isGoalTerminal("failed"), true);
    assert.equal(isGoalTerminal("cancelled"), true);
    for (const status of ["queued", "running", "review", ""]) {
      assert.equal(isGoalTerminal(status), false);
    }
  });
});

describe("proposalHref", () => {
  it("builds the workflow proposals deep link", () => {
    assert.equal(proposalHref("bp_123"), "/workflows/bp_123#wf-proposals");
  });

  it("returns null when no blueprint can be resolved (no generic entry)", () => {
    assert.equal(proposalHref(""), null);
    assert.equal(proposalHref("   "), null);
    assert.equal(proposalHref(undefined), null);
    assert.equal(proposalHref(null), null);
  });
});

describe("proposalEntryVisible", () => {
  const base = {
    goalStatus: "done",
    sessionBlueprintId: "bp_session",
    goalBlueprintId: "bp_goal",
    proposalsLoaded: true,
    proposalCount: 2,
  };

  it("shows for a terminal goal with loaded, non-empty proposals", () => {
    assert.equal(proposalEntryVisible(base), true);
    assert.equal(proposalEntryVisible({ ...base, goalStatus: "failed" }), true);
    assert.equal(proposalEntryVisible({ ...base, goalStatus: "cancelled" }), true);
  });

  it("hides while the goal is still running", () => {
    for (const goalStatus of ["queued", "running", "review", ""]) {
      assert.equal(proposalEntryVisible({ ...base, goalStatus }), false);
    }
  });

  it("hides when there is no proposal (no dead link)", () => {
    assert.equal(proposalEntryVisible({ ...base, proposalCount: 0 }), false);
  });

  it("does not claim 'no proposal' while the list is still loading", () => {
    assert.equal(proposalEntryVisible({ ...base, proposalsLoaded: false }), false);
  });

  it("falls back from session blueprint to the pinned goal blueprint", () => {
    assert.equal(proposalEntryVisible({ ...base, sessionBlueprintId: "" }), true);
    assert.equal(
      proposalEntryVisible({ ...base, sessionBlueprintId: "", goalBlueprintId: "bp_goal" }),
      true,
    );
  });

  it("hides when neither the session nor the goal has a workflow", () => {
    assert.equal(
      proposalEntryVisible({ ...base, sessionBlueprintId: "", goalBlueprintId: "" }),
      false,
    );
  });
});