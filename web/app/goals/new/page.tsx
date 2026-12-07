"use client";

// AI 工作台（2026-12 重构：原「新建」页 + 原「对话」页合并到此）。
//
// 版面照着 LoopForge 的 /collaboration 首页做：
//   品牌区 → 输入卡片 → 起步卡片
// 发出去之后：跳到左下角「对话」页，开一段新对话，把这句话（带上当前类型
// 的意图）交给管家。2026-12 用户改主意：创建也是对话，记录留在对话历史里
// （lib/chat-seed.ts 负责把种子递过去，ChatWorkbench 消费一次即清空）。

import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import { useRouter, useSearchParams } from "next/navigation";
import { Sparkles } from "lucide-react";
import { WorkbenchCreateScreen, WorkbenchHero } from "@/components/workbench/workbench-home";
import { SquadPickerDialog } from "@/components/workbench/squad-picker-dialog";
import { KIND_META, type CreateStep } from "@/components/create/create-kinds";
import { CreateManualForm } from "@/components/create/create-manual-form";
import { StewardInlineNotice } from "@/components/workbench/steward-gate";
import { Button } from "@/components/ui";
import { seedChat } from "@/lib/chat-seed";
import { useAgents, useBlueprints, useDomains, useGoals, useMachines, useRuntimes, useSquads } from "@/lib/queries";
import { appendCreateTemplate, CREATE_TEMPLATES, type CreateKind } from "@/lib/task-template";

