"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { Settings2, Sparkles, Webhook } from "lucide-react";
import { PageBody } from "@/components/ui";
import { cn } from "@/lib/utils";

// 设置是配置中心：外观、平台能力（技能）与 Hooks 都收在同一套二级导航里，
// 不再占用主导航的一级入口。版式参考 LoopForge 的设置侧栏：桌面在左，
// 窄屏压成横向标签，内容始终占满剩余宽度。
const SETTINGS_ITEMS = [
  {
    href: "/settings",
    label: "外观与本机",
    desc: "主题、本机缓存",
    icon: Settings2,
  },
  {
    href: "/skills",
    label: "技能",
    desc: "平台技能库与远端同步",
    icon: Sparkles,
  },
  {
    href: "/hooks",
    label: "Hooks",
    desc: "事件脚本与运行记录",
    icon: Webhook,
  },
] as const;

export function SettingsShell({ children }: { children: React.ReactNode }) {
  const pathname = usePathname();

  return (
    <PageBody>
      <div className="grid gap-5 lg:grid-cols-[220px_minmax(0,1fr)] lg:items-start">
        <aside className="min-w-0">
          <div className="rounded-xl border border-line bg-surface-1 p-2 shadow-xs lg:sticky lg:top-6">
            <div className="hidden px-2.5 pb-2 pt-1.5 lg:block">
              <p className="font-mono text-[10px] uppercase tracking-[0.12em] text-ink-3">
                设置
              </p>
              <p className="mt-1 text-[11px] leading-relaxed text-ink-3">
                外观、平台能力与事件脚本。
              </p>
            </div>
            <div className="flex gap-1 overflow-x-auto lg:flex-col lg:overflow-visible">
              {SETTINGS_ITEMS.map((item) => {
                const Icon = item.icon;
                const active = pathname === item.href || pathname.startsWith(`${item.href}/`);
                return (
                  <Link
                    key={item.href}
                    href={item.href}
                    className={cn(
                      "flex shrink-0 items-center gap-2 rounded-md px-2.5 py-2 text-xs transition-colors lg:w-full lg:items-start",
                      active
                        ? "bg-surface-2 font-medium text-ink"
                        : "text-ink-3 hover:bg-surface-2/60 hover:text-ink-2",
                    )}
                  >
                    <Icon
                      className={cn(
                        "h-3.5 w-3.5 shrink-0 lg:mt-0.5",
                        active ? "text-accent" : "text-ink-3",
                      )}
                    />
                    <span className="min-w-0">
                      <span className="block">{item.label}</span>
                      <span className="mt-0.5 hidden text-[10px] leading-relaxed text-ink-3 lg:block">
                        {item.desc}
                      </span>
                    </span>
                  </Link>
                );
              })}
            </div>
          </div>
        </aside>
        <div className="min-w-0">{children}</div>
      </div>
    </PageBody>
  );
}
