"use client";

// AI 工作台首页（LoopForge /collaboration 的首页版式）。
//
// 版面从上到下：品牌晕 → 目标句 → 输入卡片 → 起步卡片。
// 2026-12 起「推荐创建顺序」不再单列一段，而是把序号 01–06 直接标在起步卡片上；
// 「会被建成什么样 / 不会写」「层级与归属」这三块删掉——首屏只留"说一句 → 发出去"。
// 全部居中、单列、最大 900px——首页只承担一件事：把一个想法送进输入框。
//
// 为什么不用 PageBody/PageHeader：首页不是"一页列表"，标题不该和列表页同款。
// 这里自己控制版面节奏（间距更大、没有表头），其余页面继续用 PageBody。

import { type RefObject, type ReactNode } from "react";
import Link from "next/link";
import { ArrowRight, ArrowUp, Check, CornerDownLeft, Loader2, Sparkles } from "lucide-react";
import { BrandMark, BrandWordmark } from "@/components/brand";
import { KIND_META, GUIDED_ORDER, KIND_ORDER, KIND_TONE, type CreateStep } from "@/components/create/create-kinds";
import { CREATE_TEMPLATES } from "@/lib/task-template";
import { cn } from "@/lib/utils";
import type { CreateKind } from "@/lib/task-template";

// ── 品牌区 ────────────────────────────────────────────────────────

export function WorkbenchHero({
  title,
  subtitle = "把想法，变成下一步。",
  desc = "说清楚要建什么，管家补齐字段、用 CLI 落地；也可以直接在对话里叫上智能体。",
  aside,
}: {
  title?: string;
  subtitle?: string;
  desc?: string;
  aside?: ReactNode;
}) {
  return (
    <div className="flex flex-col items-center text-center">
      <BrandMark className="mb-5 h-12 w-12 drop-shadow-sm" />
      {title ? (
        <h1 className="hero-sheen text-[34px] font-semibold leading-tight tracking-[-0.02em] sm:text-[38px]">
          {title}
        </h1>
      ) : (
        <h1 className="text-[34px] leading-tight sm:text-[38px]">
          <BrandWordmark display />
        </h1>
      )}
      <p className="mt-3 text-[15px] text-ink-2">{subtitle}</p>
      <p className="mt-1.5 max-w-[520px] text-[12px] leading-relaxed text-ink-3">{desc}</p>
      {aside}
    </div>
  );
}

// ── 输入卡片 ──────────────────────────────────────────────────────

export function CreateComposer({
  kind,
  onKindChange,
  text,
  onTextChange,
  onSubmit,
  onManual,
  textareaRef,
  busy,
  autoFocus,
  onCompleteTemplate,
  showKinds = true,
}: {
  kind: CreateKind;
  onKindChange: (k: CreateKind) => void;
  text: string;
  onTextChange: (v: string) => void;
  onSubmit: () => void;
  onManual?: () => void;
  textareaRef?: RefObject<HTMLTextAreaElement | null>;
  busy?: boolean;
  autoFocus?: boolean;
  /** Tab 补模板：把该类型的一句骨架补进输入框（已在输入框里就不动）。 */
  onCompleteTemplate?: () => void;
  /** 类型条：整页新建时给（可以在六类之间跳），功能页弹窗里只建这一种就不给。 */
  showKinds?: boolean;
}) {
  const meta = KIND_META[kind];
  const canSend = text.trim().length > 0 && !busy;

  return (
    <div className="composer-card w-full">
      {/* 类型条：和起步卡片同一组语义，但输入时不用离开键盘。 */}
      <div className={cn("flex flex-wrap items-center gap-1 px-3 pt-2.5", !showKinds && "hidden")}>
        {KIND_ORDER.map((k) => {
          const m = KIND_META[k];
          const active = k === kind;
          return (
            <button
              key={k}
              type="button"
              onClick={() => onKindChange(k)}
              aria-pressed={active}
              className={cn(
                "inline-flex items-center gap-1.5 rounded-lg px-2.5 py-1 text-[12px] font-medium transition-colors duration-150",
                active
                  ? "bg-accent/12 text-accent"
                  : "text-ink-3 hover:bg-surface-2 hover:text-ink-2",
              )}
            >
              {m.icon}
              {m.label}
            </button>
          );
        })}
        <span className="ml-auto hidden max-w-[46%] truncate text-[11px] text-ink-3 sm:block">
          {meta.hint}
        </span>
      </div>

      <textarea
        ref={textareaRef}
        autoFocus={autoFocus}
        value={text}
        onChange={(e) => onTextChange(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
            e.preventDefault();
            if (canSend) onSubmit();
            return;
          }
          // Tab 补骨架：Shift+Tab 留给"往回跳焦点"，其余 Tab 不离开输入框。
          if (e.key === "Tab" && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey) {
            if (!onCompleteTemplate) return;
            e.preventDefault();
            onCompleteTemplate();
          }
        }}
        rows={3}
        placeholder={onCompleteTemplate ? CREATE_TEMPLATES[kind] : meta.placeholder}
        className="block max-h-[220px] min-h-[94px] w-full resize-none border-0 bg-transparent px-4 py-3 text-[14px] leading-relaxed text-ink outline-none placeholder:text-ink-3"
      />

      <div className="flex flex-wrap items-center gap-2 px-3 pb-2.5 pt-0.5">
        {onManual && (
          <button
            type="button"
            onClick={onManual}
            className="rounded-md px-2 py-1 text-[11px] text-ink-3 transition-colors hover:bg-surface-2 hover:text-ink"
          >
            手动填写
          </button>
        )}
        <span className="ml-auto flex items-center gap-2">
          {onCompleteTemplate && (
            <span className="hidden items-center gap-1 text-[11px] text-ink-3 sm:flex">
              <kbd className="rounded border border-line bg-surface-2 px-1 text-[10px] leading-[15px] text-ink-2">
                Tab
              </kbd>
              补模板
            </span>
          )}
          <span className="hidden items-center gap-1 text-[11px] text-ink-3 sm:flex">
            <CornerDownLeft className="h-3 w-3" />⌘/Ctrl + Enter
          </span>
          <button
            type="button"
            onClick={onSubmit}
            disabled={!canSend}
            className={cn(
              "inline-flex h-9 items-center gap-1.5 rounded-lg px-3.5 text-[13px] font-medium transition-colors duration-150",
              canSend
                ? "bg-ink text-surface-0 hover:bg-ink/90"
                : "cursor-not-allowed bg-surface-2 text-ink-3",
            )}
          >
            {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Sparkles className="h-4 w-4" />}
            交给管家
            <ArrowUp className="h-3.5 w-3.5" />
          </button>
        </span>
      </div>
    </div>
  );
}

