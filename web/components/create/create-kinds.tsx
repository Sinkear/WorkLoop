import type { ReactNode } from "react";
import { Bot, Boxes, CalendarClock, GitBranch, ListChecks, Users } from "lucide-react";
import type { CreateKind } from "@/lib/task-template";

// 六种可创建对象的「文案 + 图标 + 示例」唯一来源。
//
// 以前这份表躺在 app/goals/new/page.tsx 里，只有新建页能用。2026-12 起
// 每个列表页（项目/小队/智能体/工作流/定时任务）的「新建」都先开 AI 对话
// （LoopForge 式的创建助手），所以文案必须与新建页同源——改一处，两处一致。

/** 「从哪一步开始」的数据：kind 就是能在本页直接切换的创建类型。 */
export type CreateStep = {
  key: string;
  label: string;
  desc: string;
  done: boolean;
  count?: number;
  /** 未完成时点击切换到的创建类型；没有 kind 就跳 href。 */
  kind?: CreateKind;
  href: string;
};

export type CreateKindMeta = {
  label: string;
  icon: ReactNode;
  /** 一句话说明这个对象是什么（起步卡片用）。 */
  desc: string;
  /** 输入框上方的小提示：补哪些字段最关键。 */
  hint: string;
  placeholder: string;
  examples: string[];
  backHref: string;
  backLabel: string;
  /** 起步卡图标的色调。颜色本身由 globals.css 的 --color-tone-* 按主题给值，
      组件只写语义名，浅色/深色下都是同一种观感。 */
  tone: "teal" | "blue" | "green" | "amber" | "sky" | "rose";
};

export const KIND_META: Record<CreateKind, CreateKindMeta> = {
  goal: {
    label: "任务",
    icon: <ListChecks className="h-4 w-4" />,
    desc: "挂在项目下、交给智能体或小队执行的一条工作。",
    hint: "说清要做什么；项目、负责人、工作流可以交给管家补",
    placeholder: "例如：把 webhook 投递失败的重试逻辑写成文档，挂在 workloop 项目下",
    examples: [
      "把 webhook 投递失败的重试逻辑写成一份文档，放到 webhook 面板旁边",
      "给任务看板加一个按负责人筛选的入口",
      "整理最近三次 agent 执行失败的原因，汇总成一条评论",
    ],
    backHref: "/goals",
    backLabel: "任务",
    tone: "blue",
  },
  project: {
    label: "项目",
    icon: <Boxes className="h-4 w-4" />,
    desc: "任务的归属地：一个仓库或一个持久工作区。",
    hint: "仓库可选：工作区型项目也能直接建；验收级别可先不设",
    placeholder: "例如：创建一个项目「资料整理」，做文档归类和周报汇总，暂时不绑仓库",
    examples: [
      "创建一个项目「资料整理」，做文档归类和周报汇总，不绑仓库，验收先不设",
      "创建一个项目「数据同步」，仓库 https://github.com/you/sync.git，验收 HOOTL",
      "把「客户端改版」建成项目，先当工作区用，之后再接仓库",
    ],
    backHref: "/projects",
    backLabel: "项目",
    tone: "blue",
  },
  squad: {
    label: "小队",
    icon: <Users className="h-4 w-4" />,
    desc: "一个负责人带若干成员，工作流程都沉淀在队里。",
    hint: "指定负责人（智能体），成员可以后加；小队是公共资源",
    placeholder: "例如：创建小队「发版小队」，负责人 release-lead，成员 fixer 和 reviewer",
    examples: [
      "创建小队「发版小队」，负责人 release-lead",
      "创建「调研小队」，两个成员分别做资料和写作",
      "建一个只有负责人的小队「前端」，我回头再加人",
    ],
    backHref: "/squads",
    backLabel: "小队",
    tone: "green",
  },
  agent: {
    label: "智能体",
    icon: <Bot className="h-4 w-4" />,
    desc: "公共执行者：绑定一台在线机器上的运行时和模型。",
    hint: "需要在线运行时（机器 + CLI）和模型；智能体是公共资源",
    placeholder: "例如：创建智能体「reviewer」，用 opencode@sinkear，模型 deepseek，负责代码审查",
    examples: [
      "创建智能体「reviewer」，用 opencode@sinkear，模型 deepseek，负责代码审查",
      "新建一个管家智能体，负责接需求并拆任务",
      "创建一个只读代码审查智能体，绑 opencode",
    ],
    backHref: "/agents",
    backLabel: "智能体",
    tone: "amber",
  },
  workflow: {
    label: "工作流",
    icon: <GitBranch className="h-4 w-4" />,
    desc: "把流程沉淀成可发布的版本，再钉给任务复用。",
    hint: "工作流只能属于一支小队；先选小队，再描述步骤和卡点",
    placeholder:
      "例如：给「发版小队」创建工作流「发版检查」：跑测试、查变更、写公告，发布前人工确认",
    examples: [
      "给「发版小队」创建工作流「发版检查」：跑测试、查变更、写公告，发布前人工确认",
      "把现在的代码审查流程沉淀成工作流，审查通过前要人工确认",
      "创建研究工作流：收集资料、交叉验证、输出结论",
    ],
    backHref: "/workflows",
    backLabel: "工作流",
    tone: "sky",
  },
  schedule: {
    label: "定时任务",
    icon: <CalendarClock className="h-4 w-4" />,
    desc: "按 cron 反复生成任务，让例行工作自己跑起来。",
    hint: "按 cron 反复生成任务；需要项目、负责人和时区",
    placeholder: "例如：每天 9 点给「运维」项目建一条巡检任务，负责人 ops，完成后迭代工作流",
    examples: [
      "每天 9 点给「运维」项目建一条巡检任务，负责人 ops",
      "每周一 10 点创建「周报」任务，绑定小队 weekly",
      "每小时检查一次告警，项目 ops，验收 HOOTL",
    ],
    backHref: "/schedules",
    backLabel: "定时任务",
    tone: "rose",
  },
};

export const KIND_ORDER: CreateKind[] = ["project", "agent", "squad", "workflow", "goal", "schedule"];

// 推荐创建顺序（引导用）：项目 → 智能体 → 小队 → 工作流 → 任务。
// 智能体排在小队前不是偏好，而是依赖：小队必须有 leader，成员也来自智能体。
// 工作流必须归小队；任务再挂到项目下、选小队和工作流。定时任务属于「有了
// 稳定流程之后」的自动化，不进入首次建站的引导。
export const GUIDED_ORDER: CreateKind[] = ["project", "agent", "squad", "workflow", "goal"];

export const KIND_TONE: Record<CreateKindMeta["tone"], { tile: string; ring: string }> = {
  teal: { tile: "bg-tone-teal/10 text-tone-teal", ring: "group-hover:border-tone-teal/40" },
  blue: { tile: "bg-tone-blue/10 text-tone-blue", ring: "group-hover:border-tone-blue/40" },
  green: { tile: "bg-tone-green/10 text-tone-green", ring: "group-hover:border-tone-green/40" },
  amber: { tile: "bg-tone-amber/10 text-tone-amber", ring: "group-hover:border-tone-amber/40" },
  sky: { tile: "bg-tone-sky/10 text-tone-sky", ring: "group-hover:border-tone-sky/40" },
  rose: { tile: "bg-tone-rose/10 text-tone-rose", ring: "group-hover:border-tone-rose/40" },
};