"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowLeft,
  Download,
  FileText,
  Folder,
  FolderOpen,
  Image as ImageIcon,
  Loader2,
  RefreshCw,
  Workflow,
} from "lucide-react";
import { Button, Empty, SectionCard, Skeleton } from "@/components/ui";
import { useGoalWorkspace } from "@/lib/queries";
import { getGoalWorkspaceFileText, goalWorkspaceFileUrl } from "@/lib/api";
import { cn } from "@/lib/utils";
import type { WorkspaceEntry } from "@/lib/types";

// ── 任务工作区（scratch 项目）─────────────────────────────────────
//
// Repo 项目的持久状态在中转分支上，scratch 项目的持久状态就是这个目录：
//   materials/  每轮按 pin 的 ref 注入的只读输入（案例/基准仓）
//   outputs/    agent 产出（约定目录；历史产出也可能散在根目录）
//   sg/<id>/    子任务自己的产出目录
//
// 这里只做「浏览 + 预览」，不做编辑。路径穿越在服务端拦截，前端只传相对路径。

const IMAGE_EXT = /\.(png|jpe?g|gif|webp|bmp)$/i;

function fmtSize(n?: number): string {
  if (!n || n < 0) return "—";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

function crumbs(path: string): { name: string; path: string }[] {
  const parts = path.split("/").filter(Boolean);
  const out = [{ name: "工作区", path: "" }];
  let acc = "";
  for (const part of parts) {
    acc = acc ? `${acc}/${part}` : part;
    out.push({ name: part, path: acc });
  }
  return out;
}

export function GoalWorkspace({ goalId, className }: { goalId: string; className?: string }) {
  const [path, setPath] = useState("");
  const [selected, setSelected] = useState<WorkspaceEntry | null>(null);
  const [preview, setPreview] = useState<{ text: string; error: string } | null>(null);
  const previewReq = useRef(0);
  const listing = useGoalWorkspace(goalId, path);
  const data = listing.data;
  const isImage = selected ? IMAGE_EXT.test(selected.name) : false;

  // A directory switch drops the previous file preview.
  useEffect(() => {
    setSelected(null);
    setPreview(null);
  }, [path]);

  async function openFile(entry: WorkspaceEntry) {
    const req = ++previewReq.current;
    setSelected(entry);
    setPreview(null);
    if (IMAGE_EXT.test(entry.name)) return; // rendered via the raw URL
    try {
      const text = await getGoalWorkspaceFileText(goalId, entry.path);
      if (previewReq.current !== req) return;
      setPreview({ text, error: "" });
    } catch (e) {
      if (previewReq.current !== req) return;
      setPreview({ text: "", error: e instanceof Error ? e.message : String(e) });
    }
  }

  const trail = useMemo(() => crumbs(path), [path]);
  const errorText = listing.error instanceof Error ? listing.error.message : "";

  return (
    <SectionCard
      title="工作区"
      count={data?.entries.length}
      desc="goal 沙箱：materials 只读输入、assets 项目资产都是项目级版本的链接；outputs 与子任务目录是本次产出"
      className={className}
      titleExtra={
        <span className="inline-flex items-center gap-1 rounded border border-line bg-surface-2 px-1.5 py-0.5 font-mono text-[10px] text-ink-3">
          <FolderOpen className="h-3 w-3" /> sandbox
        </span>
      }
      action={
        <Button
          variant="ghost"
          className="h-7 gap-1 px-2 text-xs"
          onClick={() => listing.refetch()}
          disabled={listing.isFetching}
          title="重新读取工作区"
        >
          <RefreshCw className={cn("h-3.5 w-3.5", listing.isFetching && "animate-spin")} />
          刷新
        </Button>
      }
    >
      <div className="space-y-3 p-3">
        <div className="flex flex-wrap items-center gap-1 text-[11px]">
          {trail.map((c, i) => (
            <span key={c.path || "root"} className="inline-flex items-center gap-1">
              {i > 0 && <span className="text-ink-3">/</span>}
              <button
                type="button"
                onClick={() => setPath(c.path)}
                className={cn(
                  "max-w-[10rem] truncate rounded px-1 py-0.5 font-mono",
                  i === trail.length - 1 ? "text-ink" : "text-ink-3 hover:text-ink"
                )}
                title={c.name}
              >
                {c.name}
              </button>
            </span>
          ))}
        </div>

        {listing.isLoading ? (
          <div className="space-y-2">
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-3/4" />
          </div>
        ) : errorText ? (
          <Empty icon={<Workflow className="h-4 w-4" />}>
            <span className="block max-w-[420px] text-xs leading-relaxed">{errorText}</span>
          </Empty>
        ) : !data?.exists ? (
          <Empty icon={<FolderOpen className="h-4 w-4" />}>
            <span className="block max-w-[420px] text-xs leading-relaxed">
              这个任务还没有工作区目录：可能还没跑过，或执行发生在另一台机器（v1 只支持同机浏览）。
            </span>
          </Empty>
        ) : data.entries.length === 0 ? (
          <Empty icon={<FolderOpen className="h-4 w-4" />}>
            <span className="block max-w-[420px] text-xs leading-relaxed">这个目录还是空的。</span>
          </Empty>
        ) : (
          <ul className="divide-y divide-line rounded-lg border border-line">
            {data.entries.map((entry) => (
              <li key={entry.path}>
                <button
                  type="button"
                  onClick={() => (entry.dir ? setPath(entry.path) : openFile(entry))}
                  className={cn(
                    "flex w-full items-center gap-2 px-2.5 py-2 text-left text-xs transition-colors hover:bg-surface-2/60",
                    selected?.path === entry.path && "bg-surface-2/70"
                  )}
                >
                  {entry.dir ? (
                    <Folder className="h-3.5 w-3.5 shrink-0 text-accent/80" />
                  ) : IMAGE_EXT.test(entry.name) ? (
                    <ImageIcon className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                  ) : (
                    <FileText className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                  )}
                  <span className="min-w-0 flex-1 truncate font-mono" title={entry.name}>
                    {entry.name}
                    {entry.dir && "/"}
                  </span>
                  {entry.symlink && (
                    <span className="shrink-0 rounded border border-line px-1 text-[9px] text-ink-3">link</span>
                  )}
                  <span className="shrink-0 font-mono text-[10px] text-ink-3">
                    {entry.dir ? "" : fmtSize(entry.size)}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}
        {data?.truncated && (
          <p className="text-[11px] text-warn">目录条目超过上限，只显示前 500 项。</p>
        )}

        {selected && (
          <div className="rounded-lg border border-line bg-surface-0/40">
            <div className="flex flex-wrap items-center gap-2 border-b border-line px-2.5 py-1.5">
              {path && (
                <button
                  type="button"
                  onClick={() => setPath(path.split("/").slice(0, -1).join("/"))}
                  className="inline-flex items-center gap-1 text-[11px] text-ink-3 hover:text-ink"
                  title="返回上一级"
                >
                  <ArrowLeft className="h-3 w-3" />
                  上一级
                </button>
              )}
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-2" title={selected.path}>
                {selected.path}
              </span>
              <a
                href={goalWorkspaceFileUrl(goalId, selected.path, true)}
                className="inline-flex items-center gap-1 text-[11px] text-ink-3 hover:text-ink"
                download
              >
                <Download className="h-3 w-3" />
                下载
              </a>
            </div>
            <div className="max-h-80 overflow-auto p-2.5">
              {isImage ? (
                // eslint-disable-next-line @next/next/no-img-element
                <img
                  src={goalWorkspaceFileUrl(goalId, selected.path)}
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