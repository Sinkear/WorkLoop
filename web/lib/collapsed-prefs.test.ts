import { describe, it, beforeEach, afterEach } from "node:test";
import assert from "node:assert/strict";
import {
  collapsedStorageKey,
  readCollapsedFlag,
  writeCollapsedFlag,
} from "./collapsed-prefs.ts";

// 用一个最小 localStorage 替身挂到全局 window 上：本模块只依赖
// window.localStorage 的 getItem/setItem/removeItem 三个方法，
// 不牵入浏览器运行时。
class FakeStorage {
  private map = new Map<string, string>();
  get length() {
    return this.map.size;
  }
  clear() {
    this.map.clear();
  }
  getItem(key: string) {
    return this.map.has(key) ? (this.map.get(key) as string) : null;
  }
  setItem(key: string, value: string) {
    this.map.set(key, value);
  }
  removeItem(key: string) {
    this.map.delete(key);
  }
  key(index: number) {
    return Array.from(this.map.keys())[index] ?? null;
  }
}

const g = globalThis as unknown as { window?: unknown };
const originalWindow = g.window;

function installWindow(storage: unknown) {
  g.window = { localStorage: storage };
}

beforeEach(() => {
  installWindow(new FakeStorage());
});

afterEach(() => {
  if (originalWindow === undefined) delete g.window;
  else g.window = originalWindow;
});

describe("collapsedStorageKey", () => {
  it("以固定前缀 + group.key 生成存储键", () => {
    assert.equal(collapsedStorageKey("wf-1"), "loop-collapsed:wf-1");
  });

  it("group.key 含空格/斜杠/井号等特殊字符时仍得到合法且可复现的键", () => {
    const key = "项目 A/训练#轮 1";
    const storageKey = collapsedStorageKey(key);
    assert.ok(storageKey.startsWith("loop-collapsed:"));
    // 同一 key 结果可复现，且编码后不含原始的空格/斜杠/井号（百分号是转义本身，允许出现）
    assert.equal(storageKey, collapsedStorageKey(key));
    assert.doesNotMatch(storageKey.slice("loop-collapsed:".length), /[\s/#]/);
  });

  it("不同 group.key 生成不同存储键（各项目互不串号）", () => {
    assert.notEqual(collapsedStorageKey("wf-1"), collapsedStorageKey("wf-2"));
  });
});

describe("readCollapsedFlag", () => {
  it("无记录时回落默认展开（false）", () => {
    assert.equal(readCollapsedFlag("wf-1"), false);
  });

  it("写入收起后再读回为 true", () => {
    writeCollapsedFlag("wf-1", true);
    assert.equal(readCollapsedFlag("wf-1"), true);
  });

  it("写回展开后重新读取为 false", () => {
    writeCollapsedFlag("wf-1", true);
    writeCollapsedFlag("wf-1", false);
    assert.equal(readCollapsedFlag("wf-1"), false);
  });

  it("按 group.key 独立记忆，互不影响", () => {
    writeCollapsedFlag("wf-1", true);
    assert.equal(readCollapsedFlag("wf-1"), true);
    assert.equal(readCollapsedFlag("wf-2"), false);
  });

  it("SSR 阶段（无 window）取默认展开且不抛错", () => {
    delete g.window;
    assert.equal(readCollapsedFlag("wf-1"), false);
  });

  it("localStorage 读取抛错时回落展开，不把异常抛给组件", () => {
    installWindow({
      getItem() {
        throw new Error("SecurityError");
      },
      setItem() {},
      removeItem() {},
    });
    assert.equal(readCollapsedFlag("wf-1"), false);
  });
});

describe("writeCollapsedFlag", () => {
  it("SSR 阶段（无 window）静默跳过，不抛错", () => {
    delete g.window;
    assert.doesNotThrow(() => writeCollapsedFlag("wf-1", true));
  });

  it("隐私模式/配额满导致写入抛错时静默降级，不影响交互", () => {
    installWindow({
      getItem() {
        return null;
      },
      setItem() {
        throw new Error("QuotaExceededError");
      },
      removeItem() {
        throw new Error("QuotaExceededError");
      },
    });
    assert.doesNotThrow(() => writeCollapsedFlag("wf-1", true));
    assert.doesNotThrow(() => writeCollapsedFlag("wf-1", false));
  });
});