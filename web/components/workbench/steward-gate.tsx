"use client";

// 对话的前置门：管家不在线就别让用户对着输入框说话。
//
// 视觉参考 LoopForge 的欢迎 / 空状态：居中单列、一行小字眉标、一句主标题、
// 一段 13px 说明，然后是把"缺什么"摊开的三行清单（编号 + 标题 + 现状），
// 最后才是动作按钮——不让一块琥珀色告警卡把整页压住。
//
// 三种状态（2026-12 用户要求「对话前先检测管家是否在线，不在线先给引导」）：
// 1. 没有管家 → 说明 + 「立即创建管家」（StewardSetup 封装了真实原因）。
// 2. 有管家但运行时没激活 → 三行清单指出是哪一环没接上，引导去 /infra。
// 3. 就绪 → 不渲染本组件。

import Link from "next/link";
import { ArrowRight, Check, CircleDashed, PlugZap } from "lucide-react";
import { ConnectCommand } from "@/components/workbench/connect-command";
import { StewardSetup } from "@/components/steward-setup";
import { useAgents, useMachines, useRuntimes } from "@/lib/queries";
import type { Agent, Machine, Runtime } from "@/lib/types";
import { isSteward } from "@/lib/builtin-roles";
import { cn } from "@/lib/utils";

export type StewardState = {
  loading: boolean;
  steward: Agent | undefined;
  runtime: Runtime | undefined;
  machine: Machine | undefined;
  /** 至少有一台机器在线（与管家是否已绑运行时无关）。 */
  anyMachineOnline: boolean;
  /** 机器列表是否已经加载；未加载时不要断言「没有机器」。 */
  machinesKnown: boolean;
  /** 管家存在且它绑定的运行时 active、机器在线（或运行时无机器）。 */
  ready: boolean;
};

export function useStewardState(): StewardState {
  const { data: agents, isLoading } = useAgents();
  const { data: runtimes } = useRuntimes();
  const { data: machines } = useMachines();
  const steward = (agents ?? []).find(isSteward);
  const runtime = steward?.runtime_id
    ? (runtimes ?? []).find((r) => r.id === steward.runtime_id)
    : undefined;
  const machine = runtime ? (machines ?? []).find((m) => m.id === runtime.machine_id) : undefined;
  // 与 claim 门一致：runtime active，且（无机器 或 机器 connected）。
  const machineOk = runtime !== undefined && (runtime.machine_id === "" || machine?.status === "connected");
  const machinesKnown = machines !== undefined;
  const anyMachineOnline = (machines ?? []).some((m) => m.status === "connected");
  return {
    loading:
      Boolean(isLoading) ||
      (steward !== undefined && !runtimes),
    steward,
    runtime,
    machine,
    anyMachineOnline,
    machinesKnown,
    ready: Boolean(steward) && runtime?.status === "active" && machineOk,
  };
}

// 缺口原因与下一步提示。机器在线但管家没绑运行时，和「无在线机器」是两条
// 不同的引导路径——不能都让用户去重跑 connect。
function stewardGap(st: StewardState): { reason: string; hint: string } {
  if (!st.machinesKnown) {
    return { reason: "正在读取机器状态", hint: "机器与运行时的状态还在加载，稍候会自动刷新。" };
  }
  if (!st.steward) {
    return {
      reason: "还没有管家",
      hint: st.anyMachineOnline
        ? "机器已在线，但管家还没创建；重启 daemon 会自动创建，也可以现在立即创建。"
        : "现在发出去也跑不起来。先在目标机器上运行下面的连接命令，机器注册后管家会自动创建。",
    };
  }
  if (st.steward.runtime_id === "") {
    return {
      reason: "管家尚未配置运行时",
      hint: st.anyMachineOnline
        ? "机器已在线；去智能体页给管家绑定一个运行时即可，配置前不会派发任务。"
        : "现在发出去也跑不起来。先连接一台机器，再回来给管家绑定运行时。",
    };
  }
  if (!st.runtime) {
    return {
      reason: "管家绑定的运行时不存在",
      hint: "去智能体页给管家换一个可用的运行时。",
    };
  }
  if (st.runtime.status !== "active") {
    return {
      reason: `${st.runtime.name} 未激活`,
      hint: "去运行环境激活它，或给管家换一个可用的运行时。",
    };
  }
  return {
    reason: `${st.runtime.name} 所在机器离线`,
    hint: "重新连接那台机器，或在智能体页给管家换一个在线机器上的运行时。",
  };
}

