// Loop 视图卡片折叠状态的本地记忆。
//
// 设计要点：
// - 只在浏览器可用时访问 localStorage；SSR 阶段（无 window）一律回落「展开」，
//   避免 Next.js 预渲染阶段访问 localStorage 抛错。
// - 读取失败（隐私模式、被禁用、脏数据）一律按「展开」处理：展开是安全默认值，
//   不会因为存储异常把内容隐藏掉。
// - 写入失败（配额满、隐私模式）静默降级为「仅内存状态」，不打断用户交互。

const COLLAPSED_PREFIX = "loop-collapsed:";

/** 以 group.key 为维度生成存储键：特殊字符经 encodeURIComponent 转义，各项目互不串号。 */
export function collapsedStorageKey(groupKey: string): string {
  return `${COLLAPSED_PREFIX}${encodeURIComponent(groupKey)}`;
}

function storage(): Storage | null {
  if (typeof window === "undefined") return null;
  try {
    return window.localStorage ?? null;
  } catch {
    return null;
  }
}

/** 读取某项目的收起标记；无记录或读取失败时回落「展开」（false）。 */
export function readCollapsedFlag(groupKey: string): boolean {
  const store = storage();
  if (!store) return false;
  try {
    return store.getItem(collapsedStorageKey(groupKey)) === "1";
  } catch {
    return false;
  }
}

/** 写入某项目的收起标记；收起存 "1"，展开则删除记录（回到默认展开）。失败静默降级。 */
export function writeCollapsedFlag(groupKey: string, collapsed: boolean): void {
  const store = storage();
  if (!store) return;
  try {
    const key = collapsedStorageKey(groupKey);
    if (collapsed) store.setItem(key, "1");
    else store.removeItem(key);
  } catch {
    // 隐私模式 / 配额满：放弃持久化，保留内存态即可
  }
}