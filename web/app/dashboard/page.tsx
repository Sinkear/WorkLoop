"use client";

import Link from "next/link";
import { useEffect, useMemo } from "react";
import {
  Activity,
  ArrowRight,
  Clock3,
  FolderGit2,
  ListChecks,
  Server,
  ShieldAlert,
  Sparkles,
  TriangleAlert,
} from "lucide-react";
import {
  useAgents,
  useDomains,
  useGoals,
  useMachines,
  usePendingGates,
  useRsiSessions,
  useSchedules,
  useSquads,
  useTrainingLifecycle,
} from "@/lib/queries";
import { useCreateDialog } from "@/components/create/create-dialog";
import { Badge, Empty, PageBody, PageHeader, SectionCard, StatStrip } from "@/components/ui";
import { LoopTabs } from "@/components/loop-tabs";
import { STATUS_LABEL } from "@/components/ui";
import { iterationFocusLabel } from "@/lib/iteration-focus";
import { cn, relTime } from "@/lib/utils";
import {
  attentionKeyOfGate,
  attentionKeyOfGoal,
  isAttentionGoal,
  markAttentionSeen,
} from "@/lib/attention-seen";
import type { Goal, PendingGate, RsiSession, TrainingLoop } from "@/lib/types";

type TrainingProgress = {
  phase: string;
  percent: number;
  detail: string;
  tone: "execution" | "waiting" | "analyzing";
};

const TRAINING_PROGRESS_TONE: Record<
  TrainingProgress["tone"],
  { dot: string; bar: string; text: string }
> = {
  execution: { dot: "bg-accent", bar: "bg-accent", text: "text-accent" },
  waiting: { dot: "bg-amber-400", bar: "bg-amber-400", text: "text-amber-300" },
  analyzing: { dot: "bg-sky-400", bar: "bg-sky-400", text: "text-sky-300" },
};

function isRunningTraining(loop: TrainingLoop) {
  if (loop.session?.status === "analyzing") return true;
  if (loop.goal_status === "active") return true;
  // Once a task ends, the session stays waiting for the analysis worker. It is
  // still part of the live training pipeline; review/backlog sessions are not.
  return (
    loop.session?.status === "waiting" &&
    loop.goal_status !== "review" &&
    loop.goal_status !== "backlog"
  );
}

// The bar is a phase bar, not a fake ETA: execution moves from 14% to 60% as
// workflow nodes are verified, then jumps to waiting-analysis / analyzing.
// That keeps the dashboard honest when a workflow has not expanded yet.
function trainingProgress(loop: TrainingLoop): TrainingProgress {
  const session = loop.session;
  if (session?.status === "analyzing") {
    return {
      phase: "分析中",
      percent: 84,
      detail: session.node_count
        ? `正在分析 ${session.node_count} 个执行节点，产出卡点与提案`
        : "正在抽取执行图、卡点与可改流程",
      tone: "analyzing",
    };
  }
  if (loop.goal_status === "active") {
    if (loop.sub_goal_total > 0) {
      const ratio = loop.sub_goal_done / loop.sub_goal_total;
      const percent = Math.min(62, 14 + Math.round(ratio * 46));
      const nodes =
        loop.sub_goal_done === loop.sub_goal_total
          ? "节点已验收，等待任务收口"
          : `${loop.sub_goal_done}/${loop.sub_goal_total} 个节点已验收`;
      const runs = loop.active_runs > 0 ? ` · ${loop.active_runs} 个执行单元在跑` : "";
      return { phase: "执行中", percent, detail: nodes + runs, tone: "execution" };
    }
    return {
      phase: "执行中",
      percent: 18,
      detail:
        loop.active_runs > 0
          ? `${loop.active_runs} 个执行单元在跑，等待工作流展开`
          : "负责人正在拆解任务",
      tone: "execution",
    };
  }
  if (session?.status === "waiting") {
    return {
      phase: "等待分析",
      percent: 66,
      detail: "任务已结束，等待迭代分析启动",
      tone: "waiting",
    };
  }
  return { phase: "执行中", percent: 20, detail: "正在同步训练状态", tone: "execution" };
}

