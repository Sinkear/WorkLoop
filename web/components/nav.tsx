"use client";

import { useEffect, useMemo, useState, useSyncExternalStore } from "react";
import Link from "next/link";
import { usePathname } from "next/navigation";
import {
  Bot,
  ChevronDown,
  Coins,
  Dumbbell,
  FolderGit2,
  Inbox,
  Menu,
  MessagesSquare,
  Plus,
  Repeat2,
  ScrollText,
  Server,
  Settings,
  Users,
  X,
} from "lucide-react";
import { useDomains, useGoals, usePendingGates } from "@/lib/queries";
import {
  attentionKeyOfGate,
  attentionKeyOfGoal,
  attentionSeenVersion,
  isAttentionGoal,
  subscribeAttentionSeen,
  unseenAttentionCount,
} from "@/lib/attention-seen";
import { useCreateDialog } from "@/components/create/create-dialog";
import { BrandLockup } from "@/components/brand";
import { cn } from "@/lib/utils";

// 一级入口只回答“我平时在哪干活”：工作台 / 项目 / 小队 / 智能体 / 运行环境 / 设置。
// 「新建」按钮本身就是 AI 工作台（/goals/new）：用一句话创建对象 + 继续对话 + 历史会话，
// 原「对话」页与「新建」页在 2026-12 合并成这一页，页内在「新建 / 对话」两档之间切换，
// 所以侧栏不再单列「AI 工作台」或「对话」——入口只有一个「新建」。
// 工作流不在全局导航里（它归小队）；技能、Hooks 收进设置页的二级导航，
// 不再占用主导航的一级入口。实践库已拆除，实践改为直接挂在项目/小队/
// 工作流页里；IM 渠道属于运行环境的接入配置；日志压到左下角。任务板
// 不出现在侧栏：它是项目、工作台和「新建」共同的落点。
type NavItem = {
  href: string;
  label: string;
  icon: typeof Repeat2;
  note?: string;
};

// Loop 工作台是一件事的三个面，不是三个功能：消息中心回答「训练跑到哪、
// 现在要我拍板什么」，训练回答「这一轮闭环产出了什么」，成本回答「这一轮
// 花了多少、上下文有没有撑满」。所以它们是同一个导航项下的分页，而不是
// 平级入口。
const LOOP_ITEMS: NavItem[] = [
  { href: "/dashboard", label: "消息中心", icon: Inbox },
  { href: "/training", label: "Loop", icon: Dumbbell },
  { href: "/costs", label: "成本", icon: Coins },
];

const MAIN_ITEMS: NavItem[] = [
  { href: "/projects", label: "项目", icon: FolderGit2 },
  { href: "/squads", label: "小队", icon: Users },
  { href: "/agents", label: "智能体", icon: Bot },
];

const SYSTEM_ITEMS: NavItem[] = [
  { href: "/chat", label: "对话", icon: MessagesSquare },
  { href: "/logs", label: "日志", icon: ScrollText },
  { href: "/settings", label: "设置", icon: Settings },
];



