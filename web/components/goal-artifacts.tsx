"use client";

import { useMemo, useRef, useState } from "react";
import { Download, FileText, Image as ImageIcon, Loader2, Package, RefreshCw, Upload } from "lucide-react";
import { Button, Empty, SectionCard, Skeleton } from "@/components/ui";
import { useGoalArtifacts, usePromoteProjectAsset } from "@/lib/queries";
import { Markdown } from "@/components/markdown";
import { getGoalArtifactText, goalArtifactUrl } from "@/lib/api";
import { cn } from "@/lib/utils";
import type { RunArtifact } from "@/lib/types";

// ── 交付物（冻结层）───────────────────────────────────────────────
//
// 蓝图 task 可以声明 artifacts（name/path/media_type/required）。每次 run
// 完成时机器校验并上传，daemon 按 attempt 冻结；工作区里的文件是可变现场，
// 这里是审计快照。缺必填产物的 run 会失败，不会留下绿色但没交付的记录。

const IMAGE_EXT = /\.(png|jpe?g|gif|webp|bmp)$/i;
const TEXTUAL_EXT = /\.(md|markdown|txt|json|ya?ml|csv|tsv|log|xml|html?|js|ts|tsx|jsx|py|go|sh|toml|ini)$/i;

function textualArtifact(a: RunArtifact): boolean {
  if (TEXTUAL_EXT.test(a.path || a.name)) return true;
  const mt = (a.media_type || "").toLowerCase();
  return mt.startsWith("text/") || mt === "application/json" || mt === "application/xml" || mt === "application/yaml";
}