function until(iso: string): string {
  if (!iso) return "未排期";
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return iso;
  const diff = t - Date.now();
  if (diff <= 0) return "即将触发";
  const minutes = Math.round(diff / 60000);
  if (minutes < 60) return `${minutes} 分钟后`;
  const hours = Math.round(minutes / 60);
  if (hours < 24) return `${hours} 小时后`;
  return `${Math.round(hours / 24)} 天后`;
}

export default function WorkbenchPage() {
  const { open } = useCreateDialog();
  const { data: goals } = useGoals();
  const { data: pendingGates } = usePendingGates();
  const { data: domains } = useDomains();
  const { data: squads } = useSquads();
  const { data: agents } = useAgents();
  const { data: schedules } = useSchedules();
  const { data: sessions } = useRsiSessions();
  const { data: machines } = useMachines();
  const trainingLifecycle = useTrainingLifecycle("", 365);

  const projects = domains ?? [];
  const allGoals = goals ?? [];
  const allSessions = sessions ?? [];
  const runningTraining = useMemo(() => {
    const rank = (loop: TrainingLoop) => {
      if (loop.goal_status === "active") return 0;
      if (loop.session?.status === "analyzing") return 1;
      return 2;
    };
    return [...(trainingLifecycle.data?.loops ?? [])]
      .filter(isRunningTraining)
      .sort((a, b) => rank(a) - rank(b) || b.created_at.localeCompare(a.created_at));
  }, [trainingLifecycle.data]);
  const runningTrainingIds = useMemo(
    () => new Set(runningTraining.map((loop) => loop.goal_id)),
    [runningTraining],
  );

  const projectName = useMemo(() => new Map(projects.map((d) => [d.id, d.name])), [projects]);
  const ownerName = useMemo(() => {
    const map = new Map<string, string>();
    (squads ?? []).forEach((s) => map.set(`squad:${s.id}`, s.name));
    (agents ?? []).forEach((a) => map.set(`agent:${a.id}`, a.name));
    return map;
  }, [squads, agents]);
  const sessionByGoal = useMemo(() => new Map(allSessions.map((s) => [s.goal_id, s])), [allSessions]);

  // 卡点判定复用 lib/attention-seen 的 isAttentionGoal：nav 侧栏徽标
  // （components/nav.tsx）用同一个谓词，两处漂移会造成"侧栏亮红点、
  // 工作台清单没有该条"的错位。
  const attention = useMemo(() => allGoals.filter(isAttentionGoal), [allGoals]);
  // 工作流人工门不改变 goal.status：只数 review/failed/attention 会让
  // 「流程停在 gate 上等人」完全隐形。人工门与待审批合并成「待我处理」。
  const heldGates = pendingGates?.gates ?? [];
  const attentionCount = attention.length + heldGates.length;
  // 红点走 app 式通知语义：徽标 = 新出现且还没看过的条数，点开工作台
  // 即视为已读、红点消失；清单本身一直保留到处理完成。账本见
  // lib/attention-seen.ts。
  const attentionKeys = useMemo(
    () => [
      ...heldGates.map(attentionKeyOfGate),
      ...attention.map(attentionKeyOfGoal),
    ],
    [heldGates, attention]
  );
  // 「点开即已读」（nav.tsx 的徽标 tooltip 承诺了这一点，这里是兑现
  // 它的代码）：进入工作台就把当前可见卡点记为已看，侧栏红点随之熄灭。
  // 之后新冒出来的卡点会改变 attentionKeys，effect 重跑、逐条补记。
  useEffect(() => {
    if (attentionKeys.length) markAttentionSeen(attentionKeys);
  }, [attentionKeys]);
  const activeGoals = allGoals.filter((g) => g.status === "active");
  const activeTrainingCount = runningTraining.filter((loop) => loop.goal_status === "active").length;
  const waitingAnalysisCount = runningTraining.length - activeTrainingCount;
  // Training rounds live in the progress board above; this list is for the
  // rest of the active work. The fallback keeps training goals visible here
  // when the lifecycle query has not loaded (or failed).
  const active = activeGoals.filter((g) => !runningTrainingIds.has(g.id));
  const done = allGoals
    .filter((g) => g.status === "done")
    .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime())
    .slice(0, 5);
  const readyReviews = allSessions.filter((s) => s.status === "ready");
  const upcoming = (schedules ?? [])
    .filter((s) => s.enabled && s.next_run_at)
    .sort((a, b) => new Date(a.next_run_at).getTime() - new Date(b.next_run_at).getTime())
    .slice(0, 4);
  const activeSchedules = (schedules ?? []).filter((s) => s.enabled).length;

  const showOnboarding = projects.length === 0;
  const machineCount = (machines ?? []).length;

  const ownerOf = (goal: Goal) => ownerName.get(`${goal.assignee_type}:${goal.assignee_id}`) || "未指派";

  // StatStrip 第一格的 hint（MINOR-3：不写嵌套三元，读起来像条件表）：
  // 无卡点 / 有卡点（新冒出的会重新亮红点，点开工作台即已读）。
  let attentionHint = "没有卡点";
  if (attentionCount > 0) {
    attentionHint = "条目保留到处理完成；新出现的会再亮红点";
  }

  return (
    <PageBody className="space-y-5">
      <PageHeader
        title="Loop 工作台"
        desc="消息中心：训练进度看板回答「跑到哪了」，再看需要你拍板的事和其余在跑的活。"
      />
      <LoopTabs />

      {showOnboarding ? (
        <SectionCard title="三步开始" desc="不用先配置一堆东西，先让一条任务跑起来。">
          <div className="grid gap-3 md:grid-cols-3">
            <Step
              n="1"
              title="连接运行环境"
              desc={machineCount > 0 ? `已有 ${machineCount} 台机器，运行环境就绪。` : "装好 workloop 后，机器会出现在运行环境里。"}
              href="/infra"
              action={machineCount > 0 ? "查看运行环境" : "去连机器"}
            />
            <Step
              n="2"
              title="新建第一个项目"
              desc="挂上代码仓库或无仓库工作区；任务必须落在项目下。"
              onClick={() => open("project")}
              action="新建项目"
            />
            <Step
              n="3"
              title="新建第一条任务"
              desc="选负责人，决定用不用工作流，以及这次要不要迭代。"
              onClick={() => open("task")}
              action="新建任务"
            />
          </div>
          <div className="mt-3 rounded-md border border-line bg-surface-2/40 px-3 py-2 text-[12px] text-ink-3">
            也可以直接套用一条实践：项目和它的小队、任务一次建好。
            <Link href="/projects" className="ml-2 inline-flex items-center gap-1 text-accent hover:text-accent-dim">
              去项目页看实践 <ArrowRight className="h-3 w-3" />
            </Link>
          </div>
        </SectionCard>
      ) : null}

      <StatStrip
        items={[
          {
            label: "待我处理",
            value: attentionCount,
            tone: attentionCount ? "info" : "muted",
            hint: attentionHint,
          },
          {
            label: "进行中",
            value: activeGoals.length,
            tone: activeGoals.length ? "ok" : "muted",
            hint: activeGoals.length
              ? `训练轮次 ${activeTrainingCount} 个${
                  waitingAnalysisCount ? ` · 待分析 ${waitingAnalysisCount}` : ""
                } · 普通任务 ${active.length} 个`
              : "现在没有在跑的任务",
          },
          {
            label: "迭代待看",
            value: readyReviews.length,
            tone: readyReviews.length ? "info" : "muted",
            hint: readyReviews.length ? "分析已完成，等你读" : "没有待看的迭代",
          },
          {
            label: "启用中的定时任务",
            value: activeSchedules,
            tone: activeSchedules ? "ok" : "muted",
            hint: upcoming[0] ? `下一次 ${until(upcoming[0].next_run_at)}` : "没有排期",
          },
        ]}
      />

      <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_340px]">
        <div className="space-y-4">
          <SectionCard
            title="待我处理"
            count={attentionCount}
            desc="工作流人工门、审批、失败和 attention 卡点集中在这里。"
            action={
              <Link href="/goals" className="text-xs text-ink-3 hover:text-accent">
                全部任务 →
              </Link>
            }
            bodyClassName="p-0"
          >
            {attentionCount === 0 ? (
              <Empty icon={<Sparkles className="h-5 w-5" />}>
                没有需要你处理的卡点。去项目里看看，或者给小队派一条新任务。
              </Empty>
            ) : (
              <div className="divide-y divide-line">
                {heldGates.slice(0, 4).map((gate) => (
                  <ApprovalGateRow
                    key={`${gate.goal_id}:${gate.node_key}`}
                    gate={gate}
                    project={projectName.get(gate.project_id)}
                    onConsume={() => markAttentionSeen([attentionKeyOfGate(gate)])}
                  />
                ))}
                {attention.length > 0 && heldGates.length > 0 && (
                  <div className="px-4 py-1.5 text-[10px] uppercase tracking-[0.12em] text-ink-3">任务审批</div>
                )}
                {attention.slice(0, 6).map((goal) => (
                  <GoalRow
                    key={goal.id}
                    goal={goal}
                    project={projectName.get(goal.project_id)}
                    owner={ownerOf(goal)}
                    session={sessionByGoal.get(goal.id)}
                    onConsume={() => markAttentionSeen([attentionKeyOfGoal(goal)])}
                  />
                ))}
              </div>
            )}
          </SectionCard>

          <SectionCard
            title="普通任务进行中"
            count={active.length}
            desc="负责人正在推进、且不属于训练轮次的任务；训练进度在右边「迭代待看」下方单独展开。"
            bodyClassName="p-0"
          >
            {active.length === 0 ? (
              <Empty icon={<ListChecks className="h-5 w-5" />}>
                现在没有在跑的普通任务。空档期适合把重复的活配成定时任务。
              </Empty>
            ) : (
              <div className="divide-y divide-line">
                {active.slice(0, 6).map((goal) => (
                  <GoalRow
                    key={goal.id}
                    goal={goal}
                    project={projectName.get(goal.project_id)}
                    owner={ownerOf(goal)}
                    session={sessionByGoal.get(goal.id)}
                  />
                ))}
              </div>
            )}
          </SectionCard>

          <SectionCard
            title="最近完成"
            count={done.length}
            desc="完成后迭代是否生成、有没有可看的发现。"
            bodyClassName="p-0"
          >
            {done.length === 0 ? (
              <Empty icon={<ListChecks className="h-5 w-5" />}>
                还没有完成的任务。第一条任务跑完后，这里会出现它的结果和迭代入口。
              </Empty>
            ) : (
              <div className="divide-y divide-line">
                {done.map((goal) => (
                  <GoalRow
                    key={goal.id}
                    goal={goal}
                    project={projectName.get(goal.project_id)}
                    owner={ownerOf(goal)}
                    session={sessionByGoal.get(goal.id)}
                  />
                ))}
              </div>
            )}
          </SectionCard>
        </div>

        <div className="space-y-4">
          <SectionCard
            title="迭代待看"
            count={readyReviews.length}
            desc="分析已经跑完，读一下发现再决定改不改。"
            action={
              <Link href="/training" className="shrink-0 whitespace-nowrap text-xs text-ink-3 hover:text-accent">
                全部迭代
              </Link>
            }
            bodyClassName="p-0"
          >
            {readyReviews.length === 0 ? (
              <div className="px-4 py-5 text-[12px] text-ink-3">
                迭代只在任务开启「完成后迭代工作流」时生成；小队任务默认开启，自动拆解默认关闭。
              </div>
            ) : (
              <div className="divide-y divide-line">
                {readyReviews.slice(0, 4).map((session) => (
                  <ReviewRow key={session.id} session={session} projects={projectName} />
                ))}
              </div>
            )}
          </SectionCard>

          <SectionCard
            title="训练进度"
            count={runningTraining.length}
            desc="按工作流节点验收推进。"
            action={
              <Link
                href="/training"
                className="shrink-0 whitespace-nowrap text-xs text-ink-3 hover:text-accent"
              >
                打开 Loop →
              </Link>
            }
            bodyClassName="p-0"
          >
            {trainingLifecycle.isLoading && !runningTraining.length ? (
              <div className="grid gap-3 p-4">
                {[0, 1].map((index) => (
                  <div
                    key={index}
                    className="h-24 animate-pulse rounded-lg border border-line bg-surface-2/40"
                  />
                ))}
              </div>
            ) : trainingLifecycle.isError && !runningTraining.length ? (
              <div className="px-4 py-5 text-xs text-err">
                训练进度暂时不可用：{String(trainingLifecycle.error)}
              </div>
            ) : runningTraining.length === 0 ? (
              <Empty icon={<Activity className="h-5 w-5" />}>
                现在没有在跑的训练轮次。发起一轮训练后，执行、等待分析和分析中的进度会固定显示在这里。
              </Empty>
            ) : (
              <div className="divide-y divide-line">
                {runningTraining.map((loop) => (
                  <TrainingProgressRow
                    key={loop.goal_id}
                    loop={loop}
                    project={projectName.get(loop.project_id)}
                  />
                ))}
              </div>
            )}
          </SectionCard>

          <SectionCard
            title="定时任务"
            count={activeSchedules}
            desc="下一次自动派活的时间。"
            action={
              <Link href="/schedules" className="text-xs text-ink-3 hover:text-accent">
                查看定时任务
              </Link>
            }
            bodyClassName="p-0"
          >
            {upcoming.length === 0 ? (
              <div className="flex items-center gap-2 px-4 py-5 text-[12px] text-ink-3">
                <Clock3 className="h-4 w-4 shrink-0" />
                没有启用中的定时任务。
              </div>
            ) : (
              <div className="divide-y divide-line">
                {upcoming.map((schedule) => (
                  <Link
                    key={schedule.id}
                    href="/schedules"
                    className="flex items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2/50"
                  >
                    <Clock3 className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-sm text-ink">{schedule.name}</div>
                      <div className="truncate text-[11px] text-ink-3">
                        {projectName.get(schedule.project_id) || "未知项目"} · {schedule.cron_expression} · {schedule.timezone}
                      </div>
                    </div>
                    <span className="shrink-0 font-mono text-[11px] text-ink-3">{until(schedule.next_run_at)}</span>
                  </Link>
                ))}
              </div>
            )}
          </SectionCard>

          <SectionCard
            title="我的项目"
            count={projects.length}
            desc="项目是任务的归属地。"
            action={
              <Link href="/projects" className="text-xs text-ink-3 hover:text-accent">
                查看项目
              </Link>
            }
            bodyClassName="p-0"
          >
            {projects.length === 0 ? (
              <Empty icon={<FolderGit2 className="h-5 w-5" />}>
                还没有项目。用左上角「新建」建一个，任务才有地方落地。
              </Empty>
            ) : (
              <div className="divide-y divide-line">
                {projects.slice(0, 4).map((project) => {
                  const goalCount = allGoals.filter((g) => g.project_id === project.id).length;
                  const scheduleCount = (schedules ?? []).filter((s) => s.project_id === project.id).length;
                  return (
                    <Link
                      key={project.id}
                      href={`/projects/${project.id}`}
                      className="flex items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2/50"
                    >
                      <FolderGit2 className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-sm text-ink">{project.name}</div>
                        <div className="text-[11px] text-ink-3">
                          {goalCount} 个任务 · {scheduleCount} 个定时任务
                        </div>
                      </div>
                      <ArrowRight className="h-3.5 w-3.5 shrink-0 text-ink-3" />
                    </Link>
                  );
                })}
              </div>
            )}
          </SectionCard>

          {!showOnboarding && machineCount === 0 && (
            <div className="flex items-start gap-2 rounded-lg border border-amber-500/25 bg-amber-500/5 px-3 py-2.5 text-[12px] text-amber-200/90">
              <Server className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>
                还没有连接机器，Agent 没有地方执行。先
                <Link href="/infra" className="mx-1 text-accent hover:underline">
                  连一台机器
                </Link>
                。
              </span>
            </div>
          )}

          <div className="flex items-start gap-2 rounded-lg border border-line bg-surface-2/30 px-3 py-2.5 text-[12px] text-ink-3">
            <TriangleAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>迭代不是训练模型。它只读一次执行的实际图，指出卡点和可优化的流程。</span>
          </div>
        </div>
      </div>
    </PageBody>
  );
}

