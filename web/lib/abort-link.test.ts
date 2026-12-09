// 取消合流的单测（Issue #10 复评）：调用方 signal 与内置 30s 预算必须同时生效。
// fetch 只接受一个 signal，所以这条契约只能在合流函数上钉死——api.ts 直接交给
// fetch 的永远是内置 controller.signal。

import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { linkAbort } from "./abort-link.ts";

describe("linkAbort", () => {
  it("调用方取消会掐断内置 controller", () => {
    const caller = new AbortController();
    const inner = new AbortController();
    linkAbort(inner, caller.signal);
    assert.equal(inner.signal.aborted, false);
    caller.abort();
    assert.equal(inner.signal.aborted, true, "caller.abort() 必须传导到内置 controller");
  });

  it("已经取消的 signal 立刻掐断内置 controller", () => {
    const caller = new AbortController();
    caller.abort();
    const inner = new AbortController();
    linkAbort(inner, caller.signal);
    assert.equal(inner.signal.aborted, true);
  });

  it("没有调用方 signal 时不动内置 controller（超时预算才是唯一来源）", () => {
    const inner = new AbortController();
    linkAbort(inner, undefined);
    assert.equal(inner.signal.aborted, false);
    inner.abort();
    assert.equal(inner.signal.aborted, true);
  });

  it("内置 controller 自己超时取消不会污染调用方的 signal", () => {
    const caller = new AbortController();
    const inner = new AbortController();
    linkAbort(inner, caller.signal);
    inner.abort();
    assert.equal(caller.signal.aborted, false);
  });
});