export function Nav() {
  const pathname = usePathname();
  const { data: domains } = useDomains();
  const { data: goals } = useGoals();
  const { data: pendingGates } = usePendingGates();
  const { openMenu } = useCreateDialog();
  // 红点语义（app 式通知）：徽标 = 「新出现且还没看过」的待办数，不是总量。
  // 与工作台「待我处理」同一口径（人工门 + 待审批 + 失败 + 明确需要你介入），
  // 但会经过已读账本（lib/attention-seen.ts）过滤：打开工作台即标记已读、
  // 红点消失；之后同一任务状态翻转 / 新人工门会生成新 key，红点再亮。
  // 人工门不改变 goal.status，只数 review 会把「流程停着等人拍板」漏掉。
  const attentionKeys = useMemo(
    () => [
      ...(pendingGates?.gates ?? []).map(attentionKeyOfGate),
      ...(goals ?? []).filter(isAttentionGoal).map(attentionKeyOfGoal),
    ],
    [pendingGates, goals]
  );
  useSyncExternalStore(subscribeAttentionSeen, attentionSeenVersion, attentionSeenVersion);
  const unseenCount = unseenAttentionCount(attentionKeys);
  // 「对话」正在回复时的呼吸点：ChatWorkbench（全局保活层）广播 busy 事件。
  const [chatBusy, setChatBusy] = useState(false);
  useEffect(() => {
    const onBusy = (e: Event) => {
      const detail = (e as CustomEvent<{ count?: number }>).detail;
      setChatBusy((detail.count ?? 0) > 0);
    };
    window.addEventListener("workloop-chat-busy", onBusy);
    return () => window.removeEventListener("workloop-chat-busy", onBusy);
  }, []);
  const onCreatePage = pathname === "/goals/new";
  const [mobileOpen, setMobileOpen] = useState(false);

  useEffect(() => {
    setMobileOpen(false);
  }, [pathname]);



  const loopActive =
    pathname === "/dashboard" || pathname === "/costs"
    || pathname === "/training" || pathname.startsWith("/training/");
  const [loopOpen, setLoopOpen] = useState(loopActive);
  useEffect(() => {
    if (loopActive) setLoopOpen(true);
  }, [loopActive]);

  const isActive = (item: NavItem) => {
    if (item.href === "/dashboard") return pathname === "/dashboard";
    // 工作流归小队：/workflows 与 /workflows/<id> 都应把小队列为当前区。
    if (item.href === "/squads") {
      return pathname === "/squads" || pathname.startsWith("/squads/")
        || pathname === "/workflows" || pathname.startsWith("/workflows/");
    }
    // 技能与 Hooks 收在设置下：进入它们时，主导航的「设置」仍应是当前区，
    // 否则用户会以为自己离开了配置中心。
    if (item.href === "/settings") {
      return pathname === "/settings" || pathname.startsWith("/settings/")
        || pathname === "/skills" || pathname.startsWith("/skills/")
        || pathname === "/hooks" || pathname.startsWith("/hooks/");
    }
    return pathname === item.href || pathname.startsWith(`${item.href}/`);
  };

  const recentProjects = (domains ?? []).slice(0, 3);
  // 「对话」就在新建页里（页内第二档），所以“正在回复”的呼吸点挂在「新建」按钮上。

  return (
    <nav className="sticky top-0 z-50 flex h-12 w-full shrink-0 items-center border-b border-line bg-surface-1/95 backdrop-blur md:h-screen md:w-60 md:flex-col md:items-stretch md:overflow-y-auto md:border-b-0 md:border-r md:p-3">
      <div className="flex w-full items-center gap-2 px-3 md:hidden">
        <Link href="/goals/new" className="flex min-w-0 items-center gap-2">
          <BrandLockup markClassName="h-6 w-6" wordmarkClassName="text-[14px]" />
        </Link>
        <div className="ml-auto flex items-center gap-1">
          <button
            type="button"
            onClick={openMenu}
            aria-current={onCreatePage ? "page" : undefined}
            className={cn(
              "inline-flex items-center gap-1 rounded-md border px-2.5 py-1.5 text-xs font-medium",
              onCreatePage
                ? "border-accent/40 bg-accent/15 text-accent"
                : "border-line bg-surface-2/50 text-ink-2 hover:text-ink",
            )}
          >
            <Plus className="h-3.5 w-3.5" /> 新建
            {chatBusy && (
              <span title="对话正在回复" className="h-1.5 w-1.5 rounded-full bg-accent animate-pulse" />
            )}
          </button>
          <button
            type="button"
            onClick={() => setMobileOpen((open) => !open)}
            aria-expanded={mobileOpen}
            aria-label={mobileOpen ? "关闭导航" : "打开导航"}
            className="inline-flex h-8 w-8 items-center justify-center rounded-md text-ink-2 hover:bg-surface-2"
          >
            {mobileOpen ? <X className="h-4 w-4" /> : <Menu className="h-4 w-4" />}
          </button>
        </div>
      </div>

      {mobileOpen && (
        <div className="absolute inset-x-0 top-full z-50 max-h-[calc(100vh-3rem)] overflow-y-auto border-b border-line bg-surface-1 p-3 shadow-2xl md:hidden">
          <MobileGroup
            title="Loop 工作台"
            items={[
              { href: "/dashboard", label: "消息中心", badge: unseenCount },
              { href: "/training", label: "Loop" },
              { href: "/costs", label: "成本" },
            ]}
            onNavigate={() => setMobileOpen(false)}
          />
          <MobileGroup
            title="常用"
            items={[
              { href: "/projects", label: "项目" },
              { href: "/squads", label: "小队" },
              { href: "/agents", label: "智能体" },
            ]}
            onNavigate={() => setMobileOpen(false)}
          />
          <MobileGroup
            title="运行与迭代"
            items={[
              { href: "/infra", label: "运行环境" },
              { href: "/im", label: "IM 渠道" },
              { href: "/schedules", label: "定时任务" },
            ]}
            onNavigate={() => setMobileOpen(false)}
          />
          <MobileGroup
            title="其他"
            items={SYSTEM_ITEMS.map((item) => ({
              href: item.href,
              label: item.label,
            }))}
            onNavigate={() => setMobileOpen(false)}
          />
        </div>
      )}

      <div className="hidden min-h-0 flex-1 flex-col md:flex">
      <div className="mb-4">
        <Link
          href="/goals/new"
          title="回到新建"
          className="flex items-center gap-2 rounded-md px-3 pb-3 pt-2 transition-colors hover:bg-surface-2/60 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent"
        >
          <BrandLockup markClassName="h-7 w-7" wordmarkClassName="text-[15px]" />
        </Link>

        <button
          type="button"
          onClick={openMenu}
          aria-current={onCreatePage ? "page" : undefined}
          className={cn(
            "flex w-full items-center justify-between rounded-md border px-3 py-2 text-sm font-medium transition-colors",
            onCreatePage
              ? "border-accent/40 bg-accent/15 text-accent"
              : "border-line bg-surface-2/50 text-ink-2 hover:border-line hover:bg-surface-2 hover:text-ink",
          )}
        >
          <span className="flex items-center gap-2">
            <Plus className="h-4 w-4" />
            新建
            {chatBusy && (
              <span title="对话正在回复" className="h-1.5 w-1.5 rounded-full bg-accent animate-pulse" />
            )}
          </span>
        </button>
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="flex flex-col gap-0.5">
          <LoopNav
            items={LOOP_ITEMS}
            pathname={pathname}
            active={loopActive}
            open={loopOpen}
            onToggle={() => setLoopOpen((v) => !v)}
            badge={unseenCount}
          />
          {MAIN_ITEMS.map((item) => (
            <div key={item.href}>
              <NavLink
                item={item}
                active={isActive(item)}
                badge={item.href === "/" ? unseenCount : undefined}
              />
              {item.href === "/projects" && recentProjects.length > 0 && (
                <div className="mb-1 ml-3 mt-0.5 flex flex-col gap-0.5 border-l border-line/70 pl-2">
                  {recentProjects.map((project) => (
                    <Link
                      key={project.id}
                      href={`/projects/${project.id}`}
                      className={cn(
                        "truncate rounded px-2 py-0.5 text-[11px] transition-colors",
                        pathname === `/projects/${project.id}`
                          ? "bg-surface-2 text-ink"
                          : "text-ink-3 hover:bg-surface-2/60 hover:text-ink-2"
                      )}
                      title={project.name}
                    >
                      {project.name}
                    </Link>
                  ))}
                </div>
              )}
            </div>
          ))}
        </div>

        <div className="flex flex-col gap-0.5 border-t border-line/70 pt-2">
          <NavLink item={{ href: "/infra", label: "运行环境", icon: Server }} active={pathname.startsWith("/infra")} />
          <NavLink item={{ href: "/im", label: "IM 渠道", icon: MessagesSquare }} active={isActive({ href: "/im", label: "IM 渠道", icon: MessagesSquare })} />
        </div>
      </div>

      <div className="mt-2 shrink-0 border-t border-line px-1 pt-2">
        <div className="grid grid-cols-3 gap-1">
          {SYSTEM_ITEMS.map((item) => {
            const active = isActive(item);
            const Icon = item.icon;
            return (
              <Link
                key={item.href}
                href={item.href}
                title={item.label}
                className={cn(
                  "relative flex flex-col items-center gap-1 rounded-md py-2 text-[11px] transition-colors duration-150",
                  active ? "bg-surface-3 text-ink" : "text-ink-3 hover:bg-surface-2 hover:text-ink-2"
                )}
              >
                <Icon className={cn("h-4 w-4", active && "text-accent")} />
                {item.label}
              </Link>
            );
          })}
        </div>
      </div>
      </div>
    </nav>
  );
}