function TrainingProgressRow({
  loop,
  project,
}: {
  loop: TrainingLoop;
  project?: string;
}) {
  const progress = trainingProgress(loop);
  const tone = TRAINING_PROGRESS_TONE[progress.tone];
  const href = loop.session ? `/training/${loop.session.id}` : `/goals/${loop.goal_id}`;
  return (
    <Link
      href={href}
      className="block px-4 py-3.5 transition-colors hover:bg-surface-2/45"
    >
      <div className="flex items-start gap-3">
        <span
          className={cn("mt-1.5 h-2 w-2 shrink-0 animate-pulse rounded-full", tone.dot)}
          aria-hidden="true"
        />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span className="min-w-0 truncate text-sm font-medium text-ink">{loop.goal_title}</span>
            <span className="shrink-0 font-mono text-[10px] text-ink-3">R{loop.round_no}</span>
          </div>
          <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[11px] text-ink-3">
            <span>{project || "未归属项目"}</span>
            <span aria-hidden="true">·</span>
            <span className="truncate">{loop.blueprint_name || "自动拆解"}</span>
            {loop.suite ? (
              <>
                <span aria-hidden="true">·</span>
                <span>评测集 v{loop.suite.version}</span>
              </>
            ) : null}
            {loop.iteration_focus ? (
              <>
                <span aria-hidden="true">·</span>
                <span>方向 {iterationFocusLabel(loop.iteration_focus)}</span>
              </>
            ) : null}
          </div>
        </div>
        <span className={cn("shrink-0 text-xs font-medium", tone.text)}>{progress.phase}</span>
      </div>
      <div className="mt-2.5 flex items-center gap-2">
        <div
          className="h-1.5 min-w-0 flex-1 overflow-hidden rounded-full bg-surface-3"
          role="progressbar"
          aria-label={`${loop.goal_title} 训练进度`}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={progress.percent}
        >
          <div
            className={cn("h-full rounded-full transition-[width] duration-500", tone.bar)}
            style={{ width: `${progress.percent}%` }}
          />
        </div>
        <span className="shrink-0 font-mono text-[10px] text-ink-3">{progress.percent}%</span>
      </div>
      <p className="mt-1 truncate pl-5 text-[10px] leading-relaxed text-ink-3">{progress.detail}</p>
    </Link>
  );
}

