"use client";

// 对话面板末尾的「有优化提案」跳转卡。
//
// 任务终态后，对话里的「有优化提案」只是一句文字提示，用户还得自己翻到工作流
// 页的提案区。这里按任务真实数据补一张可点卡片，直达 **该任务自己的工作流**
// 的「优化提案」页签（`/workflows/<id>#wf-proposals`）：
//   - 工作流 id 优先取该任务的迭代会话（会话快照了当时所属工作流）；
//   - 没有会话时回退任务钉住版本投影出来的 blueprint_id（后端 Get 已 join）；
//   - 提案列表为空 / 还在加载 / 任务未终态 → 不渲染，避免死链或泛入口。

import Link from "next/link";
import { ArrowUpRight, Sparkles } from "lucide-react";
import { useBlueprintProposals, useRsiSessions } from "@/lib/queries";
import { isGoalTerminal, proposalEntryVisible, proposalHref } from "@/lib/proposal-entry";
import type { Goal } from "@/lib/types";

export function GoalProposalEntry({ goal }: { goal: Goal }) {
  const terminal = isGoalTerminal(goal.status);
  // 会话列表与右栏「迭代」卡共用同一 query key，不会重复发请求。
  const sessions = useRsiSessions();
  const session = sessions.data?.find((s) => s.goal_id === goal.id);
  const blueprintId = session?.blueprint_id || goal.blueprint_id || "";
  // 只有终态才值得为“有没有提案”发请求；运行中的任务用不到这张卡。
  const proposals = useBlueprintProposals(terminal ? blueprintId || null : null);
  const proposalList = proposals.data?.proposals ?? [];
  const pendingCount = proposalList.filter((p) => p.status === "pending").length;

  if (
    !proposalEntryVisible({
      goalStatus: goal.status,
      sessionBlueprintId: session?.blueprint_id,
      goalBlueprintId: goal.blueprint_id,
      proposalsLoaded: !!proposals.data,
      proposalCount: proposalList.length,
    })
  ) {
    return null;
  }

  const href = proposalHref(blueprintId);
  if (!href) return null;

  return (
    <div className="mx-auto mt-3 w-full max-w-3xl px-3 sm:px-5">
      <div className="flex flex-wrap items-center gap-2.5 rounded-lg border border-accent/30 bg-accent/[0.06] px-3 py-2.5">
        <span className="grid size-7 shrink-0 place-items-center rounded-full bg-accent/15 text-accent">
          <Sparkles className="h-3.5 w-3.5" />
        </span>
        <div className="min-w-0 flex-1">
          <p className="text-xs font-medium text-ink">
            有优化提案
            <span className="ml-1.5 font-mono text-[11px] tabular-nums text-ink-3">
              {proposalList.length}
              {pendingCount > 0 ? ` · ${pendingCount} 条待批` : ""}
            </span>
          </p>
          <p className="mt-0.5 text-[11px] leading-relaxed text-ink-3">
            迭代分析把可改进的结构发现转成了提案，去该任务对应的工作流提案区审阅。
          </p>
        </div>
        <Link
          href={href}
          className="inline-flex shrink-0 items-center gap-1 rounded-md border border-accent/40 bg-surface-1 px-2.5 py-1.5 text-[12px] font-medium text-ink transition-colors hover:border-accent/70 hover:text-accent"
        >
          查看优化提案
          <ArrowUpRight className="h-3 w-3" />
        </Link>
      </div>
    </div>
  );
}