// LoopNav is the dropdown-shaped entry: the row itself goes to 消息中心 (the
// default tab), the chevron expands the three tabs. It auto-opens whenever
// the current route is inside the loop, so the active tab is always visible.
function LoopNav({
  items,
  pathname,
  active,
  open,
  onToggle,
  badge,
}: {
  items: NavItem[];
  pathname: string;
  active: boolean;
  open: boolean;
  onToggle: () => void;
  badge: number;
}) {
  const Icon = Repeat2;
  return (
    <div>
      <div
        className={cn(
          "group flex items-center rounded-lg transition-colors duration-150",
          active ? "bg-accent/10 text-ink" : "text-ink-2 hover:bg-surface-2 hover:text-ink",
        )}
      >
        <Link
          href="/dashboard"
          className="flex min-w-0 flex-1 items-center gap-2.5 py-1.5 pl-3"
          title="Loop 工作台 · 消息中心"
        >
          <Icon className={cn("h-4 w-4 shrink-0", active ? "text-accent" : "text-ink-3 group-hover:text-ink-2")} />
          <span className="min-w-0 flex-1 truncate text-sm">Loop 工作台</span>
          {badge && !open ? <span className="h-2 w-2 shrink-0 rounded-full bg-red-500" /> : null}
        </Link>
        <button
          type="button"
          onClick={onToggle}
          aria-expanded={open}
          aria-label={open ? "收起 Loop 工作台分页" : "展开 Loop 工作台分页"}
          className="mr-1 inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md text-ink-3 hover:bg-surface-3 hover:text-ink"
        >
          <ChevronDown className={cn("h-3.5 w-3.5 transition-transform", open && "rotate-180")} />
        </button>
      </div>
      {open && (
        <div className="mb-1 ml-5 mt-0.5 flex flex-col gap-0.5 border-l border-line/70 pl-2">
          {items.map((item) => {
            const TabIcon = item.icon;
            const tabActive = item.href === "/dashboard"
              ? pathname === "/dashboard"
              : pathname === item.href || pathname.startsWith(`${item.href}/`);
            return (
              <Link
                key={item.href}
                href={item.href}
                className={cn(
                  "flex items-center gap-2 rounded-md px-2 py-1.5 text-[13px] transition-colors",
                  tabActive ? "bg-surface-2 font-medium text-ink" : "text-ink-2 hover:bg-surface-2/60 hover:text-ink",
                )}
              >
                <TabIcon className={cn("h-3.5 w-3.5 shrink-0", tabActive ? "text-accent" : "text-ink-3")} />
                <span className="min-w-0 flex-1 truncate">{item.label}</span>
                {item.href === "/dashboard" && badge ? <AttentionBadge n={badge} /> : null}
              </Link>
            );
          })}
        </div>
      )}
    </div>
  );
}