function machineRowDetail(st: StewardState): string {
  if (!st.machinesKnown) return "正在读取机器状态…";
  if (st.machine?.status === "connected") return `${st.machine.name} · 已连接`;
  if (st.machine) return `${st.machine.name} · 未连接；换一个在线机器或重新连接`;
  if (st.anyMachineOnline) return "已有在线机器；管家还没绑定到某台运行时。";
  return "还没有在线机器：在目标机器上运行 workloop connect 后会出现在运行环境里。";
}

function runtimeRowDetail(st: StewardState): string {
  if (!st.steward) return "管家还没创建；创建后再选运行时。";
  if (st.steward.runtime_id === "") {
    if (!st.machinesKnown) return "正在读取机器状态…";
    return st.anyMachineOnline
      ? "机器已在线，去智能体页给管家选一个运行时（可稍后配置，配置前不会派发任务）。"
      : "先连接一台机器，再去智能体页给管家选运行时。";
  }
  if (!st.runtime) return "管家绑定的运行时已不存在；去智能体页换一个可用的运行时。";
  return st.runtime.status === "active"
    ? `${st.runtime.name} · active`
    : `${st.runtime.name} · inactive，在运行环境里激活或换一个运行时`;
}

function stewardRowDetail(st: StewardState): string {
  if (!st.steward) return "还没有内置管家；下面可以立刻创建。";
  return st.steward.runtime_id === ""
    ? `${st.steward.name} · 已创建（待配置运行时）`
    : `${st.steward.name} · 已配置`;
}

function noticeActionLabel(st: StewardState): string {
  if (!st.anyMachineOnline) return "去运行环境";
  return st.steward ? "去智能体页绑定运行时" : "去智能体页创建管家";
}

function Row({
  index,
  title,
  detail,
  ok,
}: {
  index: number;
  title: string;
  detail: string;
  ok: boolean;
}) {
  return (
    <div className="flex items-start gap-3 border-t border-line/70 px-4 py-3 first:border-t-0">
      <span
        className={cn(
          "mt-0.5 flex h-5 w-5 shrink-0 items-center justify-center rounded-md border text-[10px] font-medium tabular-nums",
          ok ? "border-ok/30 bg-ok/5 text-ok" : "border-line text-ink-3",
        )}
      >
        {ok ? <Check className="h-3 w-3" /> : String(index).padStart(2, "0")}
      </span>
      <div className="min-w-0 flex-1">
        <p className="text-[12.5px] font-medium text-ink">{title}</p>
        <p className="mt-0.5 text-[11.5px] leading-relaxed text-ink-3">{detail}</p>
      </div>
      <span
        className={cn(
          "mt-0.5 shrink-0 rounded-full px-2 py-0.5 text-[10.5px]",
          ok ? "bg-ok/10 text-ok" : "bg-surface-2 text-ink-3",
        )}
      >
        {ok ? "就绪" : "待办"}
      </span>
    </div>
  );
}

