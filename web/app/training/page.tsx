"use client";

import Link from "next/link";
import { Fragment, useEffect, useMemo, useState } from "react";
import type { ComponentType } from "react";
import {
  ArrowUpRight,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Dumbbell,
  FlaskConical,
  GitBranch,
  Plus,
  Repeat2,
  Rocket,
  Search,
} from "lucide-react";
import { LoopTabs } from "@/components/loop-tabs";
import { useCreateDialog } from "@/components/create/create-dialog";
import { iterationFocusHint, iterationFocusLabel } from "@/lib/iteration-focus";
import { readCollapsedFlag, writeCollapsedFlag } from "@/lib/collapsed-prefs";
import {
  Badge,
  Empty,
  PageBody,
  PageHeader,
  SectionCard,
  STATUS_LABEL,
  StatStrip,
  Toolbar,
  inputCls,
} from "@/components/ui";
import { useBlueprints, useDomains, useEvalSuites, useTrainingLifecycle } from "@/lib/queries";
import { cn, relTime } from "@/lib/utils";
import type { Blueprint, EvalSuite, LoopEvalRound, RsiAnalysisState, TrainingLoop } from "@/lib/types";

type Tone = "default" | "muted" | "accent" | "warn" | "err";
type Stage = {
  label: string;
  value: string;
  hint: string;
  tone?: Tone;
  icon: ComponentType<{ className?: string }>;
  href?: string;
};

const PATCH_LABEL: Record<string, string> = {
  none: "未评估",
  smoke: "冒烟评估",
  full: "全量评估",
  admitted: "已准入",
  rejected: "未准入",
};

const TONE_TEXT: Record<Tone, string> = {
  default: "text-ink",
  muted: "text-ink-3",
  accent: "text-accent",
  warn: "text-warn",
  err: "text-err",
};

const STAGE_CELL: Record<Tone, string> = {
  default: "border-line bg-surface-1",
  muted: "border-line bg-surface-2/25",
  accent: "border-accent/30 bg-accent/[0.07]",
  warn: "border-amber-500/30 bg-amber-500/[0.06]",
  err: "border-red-500/30 bg-red-500/[0.06]",
};

