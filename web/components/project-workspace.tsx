"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import Link from "next/link";
import {
  ArrowLeft,
  Download,
  FileText,
  Folder,
  FolderOpen,
  History,
  Image as ImageIcon,
  Loader2,
  Package,
  RefreshCw,
} from "lucide-react";
import { Button, Empty, SectionCard, Skeleton } from "@/components/ui";
import {
  useProjectArtifacts,
  useProjectAssetVersions,
  useProjectWorkspace,
} from "@/lib/queries";
import {
  getProjectWorkspaceFileText,
  goalArtifactUrl,
  projectWorkspaceFileUrl,
} from "@/lib/api";
import { cn, relTime } from "@/lib/utils";
import type { Domain, RunArtifact, WorkspaceEntry } from "@/lib/types";

// ── 项目工作区（scratch）─────────────────────────────────────────
//
// 项目是长期边界：只读材料源 + 可写的项目资产（promote 出来的版本快照）。
// goal 是执行边界：它有本轮沙箱（任务页「工作区」）和本轮交付物（「交付物」）。
// 这一页只展示"项目长期拥有什么"，不展示某个 goal 的现场。

const IMAGE_EXT = /\.(png|jpe?g|gif|webp|bmp)$/i;

function fmtSize(n?: number): string {
  if (!n || n < 0) return "—";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

function MiniBrowser({
  projectId,
  base,
  emptyText,
}: {
  projectId: string;
  /** e.g. "materials/current" or "assets/current" */
  base: string;
  emptyText: string;
}) {
  const [sub, setSub] = useState("");
  const [selected, setSelected] = useState<WorkspaceEntry | null>(null);
  const [preview, setPreview] = useState<{ text: string; error: string } | null>(null);
  const previewReq = useRef(0);
  const path = sub ? `${base}/${sub}` : base;
  const listing = useProjectWorkspace(projectId, path);
  const data = listing.data;

  useEffect(() => {
    setSelected(null);
    setPreview(null);
  }, [sub]);

  const open = async (entry: WorkspaceEntry) => {
    const req = ++previewReq.current;
    setSelected(entry);
    setPreview(null);
    if (IMAGE_EXT.test(entry.name)) return;
    try {
      const text = await getProjectWorkspaceFileText(projectId, entry.path);
      if (previewReq.current !== req) return;
      setPreview({ text, error: "" });
    } catch (e) {
      if (previewReq.current !== req) return;
      setPreview({ text: "", error: e instanceof Error ? e.message : String(e) });
    }
  };

  const rel = (entry: WorkspaceEntry) =>
    entry.path.startsWith(base + "/") ? entry.path.slice(base.length + 1) : entry.name;
  const parent = () => setSub(sub.split("/").slice(0, -1).join("/"));
  const errorText = listing.error instanceof Error ? listing.error.message : "";

  return (
    <div className="space-y-2">
      <div className="flex items-center gap-2">
        <button
          type="button"
          onClick={parent}
          disabled={!sub}
          className="inline-flex items-center gap-1 rounded border border-line px-1.5 py-0.5 text-[10px] text-ink-3 disabled:opacity-40"
          title="返回上一级"
        >
          <ArrowLeft className="h-3 w-3" />
          上一级
        </button>
        <span className="min-w-0 flex-1 truncate font-mono text-[10px] text-ink-3">
          {base}{sub ? `/${sub}` : ""}
        </span>
        <button
          type="button"
          onClick={() => listing.refetch()}
          className="text-ink-3 hover:text-ink"
          title="刷新"
        >
          <RefreshCw className={cn("h-3 w-3", listing.isFetching && "animate-spin")} />
        </button>
      </div>

      {listing.isLoading ? (
        <Skeleton className="h-12 w-full" />
      ) : errorText ? (
        <p className="text-[11px] leading-relaxed text-warn">{errorText}</p>
      ) : !data?.exists ? (
        <p className="rounded border border-dashed border-line px-2 py-3 text-[11px] text-ink-3">{emptyText}</p>
      ) : data.entries.length === 0 ? (
        <p className="rounded border border-dashed border-line px-2 py-3 text-[11px] text-ink-3">这个目录还是空的。</p>
      ) : (
        <ul className="divide-y divide-line rounded-lg border border-line">
          {data.entries.map((entry) => (
            <li key={entry.path}>
              <button
                type="button"
                onClick={() => (entry.dir ? setSub(rel(entry)) : open(entry))}
                className={cn(
                  "flex w-full items-center gap-2 px-2 py-1.5 text-left text-[11px] hover:bg-surface-2/60",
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
                <span className="min-w-0 flex-1 truncate font-mono">{rel(entry)}{entry.dir && "/"}</span>
                <span className="shrink-0 font-mono text-[10px] text-ink-3">
                  {entry.dir ? "" : fmtSize(entry.size)}
                </span>
              </button>
            </li>
          ))}
        </ul>
      )}
      {data?.truncated && <p className="text-[10px] text-warn">目录条目超过上限，只显示前 500 项。</p>}

      {selected && (
        <div className="rounded-lg border border-line bg-surface-0/40">
          <div className="flex items-center gap-2 border-b border-line px-2 py-1">
            <span className="min-w-0 flex-1 truncate font-mono text-[10px] text-ink-2">{selected.path}</span>
            <a
              href={projectWorkspaceFileUrl(projectId, selected.path, true)}
              className="inline-flex items-center gap-1 text-[10px] text-ink-3 hover:text-ink"
              download
            >
              <Download className="h-3 w-3" />
              下载
            </a>
          </div>
          <div className="max-h-60 overflow-auto p-2">
            {IMAGE_EXT.test(selected.name) ? (
              // eslint-disable-next-line @next/next/no-img-element
              <img
                src={projectWorkspaceFileUrl(projectId, selected.path)}
                alt={selected.name}
                className="max-h-52 max-w-full rounded border border-line object-contain"
              />
            ) : preview == null ? (
              <p className="flex items-center gap-1.5 text-[11px] text-ink-3">
                <Loader2 className="h-3 w-3 animate-spin" /> 读取中…
              </p>
            ) : preview.error ? (
              <p className="text-[11px] leading-relaxed text-warn">{preview.error}</p>
            ) : (
              <pre className="whitespace-pre-wrap break-words font-mono text-[11px] leading-relaxed text-ink-2">
                {preview.text}
              </pre>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

function groupArtifacts(items: RunArtifact[]): { goalID: string; items: RunArtifact[] }[] {
  const map = new Map<string, RunArtifact[]>();
  for (const a of items) {
    const list = map.get(a.goal_id) ?? [];
    list.push(a);
    map.set(a.goal_id, list);
  }
  return [...map.entries()].map(([goalID, items]) => ({ goalID, items }));
}

export function ProjectWorkspace({
  project,
  goalTitles,
  className,
}: {
  project: Domain;
  goalTitles: Record<string, string>;
  className?: string;
}) {
  const versions = useProjectAssetVersions(project.id);
  const artifacts = useProjectArtifacts(project.id);
  const current = versions.data?.[0];
  const groups = useMemo(() => groupArtifacts(artifacts.data ?? []), [artifacts.data]);

  if (project.type !== "scratch") return null;

  return (
    <div className={cn("grid gap-4 lg:grid-cols-[minmax(0,1fr)_360px]", className)}>
      <div className="space-y-4">
        <SectionCard
          title="材料源"
          desc="只读输入；按 ref pin 住，每个 goal 启动时继承同一个版本"
          bodyClassName="p-3"
          titleExtra={
            <span className="rounded border border-line bg-surface-2 px-1.5 py-0.5 font-mono text-[10px] text-ink-3">
              read-only
            </span>
          }
        >
          {project.materials?.git_url ? (
            <div className="space-y-3">
              <div className="rounded-md border border-line/70 bg-surface-2/30 px-3 py-2 text-[11px] leading-relaxed">
                <div className="break-all font-mono text-ink-2">{project.materials.git_url}</div>
                <div className="mt-1 flex flex-wrap gap-x-3 gap-y-1 font-mono text-[10px] text-ink-3">
                  <span>ref: {project.materials.ref || "main"}</span>
                  <span>path: {project.materials.path || "/"}</span>
                </div>
              </div>
              <MiniBrowser
                projectId={project.id}
                base="materials/current"
                emptyText="材料还没有 materialize：启动一个 goal 后会按 ref 拉到项目级 materials/。"
              />
            </div>
          ) : (
            <p className="text-[11px] text-ink-3">这个项目没有声明材料源。</p>
          )}
        </SectionCard>

        <SectionCard
          title="项目资产"
          desc="从交付物 promote 出来的长期资产；版本不可变，goal 启动时继承当前版本"
          bodyClassName="p-3"
          count={versions.data?.length}
          titleExtra={
            <span className="rounded border border-line bg-surface-2 px-1.5 py-0.5 font-mono text-[10px] text-ink-3">
              {current ? `v${current.version}` : "v0 空基线"}
            </span>
          }
        >
          <div className="space-y-3">
            <MiniBrowser
              projectId={project.id}
              base="assets/current"
              emptyText="还没有项目资产。到任务的「交付物」里把一份产出 promote 进来。"
            />
            {!!versions.data?.length && (
              <div className="rounded-lg border border-line">
                <div className="flex items-center gap-1.5 border-b border-line bg-surface-2/40 px-2.5 py-1.5 text-[10px] text-ink-3">
                  <History className="h-3 w-3" />
                  版本历史
                </div>
                <ul className="divide-y divide-line">
                  {versions.data.slice(0, 6).map((v) => (
                    <li key={v.id} className="flex items-center gap-2 px-2.5 py-1.5 text-[11px]">
                      <span className="font-mono text-ink-2">v{v.version}</span>
                      <span className="min-w-0 flex-1 truncate font-mono text-ink-3" title={v.path}>
                        {v.path}
                      </span>
                      <span className="shrink-0 text-[10px] text-ink-3">{relTime(v.created_at)}</span>
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </div>
        </SectionCard>
      </div>

      <div className="space-y-4">
        <SectionCard
          title="最近交付物"
          desc="跨 goal 的冻结快照；点任务进入它自己的交付物"
          bodyClassName="p-0"
          count={artifacts.data?.length}
        >
          {artifacts.isLoading ? (
            <div className="space-y-2 p-3">
              <Skeleton className="h-9 w-full" />
              <Skeleton className="h-9 w-full" />
            </div>
          ) : groups.length === 0 ? (
            <Empty icon={<Package className="h-4 w-4" />}>
              <span className="block max-w-[260px] text-xs leading-relaxed">
                这个项目还没有冻结交付物。任务声明 artifacts 并且跑完后会出现在这里。
              </span>
            </Empty>
          ) : (
            <div className="divide-y divide-line">
              {groups.map((g) => (
                <div key={g.goalID} className="px-3 py-2.5">
                  <Link
                    href={`/goals/${g.goalID}`}
                    className="block truncate text-[12px] font-medium text-ink hover:text-accent"
                  >
                    {goalTitles[g.goalID] || g.goalID.slice(0, 8)}
                  </Link>
                  <ul className="mt-1.5 space-y-1">
                    {g.items.map((a) => (
                      <li key={a.id} className="flex items-center gap-2 text-[11px]">
                        <FileText className="h-3 w-3 shrink-0 text-ink-3" />
                        <span className="min-w-0 flex-1 truncate font-mono text-ink-2" title={a.path}>
                          {a.name}
                        </span>
                        <a
                          href={goalArtifactUrl(a.id, true)}
                          className="shrink-0 text-ink-3 hover:text-ink"
                          title="下载交付物"
                          download
                        >
                          <Download className="h-3 w-3" />
                        </a>
                      </li>
                    ))}
                  </ul>
                </div>
              ))}
            </div>
          )}
        </SectionCard>

        <SectionCard title="分层" bodyClassName="p-3">
          <ul className="space-y-1.5 text-[11px] leading-relaxed text-ink-2">
            <li><b>项目</b>：materials（只读）× assets（promote 后的版本快照）</li>
            <li><b>goal</b>：本轮沙箱 + 本轮交付物；启动时锁住输入版本</li>
            <li><b>节点</b>：声明 artifacts；缺必填产物直接失败</li>
          </ul>
        </SectionCard>
      </div>
    </div>
  );
}