function Step({
  n,
  title,
  desc,
  href,
  action,
  onClick,
}: {
  n: string;
  title: string;
  desc: string;
  href?: string;
  action: string;
  onClick?: () => void;
}) {
  return (
    <div className="rounded-lg border border-line bg-surface-1 p-3">
      <div className="mb-2 flex items-center gap-2">
        <span className="flex h-5 w-5 items-center justify-center rounded-full border border-accent/30 bg-accent/10 font-mono text-[11px] text-accent">
          {n}
        </span>
        <span className="text-sm font-medium text-ink">{title}</span>
      </div>
      <p className="min-h-10 text-[12px] leading-5 text-ink-3">{desc}</p>
      {onClick ? (
        <button
          type="button"
          onClick={onClick}
          className="mt-2 inline-flex items-center gap-1 text-[12px] text-accent hover:text-accent-dim"
        >
          {action} <ArrowRight className="h-3 w-3" />
        </button>
      ) : (
        <Link href={href ?? "/"} className="mt-2 inline-flex items-center gap-1 text-[12px] text-accent hover:text-accent-dim">
          {action} <ArrowRight className="h-3 w-3" />
        </Link>
      )}
    </div>
  );
}

function GoalRow({
  goal,
  project,
  owner,
  session,
  onConsume,
}: {
  goal: Goal;
  project?: string;
  owner: string;
  session?: RsiSession;
  onConsume?: () => void;
}) {
  return (
    <Link
      href={`/goals/${goal.id}`}
      onClick={onConsume}
      className="flex items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2/50"
    >
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm text-ink">{goal.title}</div>
        <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-ink-3">
          <span className="truncate">{project || "未归属项目"}</span>
          <span>·</span>
          <span className="truncate">{owner}</span>
          {goal.review_phase ? (
            <>
              <span>·</span>
              <span className="text-purple-300/80">{goal.review_phase === "awaiting_approval" ? "待审批" : "审查中"}</span>
            </>
          ) : null}
        </div>
      </div>
      {session?.status === "ready" && (
        <span className="shrink-0 rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] text-emerald-300">
          迭代可用
        </span>
      )}
      <Badge status={goal.status} className="shrink-0" />
      <span className="hidden shrink-0 font-mono text-[10px] text-ink-3 sm:block">{relTime(goal.created_at)}</span>
    </Link>
  );
}