function fmtSize(n?: number): string {
  if (!n || n < 0) return "—";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

type Group = { key: string; nodeKey: string; attempt: number; firstAt: string; items: RunArtifact[] };

export function GoalArtifacts({
  goalId,
  projectId,
  canPromote = false,
  className,
}: {
  goalId: string;
  projectId: string;
  /** Project assets exist only for scratch projects. */
  canPromote?: boolean;
  className?: string;
}) {
  const { data, isLoading, isFetching, error, refetch } = useGoalArtifacts(goalId);
  const promote = usePromoteProjectAsset(projectId);
  const [selected, setSelected] = useState<RunArtifact | null>(null);
  const [preview, setPreview] = useState<{ text: string; error: string } | null>(null);
  const [raw, setRaw] = useState(false);
  const [promoteOpen, setPromoteOpen] = useState(false);
  const [promotePath, setPromotePath] = useState("");
  const [promoteNote, setPromoteNote] = useState("");
  const [promoteMsg, setPromoteMsg] = useState("");
  const previewReq = useRef(0);

  const groups = useMemo<Group[]>(() => {
    const map = new Map<string, Group>();
    for (const a of data ?? []) {
      const key = `${a.node_key}#${a.attempt}`;
      const g = map.get(key) ?? { key, nodeKey: a.node_key, attempt: a.attempt, firstAt: a.created_at, items: [] };
      if (a.created_at && (!g.firstAt || a.created_at < g.firstAt)) g.firstAt = a.created_at;
      g.items.push(a);
      map.set(key, g);
    }
    return [...map.values()].sort((x, y) =>
      x.firstAt === y.firstAt ? (x.nodeKey === y.nodeKey ? x.attempt - y.attempt : x.nodeKey.localeCompare(y.nodeKey)) : x.firstAt.localeCompare(y.firstAt)
    );
  }, [data]);

  const isImage = selected ? IMAGE_EXT.test(selected.path || selected.name) : false;

  async function open(a: RunArtifact) {
    const req = ++previewReq.current;
    setSelected(a);
    setPreview(null);
    setRaw(false);
    setPromoteOpen(false);
    setPromoteMsg("");
    setPromotePath(a.path || a.name);
    setPromoteNote("");
    if (IMAGE_EXT.test(a.path || a.name)) return;
    if (!textualArtifact(a)) {
      setPreview({ text: "", error: "二进制文件，页面不做文本预览，请下载原文件" });
      return;
    }
    try {
      const text = await getGoalArtifactText(a.id);
      if (previewReq.current !== req) return;
      setPreview({ text, error: "" });
    } catch (e) {
      if (previewReq.current !== req) return;
      setPreview({ text: "", error: e instanceof Error ? e.message : String(e) });
    }
  }

  const count = data?.length ?? 0;
  const errorText = error instanceof Error ? error.message : "";
  const isMarkdown = selected ? /\.(md|markdown)$/i.test(selected.path) : false;

  return (
    <SectionCard
      title="交付物"
      count={isLoading ? undefined : count}
      desc="节点声明的产出，按 run/attempt 冻结；缺必填产物的节点会直接失败"
      className={className}
      titleExtra={
        <span className="inline-flex items-center gap-1 rounded border border-line bg-surface-2 px-1.5 py-0.5 font-mono text-[10px] text-ink-3">
          <Package className="h-3 w-3" /> snapshot
        </span>
      }
      action={
        <Button
          variant="ghost"
          className="h-7 gap-1 px-2 text-xs"
          onClick={() => refetch()}
          disabled={isFetching}
          title="重新读取交付物"
        >
          <RefreshCw className={cn("h-3.5 w-3.5", isFetching && "animate-spin")} />
          刷新
        </Button>
      }
    >
      <div className="space-y-3 p-3">
        {isLoading ? (
          <div className="space-y-2">
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
          </div>
        ) : errorText ? (
          <Empty icon={<Package className="h-4 w-4" />}>
            <span className="block max-w-[420px] text-xs leading-relaxed">{errorText}</span>
          </Empty>
        ) : count === 0 ? (
          <Empty icon={<Package className="h-4 w-4" />}>
            <span className="block max-w-[420px] text-xs leading-relaxed">
              还没有交付物。只有声明了 artifacts 的蓝图任务会在完成后生成快照；普通任务/未跑完显示为空。
            </span>
          </Empty>
        ) : (
          <div className="space-y-3">
            {groups.map((g) => (
              <div key={g.key} className="rounded-lg border border-line">
                <div className="flex items-center gap-2 border-b border-line bg-surface-2/40 px-2.5 py-1.5">
                  <span className="font-mono text-[11px] text-ink-2">{g.nodeKey}</span>
                  <span className="rounded bg-surface-1 px-1 text-[10px] text-ink-3">attempt {g.attempt}</span>
                  <span className="ml-auto text-[10px] text-ink-3">{g.items.length} 个</span>
                </div>
                <ul className="divide-y divide-line">
                  {g.items.map((a) => (
                    <li key={a.id}>
                      <button
                        type="button"
                        onClick={() => open(a)}
                        className={cn(
                          "flex w-full items-center gap-2 px-2.5 py-2 text-left text-xs transition-colors hover:bg-surface-2/60",
                          selected?.id === a.id && "bg-surface-2/70"
                        )}
                      >
                        {IMAGE_EXT.test(a.path || a.name) ? (
                          <ImageIcon className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                        ) : (
                          <FileText className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                        )}
                        <span className="min-w-0 flex-1 truncate font-mono" title={a.path}>
                          {a.name}
                        </span>
                        <span className="shrink-0 font-mono text-[10px] text-ink-3">{fmtSize(a.size)}</span>
                        <span
                          className="shrink-0 font-mono text-[10px] text-ink-3"
                          title={`sha256 ${a.sha256}`}
                        >
                          {a.sha256.slice(0, 8)}
                        </span>
                      </button>
                    </li>
                  ))}
                </ul>
              </div>
            ))}
          </div>
        )}

        {selected && (
          <div className="rounded-lg border border-line bg-surface-0/40">
            <div className="flex flex-wrap items-center gap-2 border-b border-line px-2.5 py-1.5">
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-2" title={selected.path}>
                {selected.path}
              </span>
              <span className="font-mono text-[10px] text-ink-3" title={selected.sha256}>
                {selected.sha256.slice(0, 12)}
              </span>
              {isMarkdown && preview && !preview.error && (
                <button
                  type="button"
                  onClick={() => setRaw((v) => !v)}
                  className="rounded border border-line px-1.5 py-0.5 text-[10px] text-ink-3 hover:text-ink"
                >
                  {raw ? "渲染" : "源码"}
                </button>
              )}
              {canPromote && (
                <button
                  type="button"
                  onClick={() => {
                    setPromoteOpen((v) => !v);
                    setPromoteMsg("");
                  }}
                  className="inline-flex items-center gap-1 rounded border border-line px-1.5 py-0.5 text-[10px] text-ink-3 hover:text-ink"
                  title="把这个交付物写入项目资产（生成新的资产版本）"
                >
                  <Upload className="h-3 w-3" />
                  写入项目资产
                </button>
              )}
              <a
                href={goalArtifactUrl(selected.id, true)}
                className="inline-flex items-center gap-1 text-[11px] text-ink-3 hover:text-ink"
                download
              >
                <Download className="h-3 w-3" />
                下载
              </a>
            </div>
            {promoteOpen && (
              <div className="space-y-2 border-b border-line bg-surface-2/30 px-2.5 py-2">
                <p className="text-[11px] leading-relaxed text-ink-3">
                  promote 会新建一个不可变的项目资产版本；之后启动的 goal 会看到它，已开始的 goal 不受影响。
                </p>
                <div className="flex flex-wrap items-center gap-2">
                  <input
                    value={promotePath}
                    onChange={(e) => setPromotePath(e.target.value)}
                    placeholder="资产相对路径，例如 topic-bank.json"
                    className="min-w-0 flex-1 rounded-md border border-line bg-surface-1 px-2 py-1 font-mono text-[11px] text-ink"
                  />
                  <button
                    type="button"
                    disabled={promote.isPending || !promotePath.trim()}
                    onClick={() => {
                      setPromoteMsg("");
                      promote.mutate(
                        { artifact_id: selected.id, path: promotePath.trim(), note: promoteNote.trim() || undefined },
                        {
                          onSuccess: (out) => setPromoteMsg(`已写入项目资产 v${out.version}`),
                          onError: (e) => setPromoteMsg(e instanceof Error ? e.message : String(e)),
                        }
                      );
                    }}
                    className="rounded-md bg-accent px-2.5 py-1 text-[11px] font-medium text-accent-ink disabled:opacity-60"
                  >
                    {promote.isPending ? "写入中…" : "写入"}
                  </button>
                </div>
                <input
                  value={promoteNote}
                  onChange={(e) => setPromoteNote(e.target.value)}
                  placeholder="备注（可选，记录为什么提升为项目资产）"
                  className="w-full rounded-md border border-line bg-surface-1 px-2 py-1 text-[11px] text-ink"
                />
                {promoteMsg && (
                  <p className="text-[11px] leading-relaxed text-ink-2">{promoteMsg}</p>
                )}
              </div>
            )}
            <div className="max-h-80 overflow-auto p-2.5">
              {isImage ? (
                // eslint-disable-next-line @next/next/no-img-element
                <img
                  src={goalArtifactUrl(selected.id)}
                  alt={selected.name}
                  className="max-h-72 max-w-full rounded border border-line object-contain"
                />
              ) : preview == null ? (
                <p className="flex items-center gap-1.5 text-[11px] text-ink-3">
                  <Loader2 className="h-3 w-3 animate-spin" /> 读取中…
                </p>
              ) : preview.error ? (
                <p className="text-[11px] leading-relaxed text-warn">
                  {preview.error}。可以点上方「下载」取原文件。
                </p>
              ) : isMarkdown && !raw ? (
                <Markdown content={preview.text} className="text-[12px]" />
              ) : (
                <pre className="whitespace-pre-wrap break-words font-mono text-[11px] leading-relaxed text-ink-2">
                  {preview.text}
                </pre>
              )}
            </div>
          </div>
        )}
      </div>
    </SectionCard>
  );
}