// ── 起步卡片 ──────────────────────────────────────────────────────

export function StarterGrid({ steps = [], currentKind }: {
  /** 创建进度：用来在卡片上标 01–06 的顺序，并给已建好的打勾。 */
  steps?: CreateStep[];
  /** 当前正在创建的类型：高亮“下一步”，其余步骤保持可见但不抢注意力。 */
  currentKind?: CreateKind;
}) {
  // 顺序以引导顺序为准（项目 → 智能体 → 小队 → 工作流 → 任务），
  // 步骤表里没有的类型（运行环境、定时任务）排在最后；编号重新连续排。
  const seq: CreateKind[] = [];
  const doneOf = new Map<CreateKind, boolean>();
  for (const k of GUIDED_ORDER) {
    const step = steps.find((s) => s.kind === k);
    if (!step) continue;
    seq.push(k);
    doneOf.set(k, step.done);
  }
  for (const step of steps) {
    if (!step.kind || seq.includes(step.kind)) continue;
    seq.push(step.kind);
    doneOf.set(step.kind, step.done);
  }
  for (const k of KIND_ORDER) if (!seq.includes(k)) seq.push(k);

  return (
    <div className="grid w-full grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
      {seq.map((k, i) => {
        const m = KIND_META[k];
        const tone = KIND_TONE[m.tone];
        const done = doneOf.get(k) ?? false;
        const current = !done && k === currentKind;
        // 卡片是「去对应功能页」的快捷入口（2026-12 用户要求）：点卡片不再往
        // 输入框里填文案，直接落到那个列表页，想建就在那里弹 AI 对话框。
        const href = steps.find((s) => s.kind === k)?.href ?? m.backHref;
        return (
          <Link
            key={k}
            href={href}
            className={cn(
              "starter-card group relative flex flex-col items-start rounded-xl border bg-surface-1 p-3.5 text-left",
              current
                ? "border-accent/50 ring-1 ring-accent/25"
                : "border-line",
              tone.ring,
            )}
          >
            <span
              title={done ? `${m.label}已有 ${steps.find((s) => s.kind === k)?.count ?? ""} 个` : `第 ${i + 1} 步`}
              className={cn(
                "absolute right-2.5 top-2.5 flex h-5 min-w-5 items-center justify-center gap-0.5 rounded-md border px-1 text-[10px] font-medium tabular-nums",
                done
                  ? "border-ok/30 bg-ok/5 text-ok"
                  : current
                    ? "border-accent/40 bg-accent/10 text-accent"
                    : "border-line text-ink-3 group-hover:border-line-strong group-hover:text-ink-2",
              )}
            >
              {String(i + 1).padStart(2, "0")}
              {done && <Check className="h-2.5 w-2.5" />}
            </span>
            {current && (
              <span className="absolute left-3 top-3 rounded bg-accent/12 px-1.5 py-0.5 text-[9px] font-medium text-accent">
                下一步
              </span>
            )}
            <span className={cn("mb-2.5 flex h-8 w-8 items-center justify-center rounded-lg", tone.tile, current && "mt-4")}>
              {m.icon}
            </span>
            <span className="text-[13px] font-semibold text-ink">{m.label}</span>
            <span className="mt-1 line-clamp-2 min-h-[30px] text-[11px] leading-relaxed text-ink-3">
              {m.desc}
            </span>
            <span className="mt-2 flex items-center gap-1 text-[11px] font-medium text-ink-3 group-hover:text-accent">
              去{m.backLabel}页建
              <ArrowRight className="starter-arrow h-3 w-3" />
            </span>
          </Link>
        );
      })}
    </div>
  );
}