function NewGoalContent() {
  const router = useRouter();
  // 提交后马上跳对话页，按钮留个短态，避免连点发两遍。
  const [sending, setSending] = useState(false);

  const { data: squads } = useSquads();
  const { data: agents } = useAgents();
  const { data: domains } = useDomains();
  const { data: machines } = useMachines();
  const { data: runtimes } = useRuntimes();
  const { data: blueprints } = useBlueprints();
  const { data: goals } = useGoals();

  // 默认「项目」：第一次进来的人先建归属地，而不是先写一条任务（2026-12）。
  const [kind, setKind] = useState<CreateKind>("project");
  const [kindTouched, setKindTouched] = useState(false);
  const [manual, setManual] = useState(false);
  const [initialProject, setInitialProject] = useState("");
  const [initialBlueprint, setInitialBlueprint] = useState("");
  const [squadId, setSquadId] = useState("");
  const [squadPickerOpen, setSquadPickerOpen] = useState(false);
  const [pendingSay, setPendingSay] = useState("");
  const [text, setText] = useState("");
  const [mounted, setMounted] = useState(false);
  const meta = KIND_META[kind];
  const textareaRef = useRef<HTMLTextAreaElement>(null);

  const machineUp = (machines ?? []).some((m) => m.status === "connected");
  const runtimeUp = (runtimes ?? []).some((r) => r.status === "active");
  const steps: CreateStep[] = useMemo(
    () => [
      {
        key: "project",
        label: "项目",
        desc: "任务的归属地，提供仓库与验收策略",
        done: (domains ?? []).length > 0,
        count: (domains ?? []).length,
        kind: "project",
        href: "/projects",
      },
      {
        key: "infra",
        label: "运行环境",
        desc: "机器在线 + 运行时可用，智能体才能跑",
        done: machineUp && runtimeUp,
        count: (runtimes ?? []).filter((r) => r.status === "active").length,
        href: "/infra",
      },
      {
        key: "agent",
        label: "智能体",
        desc: "公共执行者，绑定运行时和模型；小队要先有它当负责人",
        done: (agents ?? []).length > 0,
        count: (agents ?? []).length,
        kind: "agent",
        href: "/agents",
      },
      {
        key: "squad",
        label: "小队",
        desc: "负责人 + 成员；工作流必须归一支小队",
        done: (squads ?? []).length > 0,
        count: (squads ?? []).length,
        kind: "squad",
        href: "/squads",
      },
      {
        key: "workflow",
        label: "工作流",
        desc: "把流程沉淀成可发布版本；新小队会自动带一条默认工作流",
        done: (blueprints ?? []).length > 0,
        count: (blueprints ?? []).length,
        kind: "workflow",
        href: "/workflows",
      },
      {
        key: "goal",
        label: "任务",
        desc: "挂项目、选小队/工作流，默认开自迭代",
        done: (goals ?? []).length > 0,
        count: (goals ?? []).length,
        kind: "goal",
        href: "/goals",
      },
    ],
    [domains, runtimes, agents, squads, blueprints, goals, machineUp, runtimeUp],
  );

  // 下一次默认类型：第一个还没就绪的创建步骤；全部就绪就落到「任务」。
  // 这样创建完一个对象再回新建页时，不会永远弹回「项目」。
  const nextKind = useMemo<CreateKind>(
    () => steps.find((s) => !s.done && s.kind)?.kind ?? "goal",
    [steps],
  );

  // 深链 + 再次点侧栏「新建」都靠 URL 说话：?kind= 决定类型，?squad= 给工作流
  // 预选归属。为什么跟着 searchParams 走而不是只跑一次 mount：从「新建任务」
  // 之类带 ?kind=goal 的深链进来后，再点侧栏「新建」只会 push 成 /goals/new，
  // 同一个页面组件不会重挂载，状态就停在「任务」上（用户反馈过两次）。
  const search = useSearchParams();
  const query = search.toString();
  useEffect(() => {
    const q = new URLSearchParams(query);
    const raw = q.get("kind") ?? "";
    const normalized = raw === "domain" ? "project" : raw === "blueprint" ? "workflow" : raw;
    if (["goal", "project", "squad", "agent", "workflow", "schedule"].includes(normalized)) {
      setKind(normalized as CreateKind);
      setKindTouched(true);
      if (normalized === "workflow") {
        const squad = q.get("squad") ?? "";
        if (squad) setSquadId(squad);
      }
    } else {
      // 没有类型参数就是「从头新建」：先退出手动表单，类型交给下面的
      // nextKind 效应决定。这里不在 data 变化时重跑，避免把用户正在
      // 填的表单关掉。
      setKindTouched(false);
      setManual(false);
    }
    // 从项目/工作流详情进来时，直接落到带上下文的手动表单：这两个上下文
    // 字段（项目、版本）在聊天里靠自然语言补齐不稳，表单是确定路径。
    const project = q.get("project") ?? "";
    const blueprint = q.get("blueprint") ?? "";
    if (project) setInitialProject(project);
    if (blueprint) setInitialBlueprint(blueprint);
    if (project || blueprint) {
      setKind("goal");
      setKindTouched(true);
      setManual(true);
    }
  }, [query]);

  // 没有显式类型时，等数据回来再把默认类型推到「下一步」。全部就绪时是
  // 任务——不会因为用户已经建完项目就永远弹回项目表单。
  useEffect(() => {
    if (kindTouched || manual) return;
    const q = new URLSearchParams(query);
    if (q.get("kind") || q.get("project") || q.get("blueprint")) return;
    if (kind === nextKind) return;
    setKind(nextKind);
    setText((prev) =>
      Object.values(CREATE_TEMPLATES).includes(prev.trim()) ? CREATE_TEMPLATES[nextKind] : prev
    );
  }, [nextKind, kindTouched, manual, kind, query]);

  useEffect(() => {
    setMounted(true);
  }, []);

  const changeKind = (k: CreateKind) => {
    setKind(k);
    setKindTouched(true);
    setText((prev) => {
      const trimmed = prev.trim();
      const untouched = Object.values(CREATE_TEMPLATES).includes(trimmed);
      return untouched ? CREATE_TEMPLATES[k] : prev;
    });
  };

  const insertTemplate = () => {
    setText((prev) => appendCreateTemplate(prev, kind));
    window.setTimeout(() => textareaRef.current?.focus(), 0);
  };

  // 发出去 = 跳对话页开一段新对话。类型意图写进正文首行，管家照着建；
  // 记录留在对话历史里，新建页不再重开一段一次性会话。
  const send = (say: string) => {
    const trimmed = say.trim();
    if (!trimmed || sending) return;
    // 工作流缺小队：不静默失败，弹一张表单让用户选（2026-12 用户要求）。
    if (kind === "workflow" && !squadId) {
      setPendingSay(trimmed);
      setSquadPickerOpen(true);
      return;
    }
    startChat(trimmed, kind, squadId);
  };

  const startChat = (say: string, at: CreateKind, squad?: string) => {
    const squadName = squad ? (squads ?? []).find((s) => s.id === squad)?.name : "";
    const intent = `【新建${KIND_META[at].label}${squadName ? ` · ${squadName}` : ""}】`;
    setSending(true);
    seedChat(`${intent}\n${say}`, say.slice(0, 18));
    router.push("/chat");
  };

  // 手动表单：保留旧表单（项目/版本上下文需要确定路径），但套上工作台的壳。
  if (manual) {
    return (
      <div className="workbench-canvas min-h-full">
        <div className="mx-auto w-full max-w-[900px] px-6 pb-16 pt-8">
          <WorkbenchHero
            title={`手动新建${meta.label}`}
            subtitle="不走对话，直接填字段。"
            desc="创建成功后会带你到对应页面。下面只有表单，没有输入框。"
          />
          <div className="mt-6 flex flex-wrap items-center gap-2.5">
            <Button variant="outline" onClick={() => setManual(false)} className="gap-1.5">
              <Sparkles className="h-3.5 w-3.5" /> 回到 AI 创建
            </Button>
            <span className="text-[11px] text-ink-3">
              用一句话描述，管家补齐字段并落地；不想逐项填就从这里回去。
            </span>
          </div>
          <div className="mt-5">
            <CreateManualForm
              kind={kind}
              projectId={initialProject || undefined}
              blueprintVersionId={initialBlueprint || undefined}
              squadId={squadId || undefined}
              onClose={() => setManual(false)}
              onDone={(dest) => router.push(dest)}
            />
          </div>
        </div>
      </div>
    );
  }

  if (!mounted) return null;

  return (
    <div className="relative">
      <WorkbenchCreateScreen
        steps={steps}
        kind={kind}
        onKindChange={changeKind}
        text={text}
        onTextChange={setText}
        onSubmit={() => send(text)}
        onManual={() => setManual(true)}
        textareaRef={textareaRef}
        busy={sending}
        onCompleteTemplate={insertTemplate}
        notice={<StewardInlineNotice />}
      />
      {squadPickerOpen && (
        <SquadPickerDialog
          squads={(squads ?? []).map((s) => ({ id: s.id, name: s.name }))}
          onClose={() => {
            setSquadPickerOpen(false);
            setPendingSay("");
          }}
          onPick={(id) => {
            setSquadPickerOpen(false);
            setSquadId(id);
            const say = pendingSay || text;
            setPendingSay("");
            if (say.trim()) startChat(say.trim(), "workflow", id);
          }}
        />
      )}
    </div>
  );
}

// useSearchParams 在静态预渲染时要一个 Suspense 边界（build 会直接报错）。
export default function NewGoalPage() {
  return (
    <Suspense fallback={null}>
      <NewGoalContent />
    </Suspense>
  );
}