const SUITE_META: Record<string, { label: string; cls: string }> = {
  draft: { label: "草稿", cls: "border-amber-500/30 bg-amber-500/10 text-amber-300" },
  frozen: { label: "已冻结", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
  retired: { label: "已退役", cls: "border-line bg-surface-2 text-ink-3" },
};

type WorkflowGroup = {
  key: string;
  projectId: string;
  squadId: string;
  domainName: string;
  blueprintId: string;
  latestVersionId: string;
  name: string;
  loops: TrainingLoop[];
  suites: EvalSuite[];
  latestActivity: string;
};

function shortId(id: string) {
  return id ? id.slice(0, 8) : "";
}

function evalSuiteHref(projectId: string, suiteId: string, squadId = "") {
  const params = new URLSearchParams();
  if (projectId) params.set("project_id", projectId);
  if (squadId) params.set("squad_id", squadId);
  if (suiteId) params.set("suite", suiteId);
  return `/training/eval?${params.toString()}`;
}

function evalGroupHref(group: WorkflowGroup) {
  const params = new URLSearchParams();
  if (group.projectId) params.set("project_id", group.projectId);
  if (group.squadId) params.set("squad_id", group.squadId);
  return `/training/eval${params.toString() ? `?${params.toString()}` : ""}`;
}

function roundActive(loop: TrainingLoop) {
  return (
    loop.goal_status === "active" ||
    loop.session?.status === "waiting" ||
    loop.session?.status === "analyzing"
  );
}

function suiteStage(loop: TrainingLoop): Stage {
  if (!loop.suite) {
    return {
      label: "评测集",
      value: "未创建",
      hint: loop.blueprint_id ? "先为这个工作流冻结判据" : "任务没有固定工作流",
      tone: "muted",
      icon: FlaskConical,
      href: `/training/eval?project_id=${encodeURIComponent(loop.project_id)}`,
    };
  }
  const meta = SUITE_META[loop.suite.status] ?? SUITE_META.draft;
  return {
    label: "评测集",
    value: `v${loop.suite.version} · ${meta.label}`,
    hint:
      loop.suite.status === "frozen"
        ? `${loop.suite.case_count} 个用例 · 同题基线`
        : `${loop.suite.case_count} 个用例 · 冻结后才能用于准入`,
    tone: loop.suite.status === "frozen" ? "accent" : "warn",
    icon: FlaskConical,
    href: evalSuiteHref(loop.project_id, loop.suite.id, loop.suite.squad_id),
  };
}

function taskStage(loop: TrainingLoop): Stage {
  const status = loop.goal_status;
  const tone: Tone =
    status === "active" || status === "review"
      ? "accent"
      : status === "failed" || status === "cancelled"
        ? "err"
        : status === "backlog"
          ? "muted"
          : "default";
  return {
    label: "发起任务",
    value: STATUS_LABEL[status] ?? status,
    hint: loop.blueprint_id
      ? `${loop.blueprint_name || "工作流"} v${loop.blueprint_version}`
      : "未钉工作流 · 自动拆解",
    tone,
    icon: Rocket,
    href: `/goals/${loop.goal_id}`,
  };
}

function analysisHint(state: RsiAnalysisState): string {
  if (state === "queued") return "分析 agent 已入队";
  if (state === "running") return "分析 agent 正在裁决";
  return "发现随分析产出";
}

function findingsStage(loop: TrainingLoop): Stage {
  const session = loop.session;
  if (!session) {
    return {
      label: "迭代发现",
      value: "—",
      hint: "等待任务执行",
      tone: "muted",
      icon: Search,
    };
  }
  if (session.status === "analyzing") {
    return {
      label: "迭代发现",
      value: "分析中",
      hint: analysisHint(session.analysis_state),
      tone: "accent",
      icon: Search,
      href: `/training/${session.id}`,
    };
  }
  if (session.status === "failed" && session.analysis_state === "failed") {
    return {
      label: "迭代发现",
      value: "未完成",
      hint: "分析 agent 未完成裁决，规则候选不作为本轮结论",
      tone: "muted",
      icon: Search,
      href: `/training/${session.id}`,
    };
  }
  if (!session.finding_count) {
    return {
      label: "迭代发现",
      value: "—",
      hint: session.status === "ready" ? "本轮没有发现" : "尚未分析",
      tone: "muted",
      icon: Search,
      href: `/training/${session.id}`,
    };
  }
  return {
    label: "迭代发现",
    value: `${session.finding_count} 条`,
    hint: session.top_title || session.top_category || "打开详情看全部发现",
    icon: Search,
    href: `/training/${session.id}`,
  };
}

function adoptionStage(loop: TrainingLoop): Stage {
  const proposal = loop.proposal;
  if (proposal) {
    if (proposal.status === "pending") {
      return {
        label: "采纳",
        value: "待拍板",
        hint: proposal.title || "提案等你决定",
        tone: "warn",
        icon: CheckCircle2,
        href: loop.blueprint_id ? `/workflows/${loop.blueprint_id}#wf-proposals` : undefined,
      };
    }
    if (proposal.status === "approved") {
      return {
        label: "采纳",
        value: "已采纳",
        hint: proposal.applied_version_id
          ? `应用 ${shortId(proposal.applied_version_id)}`
          : "已发布新版本",
        tone: "accent",
        icon: CheckCircle2,
        href: loop.blueprint_id ? `/workflows/${loop.blueprint_id}` : undefined,
      };
    }
    return {
      label: "采纳",
      value: "已驳回",
      hint: proposal.title || "本轮不改工作流",
      tone: "muted",
      icon: CheckCircle2,
    };
  }
  const round = loop.eval_round;
  if (round && round.patch_status !== "none") {
    const tone: Tone =
      round.patch_status === "admitted"
        ? "accent"
        : round.patch_status === "rejected"
          ? "err"
          : "default";
    return {
      label: "采纳",
      value: PATCH_LABEL[round.patch_status] ?? round.patch_status,
      hint: `${round.smoke_passed}/${round.smoke_cases} 冒烟 · 配对 +${round.pairs_wins}/-${round.pairs_losses}`,
      tone,
      icon: CheckCircle2,
      href: loop.suite ? evalSuiteHref(loop.project_id, loop.suite.id, loop.suite.squad_id) : undefined,
    };
  }
  return {
    label: "采纳",
    value: "暂无提案",
    hint: "看完发现可生成提案",
    tone: "muted",
    icon: CheckCircle2,
  };
}

function nextStage(loop: TrainingLoop): Stage {
  if (loop.next_goal) {
    return {
      label: "下一轮",
      value: `第 ${loop.round_no + 1} 轮`,
      hint: `已生成 · ${STATUS_LABEL[loop.next_goal.status] ?? loop.next_goal.status}`,
      tone: "accent",
      icon: Repeat2,
      href: `/goals/${loop.next_goal.id}`,
    };
  }
  if (loop.proposal?.status === "approved") {
    return {
      label: "下一轮",
      value: "待发起",
      hint: "从提案页启动下一轮",
      tone: "warn",
      icon: Repeat2,
      href: loop.blueprint_id ? `/workflows/${loop.blueprint_id}#wf-proposals` : undefined,
    };
  }
  return {
    label: "下一轮",
    value: "—",
    hint: "采纳后自动带出版本",
    tone: "muted",
    icon: Repeat2,
  };
}

function loopStages(loop: TrainingLoop): Stage[] {
  return [
    suiteStage(loop),
    taskStage(loop),
    findingsStage(loop),
    adoptionStage(loop),
    nextStage(loop),
  ];
}

function buildGroups(
  loops: TrainingLoop[],
  suites: EvalSuite[],
  blueprints: Blueprint[],
  domains: { id: string; name: string }[],
): WorkflowGroup[] {
  const names = new Map(blueprints.map((blueprint) => [blueprint.id, blueprint.name]));
  const squadByBlueprint = new Map(blueprints.map((blueprint) => [blueprint.id, blueprint.squad_id]));
  const latestVersionByBlueprint = new Map(
    blueprints.map((blueprint) => [blueprint.id, blueprint.latest_version_id]),
  );
  const domainNames = new Map(domains.map((domain) => [domain.id, domain.name]));
  const groups = new Map<string, WorkflowGroup>();

  const ensure = (projectId: string, blueprintId: string, fallbackName = "", squadId = "") => {
    const key = `${projectId}::${blueprintId || "auto"}`;
    let group = groups.get(key);
    if (!group) {
      const name =
        blueprintId === ""
          ? "自动拆解（未固定工作流）"
          : names.get(blueprintId) || fallbackName || `工作流 ${shortId(blueprintId)}`;
      group = {
        key,
        projectId,
        squadId: squadId || squadByBlueprint.get(blueprintId) || "",
        domainName: domainNames.get(projectId) || (projectId ? shortId(projectId) : "—"),
        blueprintId,
        latestVersionId: blueprintId ? latestVersionByBlueprint.get(blueprintId) || "" : "",
        name,
        loops: [],
        suites: [],
        latestActivity: "",
      };
      groups.set(key, group);
    } else if (fallbackName && group.name.startsWith("工作流 ")) {
      group.name = fallbackName;
    }
    if (!group.squadId && squadId) group.squadId = squadId;
    return group;
  };

  for (const loop of loops) {
    const group = ensure(loop.project_id, loop.blueprint_id, loop.blueprint_name, loop.suite?.squad_id);
    if (!group.latestVersionId && loop.workflow_version_id) {
      group.latestVersionId = loop.workflow_version_id;
    }
    group.loops.push(loop);
  }
  for (const suite of suites) {
    ensure(suite.project_id, suite.blueprint_id, "", suite.squad_id).suites.push(suite);
  }

  for (const group of groups.values()) {
    group.loops.sort((a, b) => a.round_no - b.round_no || a.created_at.localeCompare(b.created_at));
    group.suites.sort((a, b) => a.version - b.version);
    group.latestActivity =
      [
        ...group.loops.map((loop) => loop.created_at),
        ...group.suites.map((suite) => suite.created_at),
      ]
        .sort()
        .slice(-1)[0] || "";
  }

  return [...groups.values()].sort((a, b) => {
    const attention = (group: WorkflowGroup) =>
      group.loops.some((loop) => loop.proposal?.status === "pending") ? 2 : 0;
    const running = (group: WorkflowGroup) => group.loops.filter(roundActive).length;
    return (
      attention(b) - attention(a) ||
      running(b) - running(a) ||
      b.latestActivity.localeCompare(a.latestActivity)
    );
  });
}

function StageCell({ stage, index }: { stage: Stage; index: number }) {
  const Icon = stage.icon;
  const tone = stage.tone ?? "default";
  const card = (
    <div
      className={cn(
        "flex h-full w-full flex-col rounded-lg border px-3 py-2.5 transition-colors",
        STAGE_CELL[tone],
        stage.href && "group-hover:border-accent/45 group-hover:bg-surface-2/45",
      )}
    >
      <div className="flex items-center gap-1.5 text-[10px] tracking-[0.08em] text-ink-3">
        <Icon className="h-3 w-3 shrink-0" />
        <span className="font-mono">{String(index + 1).padStart(2, "0")}</span>
        <span className="truncate">{stage.label}</span>
      </div>
      <p
        className={cn("mt-1.5 truncate font-mono text-[12px] font-medium tabular-nums", TONE_TEXT[tone])}
        title={stage.value}
      >
        {stage.value}
      </p>
      <p className="mt-1 line-clamp-2 text-[10px] leading-relaxed text-ink-3" title={stage.hint}>
        {stage.hint}
      </p>
    </div>
  );

  return (
    <div className="flex min-w-[138px] flex-1">
      {stage.href ? (
        <Link href={stage.href} className="group flex w-full rounded-lg focus-visible:outline-none">
          {card}
        </Link>
      ) : (
        card
      )}
    </div>
  );
}

function SuiteChip({
  suite,
  active,
  evalRound,
  pinnedVersion,
}: {
  suite: EvalSuite;
  active: boolean;
  evalRound?: LoopEvalRound;
  pinnedVersion?: number;
}) {
  const meta = SUITE_META[suite.status] ?? SUITE_META.draft;
  const pin = pinnedVersion ? `v${pinnedVersion}` : shortId(suite.blueprint_version_id);
  const verdict = evalRound
    ? `最近判定：冒烟 ${evalRound.smoke_passed}/${evalRound.smoke_cases}，配对 +${evalRound.pairs_wins}/-${evalRound.pairs_losses}`
    : "还没有训练轮判定";
  return (
    <Link
      href={evalSuiteHref(suite.project_id, suite.id, suite.squad_id)}
      title={`评测集 v${suite.version} · ${meta.label} · ${suite.case_count} 用例 · 钉住 ${pin}\n${verdict}`}
      className={cn(
        "inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-md border px-2 py-1 text-[11px] transition-colors hover:brightness-110",
        meta.cls,
        active && "ring-1 ring-accent/35",
      )}
    >
      <span className="font-mono font-semibold">v{suite.version}</span>
      <span>{meta.label}</span>
      <span className="opacity-80">{suite.case_count} 用例</span>
      <span className="font-mono opacity-60">钉 {pin}</span>
      {evalRound ? (
        <span className="font-mono opacity-70">
          +{evalRound.pairs_wins}/-{evalRound.pairs_losses}
        </span>
      ) : null}
    </Link>
  );
}

function RoundRow({ loop, last }: { loop: TrainingLoop; last: boolean }) {
  const stages = loopStages(loop);
  return (
    <div className={cn("px-5 py-4", !last && "border-b border-line")}>
      <div className="flex flex-wrap items-center gap-2">
        <span className="inline-flex h-6 min-w-[34px] items-center justify-center rounded-full border border-accent/30 bg-accent/[0.08] px-2 font-mono text-[10px] font-medium text-accent">
          R{loop.round_no}
        </span>
        <Link
          href={`/goals/${loop.goal_id}`}
          className="min-w-0 truncate text-sm font-medium text-ink hover:text-accent"
        >
          {loop.goal_title}
        </Link>
        <Badge status={loop.goal_status} />
        {loop.execution_mode === "train" ? (
          <>
            <span className="rounded border border-accent/25 bg-accent/[0.06] px-1.5 py-0.5 text-[10px] text-accent">
              迭代开
            </span>
            <span
              className="rounded border border-line bg-surface-2 px-1.5 py-0.5 text-[10px] text-ink-2"
              title={iterationFocusHint(loop.iteration_focus)}
            >
              方向 · {iterationFocusLabel(loop.iteration_focus)}
            </span>
          </>
        ) : null}
        <span className="ml-auto text-[11px] text-ink-3">{relTime(loop.created_at)}</span>
        <div className="flex shrink-0 items-center gap-1.5">
          <Link
            href={`/goals/${loop.goal_id}`}
            className="inline-flex h-7 items-center gap-1 rounded-md border border-line px-2 text-[11px] text-ink-2 hover:border-accent/50 hover:text-accent"
          >
            任务
            <ArrowUpRight className="h-3 w-3" />
          </Link>
          {loop.session ? (
            <Link
              href={`/training/${loop.session.id}`}
              className="inline-flex h-7 items-center gap-1 rounded-md border border-line px-2 text-[11px] text-ink-2 hover:border-accent/50 hover:text-accent"
            >
              迭代详情
              <ArrowUpRight className="h-3 w-3" />
            </Link>
          ) : null}
        </div>
      </div>

      <div className="mt-3 overflow-x-auto pb-1">
        <div className="flex min-w-[920px] items-stretch">
          {stages.map((stage, index) => (
            <Fragment key={stage.label}>
              <StageCell stage={stage} index={index} />
              {index < stages.length - 1 ? (
                <span className="flex w-5 shrink-0 items-center justify-center text-ink-3/50" aria-hidden="true">
                  <ChevronRight className="h-3.5 w-3.5" />
                </span>
              ) : null}
            </Fragment>
          ))}
        </div>
      </div>
    </div>
  );
}

function WorkflowCard({
  group,
  onNewTask,
}: {
  group: WorkflowGroup;
  onNewTask: (group: WorkflowGroup) => void;
}) {
  const first = group.loops[0];
  const latest = group.loops[group.loops.length - 1];
  const pending = [...group.loops].reverse().find((loop) => loop.proposal?.status === "pending");
  const activeCount = group.loops.filter(roundActive).length;
  const activeSuiteId = latest?.suite?.id || "";
  const evals = new Map<string, LoopEvalRound>();
  const pinnedVersions = new Map<string, number>();
  for (const loop of group.loops) {
    if (loop.suite && loop.eval_round) evals.set(loop.suite.id, loop.eval_round);
    if (loop.workflow_version_id) pinnedVersions.set(loop.workflow_version_id, loop.blueprint_version);
  }
  const roundText =
    group.loops.length === 0
      ? "还没有训练轮次"
      : group.loops.length === 1
        ? `R${first.round_no}`
        : `R${first.round_no}–R${latest.round_no}，共 ${group.loops.length} 轮`;

  // 折叠状态：默认展开；挂载后按本项目记忆回读（SSR 首帧不碰 localStorage）
  const [collapsed, setCollapsed] = useState(false);
  useEffect(() => {
    setCollapsed(readCollapsedFlag(group.key));
  }, [group.key]);

  function toggleCollapsed() {
    setCollapsed((prev) => {
      const next = !prev;
      writeCollapsedFlag(group.key, next);
      return next;
    });
  }

  return (
    <section className="overflow-hidden rounded-xl border border-line bg-surface-1 shadow-xs">
      <header
        className={cn(
          "flex flex-wrap items-start gap-3 px-5 py-4",
          !collapsed && "border-b border-line",
        )}
      >
        <span className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-line bg-surface-2 text-ink-2">
          <GitBranch className="h-4 w-4" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            {group.blueprintId ? (
              <Link
                href={`/workflows/${group.blueprintId}`}
                className="truncate text-[15px] font-semibold text-ink hover:text-accent"
              >
                {group.name}
              </Link>
            ) : (
              <span className="truncate text-[15px] font-semibold text-ink">{group.name}</span>
            )}
            {latest ? <Badge status={latest.goal_status} /> : null}
            {pending ? (
              <span className="rounded border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-300">
                提案待拍板
              </span>
            ) : null}
            {activeCount ? (
              <span className="inline-flex items-center gap-1 rounded border border-accent/25 bg-accent/[0.06] px-1.5 py-0.5 text-[10px] text-accent">
                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-accent" />
                {activeCount} 轮进行中
              </span>
            ) : null}
            {!group.loops.length && group.suites.length ? (
              <span className="rounded border border-sky-500/30 bg-sky-500/10 px-1.5 py-0.5 text-[10px] text-sky-300">
                等待第一轮
              </span>
            ) : null}
          </div>
          <p className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-[11px] text-ink-3">
            <span>{group.domainName}</span>
            <span aria-hidden="true">·</span>
            <span>{roundText}</span>
            {latest?.blueprint_version ? (
              <>
                <span aria-hidden="true">·</span>
                <span className="font-mono">最新 v{latest.blueprint_version}</span>
              </>
            ) : null}
            <span aria-hidden="true">·</span>
            <span>最近 {group.latestActivity ? relTime(group.latestActivity) : "—"}</span>
          </p>
        </div>
        <div className="flex w-full shrink-0 flex-wrap items-center justify-end gap-2 sm:w-auto">
          <button
            type="button"
            onClick={toggleCollapsed}
            aria-expanded={!collapsed}
            aria-label={`${collapsed ? "展开" : "收起"} ${group.name}`}
            title={collapsed ? "展开该项目明细" : "收起该项目明细"}
            className="inline-flex h-7 items-center gap-1 rounded-md border border-line px-2 text-[11px] text-ink-2 hover:border-accent/50 hover:text-accent"
          >
            <ChevronDown
              className={cn("h-3 w-3 transition-transform", collapsed && "-rotate-90")}
              aria-hidden="true"
            />
            {collapsed ? "展开" : "收起"}
          </button>
          {pending && group.blueprintId ? (
            <Link
              href={`/workflows/${group.blueprintId}#wf-proposals`}
              className="inline-flex h-7 items-center rounded-md border border-amber-500/30 bg-amber-500/10 px-2 text-[11px] text-amber-300 hover:brightness-110"
            >
              去拍板
            </Link>
          ) : null}
          {group.blueprintId ? (
            <Link
              href={`/workflows/${group.blueprintId}`}
              className="inline-flex h-7 items-center gap-1 rounded-md border border-line px-2 text-[11px] text-ink-2 hover:border-accent/50 hover:text-accent"
            >
              打开工作流
              <ArrowUpRight className="h-3 w-3" />
            </Link>
          ) : null}
          {group.blueprintId ? (
            <button
              type="button"
              onClick={() => onNewTask(group)}
              className="inline-flex h-7 items-center gap-1 rounded-md border border-accent/30 bg-accent/[0.08] px-2 text-[11px] text-accent hover:brightness-110"
            >
              <Plus className="h-3 w-3" />
              新建训练任务
            </button>
          ) : null}
        </div>
      </header>

      {collapsed ? null : (
        <>
          <div className="border-b border-line bg-surface-2/20 px-5 py-3">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
              <span className="inline-flex items-center gap-1.5 text-[11px] font-medium text-ink-2">
                <FlaskConical className="h-3.5 w-3.5 text-ink-3" />
                评测集
              </span>
              <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
                {group.suites.length ? (
                  group.suites.map((suite) => (
                    <SuiteChip
                      key={suite.id}
                      suite={suite}
                      active={suite.id === activeSuiteId}
                      evalRound={evals.get(suite.id)}
                      pinnedVersion={pinnedVersions.get(suite.blueprint_version_id)}
                    />
                  ))
                ) : (
                  <span className="text-[11px] text-ink-3">
                    尚未建立评测集。训练轮次可以继续，但没有同题实验判据；建议先冻结一个版本。
                  </span>
                )}
              </div>
              <Link
                href={evalGroupHref(group)}
                className="inline-flex w-full items-center justify-end gap-1 text-[11px] text-ink-3 hover:text-accent sm:w-auto"
              >
                管理评测集
                <ArrowUpRight className="h-3 w-3" />
              </Link>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2 border-b border-line px-5 py-2.5">
            <span className="text-[11px] font-medium text-ink-2">训练全过程</span>
            <span className="font-mono text-[10px] text-ink-3">{group.loops.length} 轮</span>
            <span className="ml-auto hidden text-[10px] tracking-[0.04em] text-ink-3 sm:block">
              从左到右：评测集 → 发起任务 → 发现 → 采纳 → 下一轮
            </span>
          </div>

          {group.loops.length ? (
            <div>
              {group.loops.map((loop, index) => (
                <RoundRow key={loop.goal_id} loop={loop} last={index === group.loops.length - 1} />
              ))}
            </div>
          ) : (
            <div className="px-5 py-8 text-center">
              <p className="text-sm text-ink-2">
                {group.suites.length
                  ? "评测集已经在位，下一步是发起第一轮训练任务。"
                  : "这个工作流还没有训练记录。先建评测集，再发起一轮训练。"}
              </p>
              <p className="mx-auto mt-1 max-w-md text-xs leading-relaxed text-ink-3">
                第一轮会从「评测集」开始，跑完执行后产出发现与提案，再把版本带到下一轮。
              </p>
              <div className="mt-3 flex justify-center gap-2">
                <Link
                  href={evalGroupHref(group)}
                  className="rounded-md border border-line px-3 py-1.5 text-xs text-ink-2 hover:border-accent/50 hover:text-accent"
                >
                  打开评测集
                </Link>
                <button
                  type="button"
                  onClick={() => onNewTask(group)}
                  className="inline-flex items-center gap-1 rounded-md bg-accent px-3 py-1.5 text-xs font-medium text-accent-ink hover:brightness-110"
                >
                  <Plus className="h-3.5 w-3.5" />
                  新建训练任务
                </button>
              </div>
            </div>
          )}
        </>
      )}
    </section>
  );
}

export default function TrainingPage() {
  const { open } = useCreateDialog();
  const domains = useDomains();
  const [projectId, setDomainId] = useState("");
  const [days, setDays] = useState(90);
  const [q, setQ] = useState("");
  const lifecycle = useTrainingLifecycle(projectId, days);
  const suites = useEvalSuites(projectId || undefined);
  const blueprints = useBlueprints(undefined, projectId || undefined);

  const loops = useMemo(() => lifecycle.data?.loops ?? [], [lifecycle.data]);
  const suiteList = useMemo(() => suites.data ?? [], [suites.data]);
  const groups = useMemo(
    () => buildGroups(loops, suiteList, blueprints.data ?? [], domains.data ?? []),
    [loops, suiteList, blueprints.data, domains.data],
  );
  const filtered = useMemo(() => {
    const needle = q.trim().toLowerCase();
    if (!needle) return groups;
    return groups.filter((group) =>
      [
        group.name,
        group.domainName,
        ...group.loops.map(
          (loop) =>
            `${loop.goal_title} R${loop.round_no} ${loop.blueprint_name} ${loop.proposal?.title || ""}`,
        ),
        ...group.suites.map((suite) => `v${suite.version} ${suite.status} 评测集`),
      ]
        .join(" ")
        .toLowerCase()
        .includes(needle),
    );
  }, [groups, q]);

  const active = loops.filter(roundActive).length;
  const pending = loops.filter((loop) => loop.proposal?.status === "pending").length;
  const frozenSuites = suiteList.filter((suite) => suite.status === "frozen").length;
  const maxRound = loops.reduce((n, loop) => Math.max(n, loop.round_no), 0);

  return (
    <PageBody className="space-y-5">
      <PageHeader
        title="Loop"
        desc="训练按工作流组织：评测集和每一轮闭环都在本页展开，先看判据，再顺着轮次看它怎么跑到下一版。"
        action={
          <button
            type="button"
            onClick={() => open("task", { loop: true })}
            className="inline-flex h-8 items-center gap-1.5 rounded-md bg-accent px-3 text-xs font-medium text-accent-ink hover:brightness-110"
          >
            <Plus className="h-3.5 w-3.5" />
            新建训练任务
          </button>
        }
      />
      <LoopTabs />

      <StatStrip
        items={[
          {
            label: "训练工作流",
            value: groups.length,
            hint: `最近 ${days} 天 · ${loops.length} 轮 · 最多第 ${maxRound || 0} 轮`,
          },
          {
            label: "进行中",
            value: active,
            tone: active ? "info" : "muted",
            hint: active ? "含等待分析与分析中" : "没有在跑的轮次",
          },
          {
            label: "待拍板",
            value: pending,
            tone: pending ? "warn" : "muted",
            hint: pending ? "提案等你采纳或驳回" : "没有待决提案",
          },
          {
            label: "评测集",
            value: suites.isLoading && !suiteList.length ? "—" : suiteList.length,
            tone: frozenSuites ? "info" : "muted",
            hint: `${frozenSuites} 个已冻结 · 全部版本，不受时间窗限制`,
          },
        ]}
      />

      <Toolbar>
        <select
          className={cn(inputCls, "h-8 w-48 cursor-pointer text-xs")}
          value={projectId}
          onChange={(event) => setDomainId(event.target.value)}
        >
          <option value="">全部项目</option>
          {(domains.data ?? []).map((domain) => (
            <option key={domain.id} value={domain.id}>
              {domain.name}
            </option>
          ))}
        </select>
        <select
          className={cn(inputCls, "h-8 w-28 cursor-pointer text-xs")}
          value={days}
          onChange={(event) => setDays(Number(event.target.value))}
        >
          <option value={7}>最近 7 天</option>
          <option value={30}>最近 30 天</option>
          <option value={90}>最近 90 天</option>
          <option value={365}>最近 1 年</option>
        </select>
        <label className="relative">
          <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-3" />
          <input
            className={cn(inputCls, "h-8 w-64 pl-7 text-xs")}
            placeholder="搜工作流、轮次或评测集…"
            value={q}
            onChange={(event) => setQ(event.target.value)}
          />
        </label>
        <span className="ml-auto text-[11px] text-ink-3">
          {filtered.length} 个工作流 · {filtered.reduce((n, group) => n + group.loops.length, 0)} 轮
        </span>
      </Toolbar>

      {(suites.isError || blueprints.isError) && (
        <div className="rounded-md border border-amber-500/30 bg-amber-500/10 px-3.5 py-2.5 text-xs leading-relaxed text-amber-300">
          评测集或工作流名称读取失败，训练轮次仍可查看。
          {suites.isError ? ` 评测集：${String(suites.error)}` : ""}
          {blueprints.isError ? ` 工作流：${String(blueprints.error)}` : ""}
        </div>
      )}

      {lifecycle.isLoading && !loops.length ? (
        <div className="space-y-4">
          {[0, 1].map((index) => (
            <div key={index} className="h-64 animate-pulse rounded-xl border border-line bg-surface-1" />
          ))}
        </div>
      ) : lifecycle.isError ? (
        <SectionCard title="训练闭环">
          <div className="px-4 py-6 text-xs text-err">
            训练闭环暂时不可用：{String(lifecycle.error)}
          </div>
        </SectionCard>
      ) : !filtered.length ? (
        <SectionCard title="训练工作流">
          <Empty icon={<Dumbbell className="h-5 w-5" />}>
            {q
              ? "没有匹配的工作流、轮次或评测集，换个关键词。"
              : "还没有训练工作流。先给工作流冻结一个评测集，再发起第一轮训练；两者都会出现在这里。"}
          </Empty>
          {!q ? (
            <div className="flex justify-center gap-2 pb-6">
              <Link
                href={`/training/eval${projectId ? `?project_id=${encodeURIComponent(projectId)}` : ""}`}
                className="inline-flex items-center gap-1 rounded-md border border-line px-3 py-1.5 text-xs text-ink-2 hover:border-accent/50 hover:text-accent"
              >
                <FlaskConical className="h-3.5 w-3.5" />
                打开评测集
              </Link>
              <button
                type="button"
                onClick={() => open("task", { loop: true })}
                className="inline-flex items-center gap-1 rounded-md bg-accent px-3 py-1.5 text-xs font-medium text-accent-ink hover:brightness-110"
              >
                <Plus className="h-3.5 w-3.5" />
                新建训练任务
              </button>
            </div>
          ) : null}
        </SectionCard>
      ) : (
        <div className="space-y-4">
          {filtered.map((group) => (
            <WorkflowCard
              key={group.key}
              group={group}
              onNewTask={(g) =>
                open("task", {
                  loop: true,
                  squadId: g.squadId,
                  projectId: g.projectId,
                  blueprintVersionId: g.latestVersionId,
                })
              }
            />
          ))}
        </div>
      )}

      <p className="px-1 text-[11px] leading-relaxed text-ink-3">
        评测集展示该项目下所有版本，不受上方时间窗限制；训练轮次按所选时间窗加载。每一轮沿用同一套五步口径：
        评测集 → 发起任务 → 迭代发现 → 采纳 → 下一轮。执行进度统一汇总到消息中心的训练进度看板。
      </p>
    </PageBody>
  );
}
