import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  hashForTab,
  stripTabFromSearch,
  tabFromHash,
  tabFromLocation,
  tabFromSearch,
  tabUrl,
} from "./workflow-tab.ts";

describe("tabFromHash", () => {
  it("reads #wf-proposals (the deep link the conversation entry points at)", () => {
    assert.equal(tabFromHash("#wf-proposals"), "proposals");
  });

  it("reads the other tabs", () => {
    assert.equal(tabFromHash("#wf-spec"), "spec");
    assert.equal(tabFromHash("#wf-reviews"), "reviews");
    assert.equal(tabFromHash("#wf-ab"), "ab");
  });

  it("ignores unknown or empty hashes", () => {
    assert.equal(tabFromHash(""), null);
    assert.equal(tabFromHash("#"), null);
    assert.equal(tabFromHash("#wf-nope"), null);
    assert.equal(tabFromHash("#proposals"), null);
    assert.equal(tabFromHash(null), null);
  });
});

describe("tabFromSearch", () => {
  it("reads ?tab=proposals and tolerates extra params", () => {
    assert.equal(tabFromSearch("?tab=proposals"), "proposals");
    assert.equal(tabFromSearch("?x=1&tab=reviews"), "reviews");
  });

  it("ignores unknown values", () => {
    assert.equal(tabFromSearch(""), null);
    assert.equal(tabFromSearch("?tab=unknown"), null);
    assert.equal(tabFromSearch("?other=proposals"), null);
  });
});

describe("tabFromLocation", () => {
  it("prefers the hash over the query", () => {
    assert.equal(tabFromLocation("#wf-proposals", "?tab=ab"), "proposals");
  });

  it("falls back to the query and then to spec", () => {
    assert.equal(tabFromLocation("", "?tab=proposals"), "proposals");
    assert.equal(tabFromLocation("", ""), "spec");
    assert.equal(tabFromLocation(null, null), "spec");
  });
});

describe("hashForTab", () => {
  it("keeps refreshable deep links for non-default tabs", () => {
    assert.equal(hashForTab("proposals"), "#wf-proposals");
    assert.equal(hashForTab("reviews"), "#wf-reviews");
  });

  it("drops the hash on the default tab", () => {
    assert.equal(hashForTab("spec"), "");
  });
});

describe("stripTabFromSearch", () => {
  it("removes only the tab param", () => {
    assert.equal(stripTabFromSearch("?tab=proposals"), "");
    assert.equal(stripTabFromSearch("?tab=proposals&status=done"), "?status=done");
    assert.equal(stripTabFromSearch("?status=done&tab=ab"), "?status=done");
    assert.equal(stripTabFromSearch("?status=done"), "?status=done");
    assert.equal(stripTabFromSearch(""), "");
  });
});

describe("tabUrl", () => {
  it("writes the tab as hash and drops the stale query param", () => {
    assert.equal(tabUrl("/workflows/bp_1", "?tab=proposals", "spec"), "/workflows/bp_1");
    assert.equal(tabUrl("/workflows/bp_1", "?tab=spec", "proposals"), "/workflows/bp_1#wf-proposals");
    assert.equal(tabUrl("/workflows/bp_1", "?status=done", "reviews"), "/workflows/bp_1?status=done#wf-reviews");
  });
});