/** 输入卡下方的接入提示卡：要显眼（图标 + 标题 + 原因 + 两个动作），但不挡输入。 */
export function StewardInlineNotice() {
  const st = useStewardState();
  if (st.ready || st.loading) return null;
  const { reason, hint } = stewardGap(st);
  return (
    <div className="rounded-xl border border-amber-500/25 bg-amber-500/[0.06] p-3.5 shadow-xs">
      <div className="flex items-start gap-3">
        <span className="mt-0.5 flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-amber-500/12 text-amber-600 dark:text-amber-300">
          <PlugZap className="h-4 w-4" />
        </span>
        <div className="min-w-0 flex-1">
          <p className="text-[13px] font-semibold text-ink">管家还没上线</p>
          <p className="mt-0.5 text-[11.5px] leading-relaxed text-ink-2">
            {reason} · {hint}
          </p>
          <div className="mt-2 flex flex-wrap items-center gap-2">
            <Link
              href={st.anyMachineOnline ? "/agents" : "/infra"}
              className="inline-flex h-7 items-center gap-1 rounded-md bg-ink px-2.5 text-[11.5px] font-medium text-surface-0 transition-opacity hover:opacity-90"
            >
              {noticeActionLabel(st)}
              <ArrowRight className="h-3 w-3" />
            </Link>
            {!st.steward ? (
              <Link href="/agents" className="text-[11.5px] text-ink-3 hover:text-ink">
                还没有管家？去智能体页
              </Link>
            ) : null}
          </div>
        </div>
      </div>
      {st.machinesKnown && !st.anyMachineOnline ? <ConnectCommand className="mt-2.5" /> : null}
    </div>
  );
}

export function StewardGate({ className }: { className?: string }) {
  const st = useStewardState();

  if (st.ready) return null;

  const runtimeOk = st.runtime?.status === "active";

  return (
    <div className={cn("flex min-h-0 flex-1 items-center justify-center overflow-y-auto px-5 py-10", className)}>
      <div className="w-full max-w-[560px]">
        <p className="text-[11px] font-medium uppercase tracking-[0.14em] text-ink-3">执行端</p>
        <h2 className="mt-2 text-[22px] font-semibold leading-[1.5] tracking-[-0.01em] text-ink">
          {st.steward ? "管家还没上线" : "还没有管家"}
        </h2>
        <p className="mt-2 max-w-[46ch] text-[13px] leading-[1.8] text-ink-2">
          对话由管家在机器上执行。把下面三环接上，回到这里就能直接说话——不用重新建对话。
        </p>

        <div className="mt-6 overflow-hidden rounded-xl border border-line bg-surface-1 shadow-xs">
          <Row
            index={1}
            title="机器在线"
            detail={machineRowDetail(st)}
            ok={st.machinesKnown && st.anyMachineOnline}
          />
          <Row
            index={2}
            title="运行时已激活"
            detail={runtimeRowDetail(st)}
            ok={Boolean(runtimeOk)}
          />
          <Row
            index={3}
            title="管家已创建"
            detail={stewardRowDetail(st)}
            ok={Boolean(st.steward)}
          />
        </div>

        {!st.steward && <StewardSetup className="mt-3" />}

        <div className="mt-5 flex flex-wrap items-center gap-2">
          <Link
            href="/infra"
            className="inline-flex h-9 items-center gap-1.5 rounded-lg bg-ink px-3.5 text-[13px] font-medium text-surface-0 transition-opacity hover:opacity-90"
          >
            去运行环境配置
            <ArrowRight className="h-3.5 w-3.5" />
          </Link>
          <Link
            href="/agents"
            className="inline-flex h-9 items-center rounded-lg border border-line bg-surface-1 px-3 text-[13px] text-ink-2 transition-colors hover:border-line-strong hover:text-ink"
          >
            去智能体页
          </Link>
          <span className="inline-flex items-center gap-1 text-[11px] text-ink-3">
            <CircleDashed className="h-3 w-3" />
            配好回到这里，对话自动接上
          </span>
        </div>

        {!st.machinesKnown ? null : st.anyMachineOnline ? (
          <p className="mt-6 text-[11px] text-ink-3">
            机器已在线。下一步：
            {st.steward ? "去智能体页给管家绑定运行时。" : "去智能体页创建管家并绑定运行时。"}
          </p>
        ) : (
          <>
            <p className="mt-6 text-[11px] text-ink-3">或者，在目标机器上跑这一行（自动装 CLI + 注册 + 常驻）：</p>
            <ConnectCommand className="mt-1.5" />
          </>
        )}
      </div>
    </div>
  );
}