// ── 组合 ──────────────────────────────────────────────────────────

export function WorkbenchCreateScreen({
  steps,
  kind,
  onKindChange,
  text,
  onTextChange,
  onSubmit,
  onManual,
  textareaRef,
  busy,
  onCompleteTemplate,
  notice,
  toolbar,
}: {
  steps: CreateStep[];
  kind: CreateKind;
  onKindChange: (k: CreateKind) => void;
  text: string;
  onTextChange: (v: string) => void;
  onSubmit: () => void;
  onManual?: () => void;
  textareaRef?: RefObject<HTMLTextAreaElement | null>;
  busy?: boolean;
  /** Tab 补模板。 */
  onCompleteTemplate?: () => void;
  /** 输入卡片下的补充提示（如管家未就绪的 StewardSetup）。 */
  notice?: ReactNode;
  /** 画布顶部右侧的工具栏（如 新建/对话 切换器）。 */
  toolbar?: ReactNode;
}) {
  const nextStep = steps.find((s) => !s.done) ?? steps.find((s) => s.kind) ?? null;
  const allReady = steps.length > 0 && steps.every((s) => s.done);
  const nextHref = allReady
    ? steps.find((s) => s.kind === "goal")?.href ?? "/goals"
    : nextStep?.href ?? "/goals";

  return (
    <div className="workbench-canvas min-h-full">
      <div className="mx-auto w-full max-w-[900px] px-6 pb-20 pt-10 sm:pt-14">
        {toolbar ? <div className="mb-5 flex items-center justify-end">{toolbar}</div> : null}
        <WorkbenchHero />

        <div className="mt-8">
          <CreateComposer
            kind={kind}
            onKindChange={onKindChange}
            text={text}
            onTextChange={onTextChange}
            onSubmit={onSubmit}
            onManual={onManual}
            textareaRef={textareaRef}
            busy={busy}
            onCompleteTemplate={onCompleteTemplate}
            autoFocus
          />
          <p className="mt-2 text-center text-[11px] text-ink-3">
            管家会补齐字段并用 workloop CLI 落地；想边聊边改，发出去之后继续追问就行。
          </p>
          {notice ? <div className="mt-3">{notice}</div> : null}
        </div>

        {/* 推荐顺序已经标在卡片上（01–06）；这里只给一个清楚的段落头，
            让「接下来该建什么」在页面里立得住（2026-12 用户反馈引导太弱）。 */}
        <div className="mt-10">
          <div className="mb-3 flex flex-wrap items-end justify-between gap-x-3 gap-y-1">
            <div>
              <h2 className="text-[15px] font-semibold tracking-[-0.01em] text-ink">按顺序创建</h2>
              <p className="mt-0.5 text-[11.5px] leading-relaxed text-ink-3">
                项目 → 智能体 → 小队 → 工作流 → 任务；已就绪的会变绿并打勾。
              </p>
            </div>
            <span className="rounded-full border border-line bg-surface-1 px-2 py-0.5 text-[11px] tabular-nums text-ink-3">
              {steps.filter((x) => x.done).length} / {steps.length} 就绪
            </span>
          </div>
          <div className="mb-3 flex flex-wrap items-center gap-3 rounded-xl border border-accent/30 bg-accent/[0.06] px-3.5 py-3">
            <div className="min-w-0 flex-1">
              <p className="text-[11px] font-mono uppercase tracking-[0.08em] text-accent">
                {allReady ? "全部就绪" : "下一步"}
              </p>
              <p className="mt-0.5 text-[13px] font-medium text-ink">
                {allReady
                  ? "项目、智能体、小队、工作流和运行环境都齐了——现在去建一条任务。"
                  : nextStep
                    ? `${nextStep.label}：${nextStep.desc}`
                    : "接着往下建。"}
              </p>
            </div>
            {nextStep && (
              <Link
                href={nextHref}
                className="shrink-0 rounded-lg bg-accent px-3 py-1.5 text-[12px] font-medium text-accent-ink transition-colors hover:bg-accent-dim"
              >
                {allReady ? "去建任务" : nextStep?.kind ? `去创建${nextStep.label}` : `去配置${nextStep?.label ?? "运行环境"}`}
              </Link>
            )}
          </div>
          <StarterGrid steps={steps} currentKind={nextStep?.kind} />
        </div>
      </div>
    </div>
  );
}
