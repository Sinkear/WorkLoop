// 工作流详情页页签 ↔ URL 深链的对应关系。
//
// 现状缺陷：页签初始值恒为 spec，`/workflows/<id>#wf-proposals` 这类深链会
// 落在「规范」页签。这里把 hash（`#wf-proposals`）与 query（`?tab=proposals`）
// 统一解析成页签，并给出切页签时回写的 hash，保证直接访问/刷新/复制地址都
// 能直达同一页签。

export type WorkflowTab = "spec" | "reviews" | "proposals" | "ab";

const TABS: WorkflowTab[] = ["spec", "reviews", "proposals", "ab"];

function normalize(raw: string | null | undefined): WorkflowTab | null {
  const v = (raw ?? "").trim().toLowerCase();
  if (!v) return null;
  return (TABS as string[]).includes(v) ? (v as WorkflowTab) : null;
}

/** `#wf-proposals` → proposals；无法识别返回 null。 */
export function tabFromHash(hash: string | null | undefined): WorkflowTab | null {
  const raw = (hash ?? "").replace(/^#/, "");
  const hit = /^wf-([a-z/]+)$/.exec(raw);
  return hit ? normalize(hit[1]) : null;
}

/** `?tab=proposals` / `?tab=proposals&x=1` → proposals；无法识别返回 null。 */
export function tabFromSearch(search: string | null | undefined): WorkflowTab | null {
  const raw = (search ?? "").replace(/^\?/, "");
  if (!raw) return null;
  for (const part of raw.split("&")) {
    const [k, v] = part.split("=");
    if (decodeURIComponent(k ?? "") === "tab") {
      const hit = normalize(decodeURIComponent(v ?? ""));
      if (hit) return hit;
    }
  }
  return null;
}

/** 深链优先 hash（更贴近「提案页签」语义），其次 query，最后退回 spec。 */
export function tabFromLocation(hash: string | null | undefined, search: string | null | undefined): WorkflowTab {
  return tabFromHash(hash) ?? tabFromSearch(search) ?? "spec";
}

/** 切换页签时回写的 hash；spec 是默认页签，清掉 hash 保持地址干净。 */
export function hashForTab(tab: WorkflowTab): string {
  return tab === "spec" ? "" : `#wf-${tab}`;
}

/** 去掉 `?tab=` 参数（切换页签后 hash 才是唯一权威，避免旧 query 与 hash 打架）。 */
export function stripTabFromSearch(search: string | null | undefined): string {
  const raw = (search ?? "").replace(/^\?/, "");
  if (!raw) return "";
  const kept = raw
    .split("&")
    .filter((part) => decodeURIComponent((part.split("=")[0] ?? "").trim()) !== "tab");
  return kept.length ? `?${kept.join("&")}` : "";
}

/** 切换页签后的完整地址（同页替换用，不触发路由跳转/滚动）。 */
export function tabUrl(pathname: string, search: string | null | undefined, tab: WorkflowTab): string {
  return `${pathname}${stripTabFromSearch(search)}${hashForTab(tab)}`;
}