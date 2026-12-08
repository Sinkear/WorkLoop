import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  draftDeleteErrorText,
  draftDeleteSuccessText,
  removeVersionFromDetail,
} from "./draft-delete-feedback.ts";
import type { BlueprintDetail, BlueprintVersion } from "./types.ts";

// ApiError 的形状（message + status + code）：测试只用形状，不去加载
// api.ts 的整条模块（它会牵出 Next 运行时依赖）。
class FakeApiError extends Error {
  status: number;
  code: string | null;
  constructor(code: string, message: string, status: number) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

function version(
  id: string,
  n: number,
  status: BlueprintVersion["status"]
): BlueprintVersion {
  return {
    id,
    blueprint_id: "bp1",
    version: n,
    status,
    content: "{}",
    content_hash: "h",
    changelog: "",
    created_at: "2026-12-01T00:00:00Z",
    published_at: status === "published" ? "2026-12-01T00:00:00Z" : "",
  };
}

function detail(): BlueprintDetail {
  return {
    blueprint: {
      id: "bp1",
      squad_id: "sq1",
      name: "w",
      version_count: 3,
    } as unknown as BlueprintDetail["blueprint"],
    versions: [version("v3", 3, "draft"), version("v2", 2, "published"), version("v1", 1, "published")],
  };
}

describe("removeVersionFromDetail", () => {
  it("只摘掉被删的那份草稿，已发布版本原样保留", () => {
    const before = detail();
    const after = removeVersionFromDetail(before, "v3");
    assert.ok(after);
    assert.deepEqual(
      after.versions.map((v) => v.id),
      ["v2", "v1"]
    );
    assert.equal(after.versions.filter((v) => v.status === "published").length, 2);
    // 原对象不被就地改写，避免 React Query 缓存被判为同一份数据
    assert.equal(before.versions.length, 3);
  });

  it("缓存里没有该版本时原样返回（引用不变）", () => {
    const before = detail();
    assert.equal(removeVersionFromDetail(before, "missing"), before);
  });

  it("详情尚未加载时不构造假数据", () => {
    assert.equal(removeVersionFromDetail(undefined, "v3"), undefined);
  });
});

describe("draftDeleteSuccessText", () => {
  it("带版本号说明删掉了哪一份草稿，并点明已发布版本未受影响", () => {
    const text = draftDeleteSuccessText(3);
    assert.match(text, /已删除草稿/);
    assert.match(text, /v3/);
    assert.match(text, /已发布版本/);
  });
});

describe("draftDeleteErrorText", () => {
  it("409 引用/发布拒绝：原样透出服务端原因并标明被拒绝", () => {
    const err = new FakeApiError(
      "conflict",
      "v3 is still referenced (1 goal(s) pinned, 0 proposal(s)) — resolve those before deleting it",
      409
    );
    const text = draftDeleteErrorText(err);
    assert.match(text, /拒绝/);
    assert.match(text, /still referenced/);
  });

  it("404 已不存在：说明草稿可能已被删除，而不是再次无反应", () => {
    const text = draftDeleteErrorText(new FakeApiError("not_found", "blueprint version not found", 404));
    assert.match(text, /不存在/);
    assert.match(text, /not found/);
  });

  it("普通错误（网络/未知）保留原始信息，不吞掉原因", () => {
    const text = draftDeleteErrorText(new Error("Failed to fetch"));
    assert.match(text, /Failed to fetch/);
  });

  it("非 Error 抛出值也给出可读文本", () => {
    assert.equal(draftDeleteErrorText("boom"), "boom");
  });
});