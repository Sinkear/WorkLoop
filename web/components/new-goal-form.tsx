"use client";

import Link from "next/link";
import { useEffect, useMemo, useRef, useState } from "react";
import { ChevronDown } from "lucide-react";
import { Button, Dialog, Field, SectionCard, inputCls } from "@/components/ui";
import {
  useAgents,
  useBlueprints,
  useCreateGoal,
  useDomains,
  useEvalSuites,
  useHooks,
  useProjectSquads,
  useEnsureSquadDefaultWorkflow,
  useSquads,
} from "@/lib/queries";
import { bindGoalHook, getBlueprint, listBlueprints, type CreateGoalBody } from "@/lib/api";
import { HOOK_EVENTS, type ExecutionMode, type Goal, type HookEvent } from "@/lib/types";
import {
  ITERATION_FOCUS_OPTIONS,
  type IterationFocus,
  iterationFocusHint,
  iterationFocusLabel,
} from "@/lib/iteration-focus";
import { OUTPUT_MARKER, appendOutputTemplate } from "@/lib/task-template";

// 新建任务的表单。
// 两个入口共用：全局新建对话框以 embedded 形态渲染（不再经过管家对话），
// 任务页的「手动新建」仍以 Dialog 形态打开。两条路径共用同一份字段与校验。
export function NewGoalForm({
  agents: agentsProp,
  squads: squadsProp,
  domains: domainsProp,
  onClose,
  onCreated,
  embedded = false,
  initialProjectId,
  initialSquadId,
  initialBlueprintVersionId,
  loopMode = false,
}: {
  agents?: { id: string; name: string }[];
  squads?: { id: string; name: string; default_workflow_id?: string; default_workflow_published?: boolean }[];
  domains?: { id: string; name: string; acceptance_level?: string }[];
  onClose?: () => void;
  onCreated?: (goal: Goal) => void;
  embedded?: boolean;
  /** 从对话框/深链带入的预选值；优先于 URL 参数。 */
  initialProjectId?: string;
  initialSquadId?: string;
  initialBlueprintVersionId?: string;
  /** 从 Loop 工作流卡进入：先校验小队+工作流的冻结评测集，再允许发起训练。 */
  loopMode?: boolean;
}) {
  const createGoal = useCreateGoal();
  // 两个入口都能独立工作：页面可以传已取好的列表（省一次渲染抖动），
  // 没传时表单自己取（react-query 按同一个 key 去重，不会多发请求）。
  const { data: agentsData } = useAgents();
  const { data: squadsData } = useSquads();
  const { data: domainsData } = useDomains();
  const agents = agentsProp ?? agentsData;
  const squads = squadsProp ?? squadsData;
  const domains = domainsProp ?? domainsData;
  const [title, setTitle] = useState("");
  const [description, setDescription] = useState("");
  const [projectId, setDomainId] = useState("");
  const [domainErr, setDomainErr] = useState("");
  const [assigneeType, setAssigneeType] = useState("");
  const [assigneeId, setAssigneeId] = useState("");
  const [assigneeErr, setAssigneeErr] = useState("");
  const [workflowErr, setWorkflowErr] = useState("");
  // 任务默认应该直接可迭代：进表单时自动选一支有默认工作流的小队，
  // 用户手动改过（负责人/工作流）之后就尊重用户的选择，不再自动覆盖。
  const [assigneeTouched, setAssigneeTouched] = useState(false);
  const autoSquadRef = useRef("");
  const autoDomainRef = useRef<string | null>(null);
  const ensureDefaultWorkflow = useEnsureSquadDefaultWorkflow();
  const [iterationFocus, setIterationFocus] = useState<IterationFocus>("balanced");
  // 工作流钉版本：'' = 由小队默认解析，解析不到自动拆解。
  const [blueprintVersionId, setBlueprintVersionId] = useState("");
  // 深链 ?blueprint=<versionId> 解析结果。链接只带版本 id，不带小队归属，
  // 所以先按版本号反查所属工作流，再预选小队；查不到时保留版本并提示。
  const [deepWorkflow, setDeepWorkflow] = useState<{
    versionId: string;
    name: string;
    blueprintId: string;
    squadId: string;
    // 旧全局工作流（squad_id === ""）：没有小队归属但任何小队都可钉，
    // 与「查不到归属」区分开，选小队时不要把它的版本弄丢。
    legacy?: boolean;
  } | null>(null);
  const [deepVersionParam, setDeepVersionParam] = useState("");
  // 小队有默认工作流时，勾选此项显式跳过默认、走自动拆解。
  const [skipDefault, setSkipDefault] = useState(false);
  // 迭代与高级项（§5.6）：只跟工作流走（显式钉或小队默认在生效才展示）；
  // 默认开，用户手动点过之后不再自动改。
  const [review, setReview] = useState(false);
  const [reviewTouched, setReviewTouched] = useState(false);
  const [contentCapture, setContentCapture] = useState<"redacted" | "none" | "full">("redacted");
  const [budgetUsd, setBudgetUsd] = useState("2");
  const [sampleRatePct, setSampleRatePct] = useState("100");
  // 结束后执行（Hooks）：hookId → 事件。创建后按返回的 goal.id 逐个绑定
  // （后端 Create 不收 hooks 数组，走独立的 POST /goals/{id}/hooks 端点）。
  const { data: hookItems } = useHooks();
  const [hookSel, setHookSel] = useState<Record<string, HookEvent>>({});
  const enabledHooks = (hookItems ?? []).filter((it) => it.hook.enabled);
  const hookNameOf = (id: string) => enabledHooks.find((it) => it.hook.id === id)?.hook.name ?? id;

  // 工作流列表按小队取：只有该小队的已发布工作流才出现在下拉里。
  // 没选小队时传一个不可能命中的 id，避免顺带拉全量列表（全局工作流不能钉）。
  const scopedSquadId = assigneeType === "squad" && assigneeId ? assigneeId : "__none__";
  const { data: squadBlueprints, isPending: squadWorkflowsPending } = useBlueprints(scopedSquadId, projectId);
  // 任务挂项目时优先选这个项目里的小队；项目还没挂小队就退回全量列表。
  const { data: projectSquads, isPending: projectSquadsPending } = useProjectSquads(projectId);
  const squadWorkflows = (squadBlueprints ?? []).filter((b) => b.latest_version_id);
  const loopSquadId = loopMode && assigneeType === "squad" && assigneeId ? assigneeId : "";
  const {
    data: squadSuites,
    isPending: loopSuitesPending,
    isError: loopSuitesError,
    error: loopSuitesQueryError,
  } = useEvalSuites(undefined, loopSquadId || "__none__", loopMode && !!loopSquadId);

  const selectedSquad = (squads ?? []).find((s) => s.id === assigneeId);
  const defaultBlueprintId =
    assigneeType === "squad" && selectedSquad?.default_workflow_id
      ? selectedSquad.default_workflow_id
      : "";
  const defaultBlueprint = defaultBlueprintId
    ? squadWorkflows.find((b) => b.id === defaultBlueprintId)
    : undefined;
  // 未发布 = 没有 latest_version_id，此时小队默认不生效，后端自动拆解。
  const squadDefaultVersionId =
    assigneeType === "squad" && assigneeId ? defaultBlueprint?.latest_version_id ?? "" : "";
  // 小队默认指向的工作流没出现在本小队列表里（已删除、已转给别的小队，或全部
  // 版本都没发布）。后端仍会尝试解析这个默认值并在归属不符时报错，所以这种情况
  // 要显式 skip_default_workflow，让本次真正走自动拆解。
  const defaultNotOwned =
    assigneeType === "squad" &&
    !!assigneeId &&
    !!selectedSquad?.default_workflow_id &&
    squadBlueprints !== undefined &&
    !defaultBlueprint;
  const workflowInEffect =
    !!blueprintVersionId || (!!squadDefaultVersionId && !skipDefault);
  // The version this Loop round will pin: explicit pick first, then the
  // squad's default workflow. The eval-suite check must use this exact value,
  // because the backend resolves the pin before it looks for a suite.
  const effectiveWorkflowVersionId =
    blueprintVersionId || (skipDefault ? "" : squadDefaultVersionId);
  const effectiveBlueprintId = blueprintVersionId
    ? squadWorkflows.find((b) => b.latest_version_id === blueprintVersionId)?.id ||
      (deepWorkflow?.versionId === blueprintVersionId ? deepWorkflow.blueprintId : "")
    : skipDefault
      ? ""
      : defaultBlueprint?.id ?? "";
  const loopSuites = (squadSuites ?? []).filter((s) => !projectId || s.project_id === projectId);
  const exactDraftSuite = loopSuites.find(
    (s) => s.status === "draft" && s.blueprint_version_id === effectiveWorkflowVersionId,
  );
  const exactFrozenSuite = loopSuites.find(
    (s) => s.status === "frozen" && s.blueprint_version_id === effectiveWorkflowVersionId,
  );
  const workflowFrozenSuite = loopSuites.find(
    (s) =>
      s.status === "frozen" &&
      !!effectiveBlueprintId &&
      s.blueprint_id === effectiveBlueprintId,
  );
  const workflowDraftSuite = loopSuites.find(
    (s) =>
      s.status === "draft" &&
      !!effectiveBlueprintId &&
      s.blueprint_id === effectiveBlueprintId,
  );
  const loopFrozenSuite = exactFrozenSuite ?? workflowFrozenSuite;
  const loopDraftSuite = exactDraftSuite ?? workflowDraftSuite;
  const loopSuiteReady = !loopMode || (!!projectId && !!loopFrozenSuite);
  const evalGuardHref = (() => {
    const params = new URLSearchParams();
    if (projectId) params.set("project_id", projectId);
    if (assigneeId) params.set("squad_id", assigneeId);
    if (loopDraftSuite?.id) params.set("suite", loopDraftSuite.id);
    else if (!loopFrozenSuite) params.set("new", "1");
    return `/training/eval${params.toString() ? `?${params.toString()}` : ""}`;
  })();

  // 深链版本不在当前小队已发布列表时，补一个选项，至少让下拉显示清楚。
  const pinnedInList = squadWorkflows.some(
    (b) => b.latest_version_id === blueprintVersionId
  );
  const deepOption =
    deepWorkflow &&
    deepWorkflow.versionId === blueprintVersionId &&
    !pinnedInList &&
    (!deepWorkflow.squadId || deepWorkflow.squadId === assigneeId)
      ? deepWorkflow
      : null;

  // 深链预选：/goals/new?project=<id>、?squad=<id>
  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    const squad = initialSquadId ?? params.get("squad");
    if (squad) {
      setAssigneeType("squad");
      setAssigneeId(squad);
      setAssigneeTouched(true);
    }
  }, [initialSquadId]);

  // 深链预选：/goals/new?blueprint=<versionId>（工作流详情页「用此版本新建任务」）。
  // 版本号 → 小队归属没有直连接口：先按 latest_version_id 反查工作流列表；
  // 老版本（已发布但不是 latest）再逐个读 blueprints/{id} 的版本列表定位。
  // 都查不到才退化成「链接指定」并提示重选。
  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    const v = initialBlueprintVersionId ?? params.get("blueprint");
    if (!v) return;
    setDeepVersionParam(v);
    setBlueprintVersionId(v);
    setReview(true);
    let cancelled = false;
    void (async () => {
      try {
        const all = await listBlueprints();
        if (cancelled) return;
        let owner = all.find((b) => b.latest_version_id === v);
        if (!owner) {
          // 老版本兜底：详情接口带 versions，命中后还能拿到工作流的小队归属。
          for (const bp of all) {
            if (cancelled) return;
            try {
              const detail = await getBlueprint(bp.id);
              if (detail.versions.some((x) => x.id === v)) {
                owner = detail.blueprint;
                break;
              }
            } catch {
              // 单个工作流读失败不影响其它候选，继续找。
            }
          }
        }
        if (owner) {
          setDeepWorkflow({
            versionId: v,
            name: owner.name,
            blueprintId: owner.id,
            squadId: owner.squad_id,
            legacy: owner.squad_id === "",
          });
          if (owner.squad_id) {
            setAssigneeType("squad");
            setAssigneeId(owner.squad_id);
          }
        } else {
          setDeepWorkflow({
            versionId: v,
            name: "链接指定的工作流",
            blueprintId: "",
            squadId: "",
          });
        }
      } catch {
        if (!cancelled) {
          setDeepWorkflow({
            versionId: v,
            name: "链接指定的工作流",
            blueprintId: "",
            squadId: "",
          });
        }
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [initialBlueprintVersionId]);

  useEffect(() => {
    const project = initialProjectId ?? new URLSearchParams(window.location.search).get("project");
    if (project && domains?.some((d) => d.id === project)) setDomainId(project);
  }, [domains, initialProjectId]);

  // 默认负责人：任务要能“自迭代”，前提是选到小队+已发布工作流。进入表单
  // 时自动挑一支小队（优先本项目的小队、优先已有默认工作流的队），并把
  // 小队默认工作流带进生效状态；用户手动改过负责人后不再自动覆盖。
  useEffect(() => {
    // 深链带入的小队优先于任何自动选择；同一提交里本效应可能先于上面的
    // 深链效应执行（此时 assigneeTouched 还是旧值），所以这里直接读一次
    // 显式来源，避免把用户链接指定的小队覆盖掉。
    const explicitSquad =
      initialSquadId ??
      (typeof window !== "undefined"
        ? new URLSearchParams(window.location.search).get("squad")
        : "");
    if (explicitSquad) return;
    if (assigneeTouched || loopMode) return;
    // The project's squad pool must be known before choosing/locking, or a
    // deep-linked project resolves later and the already-locked global squad
    // would never be re-evaluated against the project's own squads.
    if (projectId && projectSquadsPending) return;
    // 只在「还没选」或「项目真的变了」时自动选；工作流/小队列表 refetch
    // 不能悄悄把用户已经填表单时的负责人换掉。
    if (assigneeId && autoSquadRef.current === assigneeId && autoDomainRef.current === projectId) {
      return;
    }
    const list = squads ?? [];
    if (!list.length) return;
    const inProject = new Set((projectSquads ?? []).map((p) => p.squad_id));
    const candidates =
      projectId && inProject.size > 0 ? list.filter((s) => inProject.has(s.id)) : list;
    const pool = candidates.length ? candidates : list;
    // 只优先「默认工作流确实已发布」的小队：ID 非空但只有草稿时，任务仍会
    // 退化成自动拆解，选它等于让用户以为会自迭代却没迭代。
    const preferred =
      pool.find((s) => s.default_workflow_id && s.default_workflow_published) ??
      list.find((s) => s.default_workflow_id && s.default_workflow_published) ??
      pool[0] ??
      list[0];
    if (!preferred) return;
    // 表单已经选了别人（例如用户手动选的 squad）就不动它。
    if (assigneeId && assigneeId !== autoSquadRef.current) return;
    autoSquadRef.current = preferred.id;
    autoDomainRef.current = projectId;
    if (assigneeId === preferred.id) return;
    setAssigneeType("squad");
    setAssigneeId(preferred.id);
    setAssigneeErr("");
  }, [squads, projectSquads, projectSquadsPending, projectId, assigneeTouched, assigneeId, loopMode, initialSquadId]);

  // 迭代默认：有工作流（显式钉或小队默认在生效）就开，自动拆解就关；
  // 用户手动勾过之后尊重用户选择，不再随字段变化来回跳。
  useEffect(() => {
    if (!reviewTouched) setReview(workflowInEffect);
  }, [workflowInEffect, reviewTouched]);

  const projectLevel = (() => {
    const lvl = domains?.find((d) => d.id === projectId)?.acceptance_level;
    return lvl === "hitl" || lvl === "hootl" ? lvl : "";
  })();
  // 验收级别是项目级不变量（RSI-SCOPE-2026-12 D1）：任务从项目继承，
  // 没有任务级覆盖。项目未设置按 HITL，与后端 EffectiveAcceptanceLevel 一致。
  const effectiveCategory: "hitl" | "hootl" = projectLevel || "hitl";
  // 迭代工作流跟工作流走：自动拆解没有可迭代的图，UI 不展示开关，
  // 提交端也强制 infer，防止「先勾选再切回自动拆解」把 train 带出去。
  const executionMode: ExecutionMode = loopMode
    ? "train"
    : workflowInEffect && review
      ? "train"
      : "infer";
  const iterationEnabled = loopMode ? workflowInEffect : workflowInEffect && review;

  const pickAssigneeType = (v: string) => {
    setAssigneeType(v);
    setAssigneeId("");
    setAssigneeTouched(true);
    setBlueprintVersionId("");
    setDeepWorkflow(null);
    setSkipDefault(false);
    setAssigneeErr("");
    setWorkflowErr("");
  };

  const pickSquad = (id: string) => {
    setAssigneeId(id);
    setAssigneeTouched(true);
    // 旧全局工作流的深链版本可以挂到任意小队，切小队时保留它；
    // 其它情况（普通钉版本/找归属失败）切小队就清掉，避免钉错小队。
    if (!(deepWorkflow?.legacy && deepWorkflow.versionId === blueprintVersionId)) {
      setBlueprintVersionId("");
      setDeepWorkflow(null);
    }
    setSkipDefault(false);
    setAssigneeErr("");
    setWorkflowErr("");
  };

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    setDomainErr("");
    setAssigneeErr("");
    setWorkflowErr("");

    const body: CreateGoalBody = { title, category: effectiveCategory };
    if (description) body.description = description;
    if (assigneeType && assigneeId) {
      body.assignee_type = assigneeType;
      body.assignee_id = assigneeId;
      body.status = "active";
    }
    // A chosen assignee TYPE without a chosen agent/squad would silently
    // drop the assignee and the backend rejects it as "agent goal without
    // assignee_id" — fail loudly here instead.
    if (assigneeType && !assigneeId) {
      setAssigneeErr(
        assigneeType === "agent"
          ? "请选择一个智能体——或先到「智能体」页创建 runtime 和智能体"
          : "请选择一支小队——或先到「小队」页创建小队"
      );
      return;
    }
    // 任务必须挂在项目下（DESIGN.md §2 / IA：项目是任务的第一层上下文）。
    // 不再给「无项目 backlog」开后门：没有项目就没有 worktree、验收策略和
    // 项目级默认绑定，任务落地后无处可执行。
    if (!projectId) {
      setDomainErr("请选择所属项目——任务必须挂在一个项目下（项目提供 worktree、验收策略与工作流）");
      return;
    }
    body.project_id = projectId;
    // Loop 的第一道门：小队 + 工作流必须先有一套冻结评测集。前端先拦，
    // 服务端还会用 require_eval_suite 再校验一次（绕过表单也进不来）。
    if (loopMode) {
      if (assigneeType !== "squad" || !assigneeId) {
        setAssigneeErr("Loop 任务必须由小队执行：先选择工作流所属的小队");
        return;
      }
      if (!effectiveWorkflowVersionId) {
        setWorkflowErr("Loop 任务必须先选定小队的工作流；自动拆解没有可比较的固定流程");
        return;
      }
      if (loopSuitesPending) {
        setWorkflowErr("正在检查评测集，请稍候…");
        return;
      }
      if (loopSuitesError) {
        setWorkflowErr(`评测集状态读取失败：${String(loopSuitesQueryError)}`);
        return;
      }
      if (!loopFrozenSuite) {
        setWorkflowErr(
          loopDraftSuite
            ? `这个工作流的评测集还是草稿（v${loopDraftSuite.version}）——先冻结它，再发起训练`
            : "这个小队的工作流还没有评测集——先创建并冻结一套判据，再发起训练",
        );
        return;
      }
      body.blueprint_version_id = effectiveWorkflowVersionId;
      body.require_eval_suite = true;
    }
    // 运行模式随 goal 一起落库：infer 只记基础指标，train 才建分析会话。
    // 小队已选但默认工作流还没解析完时不要抢着写 infer——后端会在 Create
    // 里解析默认工作流后把 omitted mode 升成 train；提前写 infer 会让这次
    // 任务静默失去自迭代。只有用户显式关掉迭代/显式选自动拆解才写 infer。
    const defaultUnresolved =
      assigneeType === "squad" &&
      !!assigneeId &&
      !skipDefault &&
      !defaultNotOwned;
    if (loopMode) {
      body.execution_mode = "train";
    } else if (workflowInEffect && review) {
      body.execution_mode = "train";
    } else if (reviewTouched && !review) {
      body.execution_mode = "infer";
    } else if (defaultUnresolved) {
      // 省略：交给后端解析小队默认工作流；有默认 → train，没有 → infer。
    } else {
      body.execution_mode = "infer";
    }
    // 工作流钉版本：只允许钉当前小队自己的已发布工作流（深链老版本除外，
    // 服务端仍会做最终校验）。UI 不提供其它小队的选项。
    if (blueprintVersionId && !loopMode) {
      if (assigneeType !== "squad" || !assigneeId) {
        setWorkflowErr("工作流只能钉给所属小队：请选择该工作流所属的小队，或改用自动拆解");
        return;
      }
      const ownedBySquad = squadWorkflows.some(
        (b) => b.latest_version_id === blueprintVersionId
      );
      const viaDeepLink =
        deepWorkflow?.versionId === blueprintVersionId &&
        !deepWorkflow.legacy &&
        (!deepWorkflow.squadId || deepWorkflow.squadId === assigneeId);
      if (deepWorkflow?.legacy && deepWorkflow.versionId === blueprintVersionId) {
        setWorkflowErr(
          "这是历史工作流（没有小队归属），已冻结，不能用于新任务；请在该小队下复制一份工作流再使用"
        );
        return;
      }
      if (!ownedBySquad && !viaDeepLink) {
        setWorkflowErr("选中的工作流不属于该小队，请重新选择或改用自动拆解");
        return;
      }
      body.blueprint_version_id = blueprintVersionId;
    } else if (
      !loopMode &&
      assigneeType === "squad" &&
      assigneeId &&
      (skipDefault || defaultNotOwned)
    ) {
      // 显式跳过小队默认工作流（或默认值已失效），交给负责人自动拆解。
      body.skip_default_workflow = true;
    }
    if (executionMode === "train") {
      body.content_capture = contentCapture;
      body.iteration_focus = iterationFocus;
      // 数值字段做一次夹取：空输入/非法值回落到默认，不让 NaN 写进库。
      // 后端约束：<=0 回落 2、>100 报 400，这里先夹到合法区间。
      const budget = Number(budgetUsd);
      body.budget_usd = Number.isFinite(budget) && budget > 0 && budget <= 100 ? budget : 2;
      const pct = Number(sampleRatePct);
      body.sample_rate = Number.isFinite(pct) && pct > 0 && pct <= 100 ? pct / 100 : 1;
    }
    createGoal.mutate(body, {
      onSuccess: async (created) => {
        // 先把勾选的 hooks 绑上再关对话框——绑定失败不吞掉（用户会以为绑上了）。
        const entries = Object.entries(hookSel);
        const failedNames: string[] = [];
        if (entries.length) {
          const results = await Promise.allSettled(
            entries.map(([hookId, event]) => bindGoalHook(created.id, { hook_id: hookId, event }))
          );
          results.forEach((r, i) => {
            if (r.status === "rejected") failedNames.push(hookNameOf(entries[i][0]));
          });
        }
        if (failedNames.length) {
          alert(`任务已创建，但以下 hook 绑定失败：${failedNames.join("、")}——可稍后在任务详情里重新绑定`);
        }
        return onCreated ? onCreated(created) : onClose?.();
      },
    });
  };

  const defaultBlock =
    assigneeType === "squad" && assigneeId ? (
      <div className="rounded-md border border-line bg-surface-1 px-3 py-2.5">
        {squads === undefined ? (
          <p className="text-[11px] text-ink-3">正在读取小队信息…</p>
        ) : !selectedSquad ? (
          <p className="text-[12px] leading-relaxed text-ink-3">
            找不到该小队（可能已删除）。本次将按自动拆解执行。
          </p>
        ) : !selectedSquad.default_workflow_id ? (
          <p className="text-[12px] leading-relaxed text-ink-3">
            该小队未设默认工作流；本次将自动拆解。
            <Link
              href={`/squads/${assigneeId}`}
              className="ml-1 text-accent transition-colors hover:underline"
            >
              到小队页设置默认工作流
            </Link>
          </p>
        ) : squadWorkflowsPending ? (
          <p className="text-[11px] text-ink-3">正在读取小队工作流…</p>
        ) : defaultBlueprint && squadDefaultVersionId ? (
          <div className="space-y-2">
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <span className="text-ink-3">默认工作流</span>
              <span className="font-medium text-ink">{defaultBlueprint.name}</span>
              <span className="rounded border border-line bg-surface-2 px-1.5 py-0.5 text-[10px] text-ink-3">
                已发布
              </span>
            </div>
            <label className="flex cursor-pointer items-start gap-2">
              <input
                type="checkbox"
                checked={skipDefault}
                onChange={(e) => {
                  const checked = e.target.checked;
                  setSkipDefault(checked);
                  setWorkflowErr("");
                  if (checked) setBlueprintVersionId("");
                }}
                className="mt-0.5 accent-accent"
              />
              <span className="min-w-0">
                <span className="block text-sm text-ink">不使用默认工作流（自动拆解）</span>
                <span className="mt-0.5 block text-[11px] leading-relaxed text-ink-3">
                  不勾选：任务开始时自动套用这份默认工作流，迭代默认打开；勾选：不钉工作流，由负责人边做边拆。
                </span>
              </span>
            </label>
          </div>
        ) : (
          <p className="text-[12px] leading-relaxed text-ink-3">
            默认工作流「{defaultBlueprint?.name ?? "已删除"}」当前不可用（还没有已发布版本，或已不属于该小队）；本次将自动拆解。
            <Link
              href={`/squads/${assigneeId}`}
              className="ml-1 text-accent transition-colors hover:underline"
            >
              到小队页检查
            </Link>
          </p>
        )}
      </div>
    ) : null;

  const fields = (
    <>
      {loopMode ? (
        <div
          className={`rounded-lg border px-3 py-2.5 text-[12px] leading-relaxed ${
            loopFrozenSuite
              ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-200"
              : "border-amber-500/30 bg-amber-500/10 text-amber-200"
          }`}
        >
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-[10px] uppercase tracking-[0.08em] opacity-70">
              Loop 前置检查 · 01 评测集
            </span>
            {loopFrozenSuite ? (
              <span className="rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 text-[10px]">
                已就绪
              </span>
            ) : null}
          </div>
          {!assigneeId || assigneeType !== "squad" ? (
            <p className="mt-1">先选择小队：评测集按小队与工作流归属，不能跨小队复用。</p>
          ) : !projectId ? (
            <p className="mt-1">先选择执行项目：评测集按「小队 + 工作流 + 项目」匹配，不能跨项目复用。</p>
          ) : !effectiveWorkflowVersionId ? (
            <p className="mt-1">
              {"下一步选工作流。Loop 必须有固定的工作流版本；自动拆解不进入训练。"}
            </p>
          ) : loopSuitesPending ? (
            <p className="mt-1">正在检查这个小队在这个工作流上的评测集…</p>
          ) : loopSuitesError ? (
            <p className="mt-1">评测集状态读取失败：{String(loopSuitesQueryError)}</p>
          ) : loopFrozenSuite ? (
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1">
              <span>
                已找到冻结评测集 <b>v{loopFrozenSuite.version}</b> ·{" "}
                {loopFrozenSuite.case_count} 用例 · 基线{" "}
                {loopFrozenSuite.blueprint_version_id === effectiveWorkflowVersionId
                  ? "本版本"
                  : "工作流既有版本"}
              </span>
              <Link href={evalGuardHref} className="underline underline-offset-2 hover:text-emerald-100">
                打开评测集
              </Link>
            </div>
          ) : (
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1">
              <span>
                {loopDraftSuite
                  ? `这个工作流的评测集还是草稿（v${loopDraftSuite.version}）——冻结后才能发起训练。`
                  : "这个小队的工作流还没有评测集。先创建并冻结一套判据，否则本轮没有同题基线可比。"}
              </span>
              <Link
                href={evalGuardHref}
                className="inline-flex items-center gap-0.5 underline underline-offset-2 hover:text-amber-100"
              >
                {loopDraftSuite ? "去冻结评测集" : "去创建评测集"}
              </Link>
            </div>
          )}
        </div>
      ) : null}
      <div className="grid gap-4 md:grid-cols-2">
        <div className="md:col-span-2">
          <Field label="标题" hint="必填">
            <input
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className={inputCls}
              required
              placeholder="一句话说清要做什么…"
            />
          </Field>
        </div>
        <div className="md:col-span-2">
          <Field label="描述" hint="Tab 补输出要求">
            <textarea
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              onKeyDown={(e) => {
                if (
                  e.key === "Tab" &&
                  !e.shiftKey &&
                  !e.metaKey &&
                  !e.ctrlKey &&
                  !e.altKey &&
                  !description.includes(OUTPUT_MARKER)
                ) {
                  e.preventDefault();
                  setDescription((prev) => appendOutputTemplate(prev));
                }
              }}
              className={inputCls}
              rows={4}
              placeholder="可选：交付内容、验收标准、约束条件…（Tab 补一句默认输出要求）"
            />
          </Field>
        </div>
        <Field label="所属项目" hint="必填：任务必须挂在项目下（项目提供 worktree、验收策略与工作流）">
          <select
            value={projectId}
            onChange={(e) => {
              setDomainId(e.target.value);
              setDomainErr("");
            }}
            className={inputCls}
          >
            <option value="">选择…</option>
            {domains?.map((d) => (
              <option key={d.id} value={d.id}>
                {d.name}
              </option>
            ))}
          </select>
        </Field>
        {/* 验收级别是项目级不变量（RSI-SCOPE-2026-12 D1）：任务只继承、
            不能覆盖。要改这里看到的结论，去项目页改项目的验收级别。 */}
        <Field
          label="验收级别（继承自项目）"
          hint={
            projectLevel === "hootl"
              ? "HOOTL 免复检——由所属项目决定；改项目级别才能改"
              : projectLevel === "hitl"
                ? "HITL 人工验收——由所属项目决定；改项目级别才能改"
                : projectId
                  ? "项目未设置验收级别 → 按 HITL"
                  : "选择项目后继承；未选项目默认 HITL"
          }
        >
          <div className={`${inputCls} flex items-center`}>
            {effectiveCategory === "hootl" ? "HOOTL · 免复检" : "HITL · 人工验收"}
          </div>
        </Field>
        <Field label="负责人类型">
          <select
            value={assigneeType}
            onChange={(e) => pickAssigneeType(e.target.value)}
            className={inputCls}
          >
            <option value="">
              {loopMode ? "选择类型…" : "无（先放进待办）"}
            </option>
            {!loopMode ? <option value="agent">智能体</option> : null}
            <option value="squad">小队</option>
          </select>
        </Field>
        {assigneeType === "agent" ? (
          <Field label="选择智能体">
            <select
              value={assigneeId}
              onChange={(e) => {
                setAssigneeId(e.target.value);
                setAssigneeTouched(true);
                setAssigneeErr("");
              }}
              className={inputCls}
              required
            >
              <option value="">选择…</option>
              {agents?.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                </option>
              ))}
            </select>
          </Field>
        ) : assigneeType === "squad" ? (
          <Field label="选择小队">
            <select
              value={assigneeId}
              onChange={(e) => pickSquad(e.target.value)}
              className={inputCls}
              required
            >
              <option value="">选择…</option>
              {squads?.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.name}
                </option>
              ))}
            </select>
          </Field>
        ) : (
          <div className="hidden md:block" />
        )}
      </div>

      {/* 执行方式与迭代拆开：工作流回答“怎么干”，迭代回答“跑完要不要看”。 */}
      <div className="space-y-3 rounded-md border border-line bg-surface-2/30 p-3">
        <div>
          <div className="text-xs font-medium text-ink-2">执行方式</div>
          <p className="mt-0.5 text-[11px] leading-relaxed text-ink-3">
            工作流把步骤和依赖固定成结构；自动拆解由负责人边做边拆。工作流只能钉本小队已发布的版本。
          </p>
        </div>

        {deepVersionParam && !deepWorkflow && (
          <p className="text-[11px] text-ink-3">正在解析链接中的工作流版本…</p>
        )}
        {deepWorkflow && !deepWorkflow.squadId && deepWorkflow.versionId === blueprintVersionId && (
          <p className="rounded-md border border-amber-500/30 bg-amber-500/10 px-2.5 py-2 text-[11px] leading-relaxed text-amber-200">
            {deepWorkflow.legacy
              ? "链接指定的是历史工作流（没有小队归属），已冻结，不能用于新任务；请在该小队下复制一份工作流再使用。"
              : "链接指定的工作流没有小队归属（旧数据或已删除）。请先选择一支小队再提交；也可以在该小队的工作流下拉里重新选一份。"}
          </p>
        )}

        {assigneeType === "squad" ? (
          !assigneeId ? (
            <p className="text-[12px] text-ink-3">先选择小队，再决定用不用工作流。</p>
          ) : (
            <>
              <Field
                label="工作流"
                hint={
                  loopMode
                    ? "Loop 必须绑定本小队一个已发布工作流；有默认工作流时可沿用它。"
                    : "只列该小队已发布的工作流；不选则按小队默认，没有默认就自动拆解。"
                }
              >
                <select
                  value={blueprintVersionId}
                  onChange={(e) => {
                    const v = e.target.value;
                    setBlueprintVersionId(v);
                    setWorkflowErr("");
                    if (v) setSkipDefault(false);
                  }}
                  className={inputCls}
                >
                  <option value="">
                    {!assigneeId
                      ? "先选择小队…"
                      : squadDefaultVersionId && !skipDefault
                        ? `小队默认：${defaultBlueprint?.name ?? ""}`
                        : loopMode
                          ? "请选择工作流（Loop 不允许自动拆解）"
                          : "自动拆解（不钉工作流）"}
                  </option>
                  {squadWorkflows.map((b) => (
                    <option key={b.id} value={b.latest_version_id}>
                      {b.name}
                    </option>
                  ))}
                  {deepOption && (
                    <option value={deepOption.versionId}>{deepOption.name}（链接指定）</option>
                  )}
                </select>
              </Field>
              {loopMode ? null : defaultBlock}
              {!squadWorkflowsPending && squadWorkflows.length === 0 && (
                <div className="space-y-1.5 rounded-md border border-line bg-surface-1 px-3 py-2">
                  <p className="text-[11px] leading-relaxed text-ink-3">
                    {loopMode
                      ? "该小队还没有已发布的工作流。Loop 训练必须先发布一个工作流版本。"
                      : "该小队还没有已发布的工作流，本次会退化成自动拆解（也无法自迭代）。"}
                  </p>
                  {!loopMode && (
                    <button
                      type="button"
                      disabled={ensureDefaultWorkflow.isPending}
                      onClick={() => {
                        setWorkflowErr("");
                        ensureDefaultWorkflow.mutate(assigneeId, {
                          onError: (err) => setWorkflowErr(String(err)),
                        });
                      }}
                      className="text-[11px] font-medium text-accent transition-colors hover:underline disabled:cursor-not-allowed disabled:opacity-60"
                    >
                      {ensureDefaultWorkflow.isPending ? "正在生成默认工作流…" : "立即生成默认工作流（推荐）"}
                    </button>
                  )}
                  {ensureDefaultWorkflow.isError && (
                    <p className="text-[11px] text-red-400">{String(ensureDefaultWorkflow.error)}</p>
                  )}
                </div>
              )}
            </>
          )
        ) : assigneeType === "agent" ? (
          <p className="text-[12px] leading-relaxed text-ink-3">
            单个智能体只会自动拆解：它自己决定怎么拆、拆几步，不能钉工作流。需要固定流程时，把活派给一支小队。
          </p>
        ) : (
          <p className="text-[12px] text-ink-3">先选负责人，再决定用不用工作流。</p>
        )}

        {/* 迭代工作流跟工作流走：只有钉了工作流（含小队默认在生效）才展示开关；
            自动拆解没有可迭代的图，整个选项不出现。 */}
        {workflowInEffect && loopMode ? (
          <div className="rounded-md border border-accent/25 bg-accent/[0.06] px-3 py-2">
            <span className="block text-sm text-ink">Loop 固定开启迭代</span>
            <span className="mt-0.5 block text-[11px] leading-relaxed text-ink-3">
              Loop 任务结束后会读这次执行的实际图，找卡点和可改的流程；创建时不能关闭。
            </span>
          </div>
        ) : workflowInEffect ? (
          <label className="flex cursor-pointer items-start gap-2 rounded-md border border-line bg-surface-1 px-3 py-2">
            <input
              type="checkbox"
              checked={review}
              onChange={(e) => {
                setReviewTouched(true);
                setReview(e.target.checked);
              }}
              className="mt-0.5 accent-accent"
            />
            <span className="min-w-0">
              <span className="block text-sm text-ink">完成后迭代工作流</span>
              <span className="mt-0.5 block text-[11px] leading-relaxed text-ink-3">
                迭代读这次执行的实际图，找卡点和可改的流程；不是训练模型，也不保存对话正文。
              </span>
            </span>
          </label>
        ) : null}
      </div>

      {iterationEnabled && (
        <div className="rounded-xl border border-line bg-surface-2/35 p-3.5">
          <div className="flex flex-col gap-3 sm:flex-row sm:items-center">
            <div className="min-w-0 flex-1">
              <label
                htmlFor="iteration-focus"
                className="block text-xs font-medium text-ink-2"
              >
                当前迭代轮次方向
              </label>
              <p className="mt-0.5 text-[10px] leading-relaxed text-ink-3">
                执行器、判读器、提案器都会继承这个方向。它只决定先往哪优化，不放宽
                mandatory、判读标准或质量门。
              </p>
            </div>
            <div className="relative w-full shrink-0 sm:w-60">
              <select
                id="iteration-focus"
                value={iterationFocus}
                onChange={(e) => setIterationFocus(e.target.value as IterationFocus)}
                className={`${inputCls} h-10 cursor-pointer appearance-none pr-9 text-xs`}
              >
                {ITERATION_FOCUS_OPTIONS.map((option) => (
                  <option key={option.value} value={option.value}>
                    {option.label}
                  </option>
                ))}
              </select>
              <ChevronDown className="pointer-events-none absolute right-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-3" />
            </div>
          </div>
          <div className="mt-3 flex items-start gap-2 rounded-lg border border-accent/20 bg-accent/[0.055] px-2.5 py-2">
            <span className="shrink-0 rounded border border-accent/25 bg-accent/10 px-1.5 py-0.5 text-[10px] font-medium text-accent">
              {iterationFocusLabel(iterationFocus)}
            </span>
            <span className="min-w-0 text-[10px] leading-relaxed text-ink-3">
              {iterationFocusHint(iterationFocus)}
            </span>
          </div>
        </div>
      )}

      {iterationEnabled && (
        <div className="space-y-3 rounded-md border border-line bg-surface-2/40 p-3">
          <div className="text-xs font-medium text-ink-2">迭代高级项</div>
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="内容采集" hint="预留字段：当前仅保存该选项，尚未读取工具正文或参数。">
              <select
                value={contentCapture}
                onChange={(e) => setContentCapture(e.target.value as "redacted" | "none" | "full")}
                className={inputCls}
              >
                <option value="redacted">脱敏（推荐）</option>
                <option value="none">仅结构（不读正文）</option>
                <option value="full">完整（含正文）</option>
              </select>
            </Field>
            <div className="grid grid-cols-2 gap-3">
              <Field label="分析预算（美元）" hint="预留字段：当前仅保存上限">
                <input
                  type="number"
                  min={0}
                  step={0.5}
                  value={budgetUsd}
                  onChange={(e) => setBudgetUsd(e.target.value)}
                  className={inputCls}
                />
              </Field>
              <Field label="采样率（%）" hint="低于 100% 时随机跳过迭代分析">
                <input
                  type="number"
                  min={1}
                  max={100}
                  step={1}
                  value={sampleRatePct}
                  onChange={(e) => setSampleRatePct(e.target.value)}
                  className={inputCls}
                />
              </Field>
            </div>
          </div>
        </div>
      )}

      {/* 结束后执行（Hooks）：折叠区，只有存在启用的 hook 时才出现（spec v0.2 §5.3） */}
      {enabledHooks.length > 0 && (
        <details className="rounded-lg border border-line/60 bg-surface-0/40 px-3 py-2">
          <summary className="cursor-pointer select-none text-sm text-ink-2">
            结束后执行（Hooks）· 可选
            {Object.keys(hookSel).length > 0 && `（已选 ${Object.keys(hookSel).length}）`}
          </summary>
          <div className="mt-2 space-y-1.5">
            <p className="text-[11px] text-ink-3">
              勾选任务结束后自动执行的脚本；事件默认「任务完成」，可改。项目级的默认绑定会自动生效，无需在这里重复勾选。
            </p>
            {enabledHooks.map((it) => {
              const h = it.hook;
              const checked = h.id in hookSel;
              return (
                <div key={h.id} className="flex flex-wrap items-center gap-2 text-sm">
                  <label className="flex items-center gap-2">
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={(e) => {
                        setHookSel((prev) => {
                          const next = { ...prev };
                          if (e.target.checked) next[h.id] = "goal_finished";
                          else delete next[h.id];
                          return next;
                        });
                      }}
                    />
                    <span className="font-mono text-ink-2">{h.name}</span>
                  </label>
                  {checked && (
                    <select
                      value={hookSel[h.id]}
                      onChange={(e) =>
                        setHookSel((prev) => ({ ...prev, [h.id]: e.target.value as HookEvent }))
                      }
                      className={`${inputCls} h-7 w-auto py-0 text-xs`}
                    >
                      {HOOK_EVENTS.map((ev) => (
                        <option key={ev.value} value={ev.value}>
                          {ev.label}
                        </option>
                      ))}
                    </select>
                  )}
                  {h.description && (
                    <span className="max-w-[16rem] truncate text-[11px] text-ink-3">
                      {h.description}
                    </span>
                  )}
                </div>
              );
            })}
          </div>
        </details>
      )}

      {(createGoal.isError || domainErr || assigneeErr || workflowErr) && (
        <p className="text-sm text-red-400">
          {domainErr || assigneeErr || workflowErr || String(createGoal.error)}
        </p>
      )}
    </>
  );

  if (embedded) {
    return (
      <SectionCard
        title={loopMode ? "Loop 任务信息" : "任务信息"}
        desc={loopMode ? "先确认评测集，再填任务本身" : "填完直接创建，不经过对话"}
      >
        <form id="new-goal-form" onSubmit={handleSubmit} className="space-y-4 p-5">
          {fields}
          <div className="flex items-center justify-between gap-3 border-t border-line pt-4">
            <p className="text-[11px] leading-relaxed text-ink-3">
              创建后进入任务看板；负责人和工作流都可以再改。
            </p>
            <Button type="submit" disabled={createGoal.isPending}>
              {createGoal.isPending
                ? "创建中…"
                : loopMode
                  ? loopSuiteReady
                    ? "发起训练"
                    : "先配置评测集"
                  : "创建任务"}
            </Button>
          </div>
        </form>
      </SectionCard>
    );
  }

  return (
    <Dialog
      title={loopMode ? "新建 Loop 任务" : "新建任务"}
      onClose={onClose ?? (() => {})}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button type="submit" form="new-goal-form" disabled={createGoal.isPending}>
            {createGoal.isPending
              ? "创建中…"
              : loopMode
                ? loopSuiteReady
                  ? "发起训练"
                  : "先配置评测集"
                : "创建"}
          </Button>
        </>
      }
    >
      <form id="new-goal-form" onSubmit={handleSubmit} className="space-y-4">
        {fields}
      </form>
    </Dialog>
  );
}