function ApprovalGateRow({
  gate,
  project,
  onConsume,
}: {
  gate: PendingGate;
  project?: string;
  onConsume?: () => void;
}) {
  const waited = gate.held_since ? relTime(gate.held_since) : "";
  return (
    <Link
      href={`/goals/${gate.goal_id}#held-gates`}
      onClick={onConsume}
      className="flex items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2/50"
    >
      <ShieldAlert className="h-4 w-4 shrink-0 text-amber-400" />
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm text-ink">
          {gate.title || gate.node_key}
          <span className="ml-1.5 text-xs font-normal text-ink-3">· 等你拍板</span>
        </div>
        <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-ink-3">
          <span className="truncate">{project || "未归属项目"}</span>
          <span>·</span>
          <span className="truncate">{gate.goal_title || "任务"}</span>
          {waited ? (
            <>
              <span>·</span>
              <span className="text-amber-300/90">已等 {waited}</span>
            </>
          ) : null}
        </div>
      </div>
      <span className="shrink-0 text-[11px] text-ink-3">去拍板 →</span>
    </Link>
  );
}

function ReviewRow({ session, projects }: { session: RsiSession; projects: Map<string, string> }) {
  return (
    <Link href={`/training/${session.id}`} className="flex items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2/50">
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm text-ink">{session.goal_title}</div>
        <div className="mt-0.5 truncate text-[11px] text-ink-3">
          {projects.get(session.project_id) || "未知项目"} · {session.finding_count} 个发现 ·{" "}
          {STATUS_LABEL[session.status] ?? session.status}
        </div>
      </div>
      <ArrowRight className="h-3.5 w-3.5 shrink-0 text-ink-3" />
    </Link>
  );
}