function MobileGroup({
  title,
  items,
  onNavigate,
}: {
  title: string;
  items: { href: string; label: string; badge?: number }[];
  onNavigate: () => void;
}) {
  return (
    <div className="mb-3">
      <div className="px-1 pb-1 text-[11px] font-medium text-ink-3">{title}</div>
      <div className="grid grid-cols-2 gap-1">
        {items.map((item) => (
          <Link
            key={item.href}
            href={item.href}
            onClick={onNavigate}
            className="flex items-center justify-between gap-2 rounded-md px-3 py-2 text-sm text-ink-2 transition-colors hover:bg-surface-2 hover:text-ink"
          >
            <span className="flex items-center gap-1.5">{item.label}</span>
            {item.badge ? <AttentionBadge n={item.badge} /> : null}
          </Link>
        ))}
      </div>
    </div>
  );
}

function NavLink({
  item,
  active,
  badge,
}: {
  item: NavItem;
  active: boolean;
  badge?: number;
}) {
  const Icon = item.icon;
  return (
    <Link
      href={item.href}
      className={cn(
        "group relative flex items-center gap-2.5 rounded-lg px-3 py-1.5 text-sm transition-colors duration-150",
        active ? "bg-accent/10 font-medium text-ink" : "text-ink-2 hover:bg-surface-2 hover:text-ink"
      )}
    >
      <Icon className={cn("h-4 w-4 shrink-0", active ? "text-accent" : "text-ink-3 group-hover:text-ink-2")} />
      <span className="min-w-0 flex-1 truncate">{item.label}</span>
      {badge ? <AttentionBadge n={badge} /> : null}
      {item.note && <span className="shrink-0 rounded border border-line px-1 text-[10px] text-ink-3">{item.note}</span>}
    </Link>
  );
}

// 「待我处理」提醒点：桌面侧栏与移动菜单共用同一颗。
// 只报「有新的没看过」这件事，不报数字——数字在工作台页内看；
// 已读账本见 lib/attention-seen.ts，点开工作台即清零。
// 8px 红点 + 一圈 15% 透明度的柔光环：小而边缘清晰，在深色侧栏里
// 不糊成一团，也不跟文字抢视觉重量。
function AttentionBadge({ n }: { n: number }) {
  return (
    <span
      title={`${n} 项新的待你处理 —— 点开工作台即清除红点，处理进度在「待我处理」清单里`}
      className="h-2 w-2 shrink-0 rounded-full bg-red-500 shadow-[0_0_0_3px_rgba(239,68,68,0.15)]"
    />
  );
}
