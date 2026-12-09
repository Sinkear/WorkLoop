"use client";

// Phase E 评测集页：一个 suite 就是一个版本。冻结前可加用例/改评分点，
// 冻结后服务端拒绝一切写入（改内容 = 开 v+1）。
//
// 评测角色是平台全局内置的执行器/判读者/提案者，本页不再要求用户先挑三个
// agent；只检查这些内置角色绑定的运行时是否可用。版面也不再做左右主从：
// 一个评测集选择器 + 单版本详情（版本切换在标题旁），用例、提案、运行记录
// 按执行顺序往下排，避免「版本列表」和「用例」同时争注意力。

import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "next/navigation";
import { useQueryClient } from "@tanstack/react-query";
import Link from "next/link";
import {
  AlertTriangle,
  ArrowUpRight,
  CheckCircle2,
  ListChecks,
  Loader2,
  Play,
  Plus,
  Search,
  Snowflake,
  Sparkles,
} from "lucide-react";
import {
  Button,
  Dialog,
  Empty,
  Field,
  PageBody,
  PageHeader,
  SectionCard,
  Skeleton,
  StatStrip,
  inputCls,
} from "@/components/ui";
import {
  useAddEvalCase,
  useBlueprint,
  useBlueprints,
  useCreateEvalSuite,
  useDomains,
  useEvalJob,
  useEvalJobs,
  useEvalRuns,
  useEvalSuite,
  useEvalSuites,
  useEvalTrainingStatus,
  useFreezeEvalSuite,
  useGenerateEvalCases,
  useProposeEvalPatch,
  useRuntimes,
  useSquadProjects,
  useSquads,
  useValidateEvalCase,
  waitEvalJob,
} from "@/lib/queries";
import {
  evalJobElapsed,
  evalJobNotice,
  evalJobStageLabel,
  isTerminalEvalJobState,
} from "@/lib/eval-jobs";
import { LoopTabs } from "@/components/loop-tabs";
import { cn, relTime } from "@/lib/utils";
import type {
  Blueprint,
  Domain,
  EvalCase,
  EvalCaseAuthorResult,
  EvalJob,
  EvalJobAccepted,
  EvalRun,
  EvalSuite,
  EvalTrainingStatus,
  Runtime,
  Squad,
  StagedPatch,
} from "@/lib/types";

const SUITE_STATUS: Record<string, { label: string; tone: Tone }> = {
  draft: { label: "草稿", tone: "neutral" },
  frozen: { label: "已冻结", tone: "info" },
  retired: { label: "已退役", tone: "muted" },
};

const CASE_STATUS: Record<string, { label: string; tone: Tone }> = {
  draft: { label: "未校验", tone: "neutral" },
  validated: { label: "已校验", tone: "ok" },
  rejected: { label: "校验未过", tone: "bad" },
};

const RUN_STATUS: Record<string, { label: string; tone: Tone }> = {
  pass: { label: "通过", tone: "ok" },
  fail: { label: "不通过", tone: "bad" },
  error: { label: "出错", tone: "warn" },
};

type Tone = "neutral" | "muted" | "ok" | "info" | "warn" | "bad" | "accent";

const TONE_CLS: Record<Tone, string> = {
  neutral: "border-line bg-surface-2 text-ink-2",
  muted: "border-line bg-surface-2 text-ink-3",
  ok: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300",
  info: "border-sky-500/30 bg-sky-500/10 text-sky-300",
  warn: "border-amber-500/30 bg-amber-500/10 text-amber-300",
  bad: "border-red-500/30 bg-red-500/10 text-red-300",
  accent: "border-accent/40 bg-accent/10 text-accent",
};

// 一处定义、全页复用：状态都走「圆角小标签 + 描边」，不再用裸文字当状态。
function Pill({
  tone = "neutral",
  mono,
  children,
  className,
}: {
  tone?: Tone;
  mono?: boolean;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <span
      className={cn(
        "inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[11px] font-medium leading-4",
        mono && "font-mono",
        TONE_CLS[tone],
        className,
      )}
    >
      {children}
    </span>
  );
}

function StatusPill({
  map,
  status,
}: {
  map: Record<string, { label: string; tone: Tone }>;
  status: string;
}) {
  const s = map[status] ?? { label: status, tone: "muted" as Tone };
  return <Pill tone={s.tone}>{s.label}</Pill>;
}

function ErrorNote({ error }: { error: unknown }) {
  if (!error) return null;
  return (
    <p className="flex items-start gap-1.5 text-sm text-red-300">
      <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
      <span className="min-w-0 break-words">{(error as Error).message}</span>
    </p>
  );
}

function Mono({
  children,
  className,
  title,
}: {
  children: React.ReactNode;
  className?: string;
  title?: string;
}) {
  return (
    <code
      title={title}
      className={cn(
        "rounded border border-line bg-surface-2 px-1.5 py-0.5 font-mono text-[11px] text-ink-2",
        className,
      )}
    >
      {children}
    </code>
  );
}

function shortId(id: string) {
  return id ? `${id.slice(0, 8)}…` : "—";
}

// ── 新建评测集：小队 → 工作流 → 钉住版本 → 执行项目 ──
function CreateSuiteDialog({
  initialSquadId,
  onClose,
  onCreated,
}: {
  initialSquadId?: string;
  onClose: () => void;
  onCreated: (suite: EvalSuite) => void;
}) {
  const squads = useSquads();
  const domains = useDomains();
  const blueprints = useBlueprints();
  const [squadId, setSquadId] = useState(initialSquadId ?? "");
  const [workflowId, setWorkflowId] = useState("");
  const [versionId, setVersionId] = useState("");
  const [projectId, setDomainId] = useState("");
  const [source, setSource] = useState<"conversation" | "history">("conversation");
  const create = useCreateEvalSuite();
  const projects = useSquadProjects(squadId || undefined);
  const workflow = useBlueprint(workflowId);

  const squadList = squads.data ?? [];
  const workflows = useMemo(
    () => (blueprints.data ?? []).filter((b) => b.squad_id === squadId),
    [blueprints.data, squadId],
  );
  const published = useMemo(
    () =>
      (workflow.data?.versions ?? [])
        .filter((v) => v.status === "published")
        .slice()
        .sort((a, b) => b.version - a.version),
    [workflow.data],
  );
  const projectIds = useMemo(
    () => new Set((projects.data ?? []).map((p) => p.project_id)),
    [projects.data],
  );
  const projectOptions = useMemo(
    () =>
      projectIds.size
        ? (domains.data ?? []).filter((d) => projectIds.has(d.id))
        : (domains.data ?? []),
    [domains.data, projectIds],
  );

  useEffect(() => {
    if (!squadId && squadList.length) setSquadId(initialSquadId || squadList[0].id);
  }, [initialSquadId, squadId, squadList]);

  useEffect(() => {
    if (!workflowId && workflows.length) setWorkflowId(workflows[0].id);
  }, [workflowId, workflows]);

  useEffect(() => {
    if (!published.length) {
      if (versionId) setVersionId("");
      return;
    }
    if (!published.some((v) => v.id === versionId)) setVersionId(published[0].id);
  }, [published, versionId]);

  useEffect(() => {
    if (!squadId || !projects.isFetched || projectId) return;
    if ((projects.data?.length ?? 0) === 1) setDomainId(projects.data![0].project_id);
  }, [projectId, projects.data, projects.isFetched, squadId]);

  const chooseSquad = (id: string) => {
    setSquadId(id);
    setWorkflowId("");
    setVersionId("");
    setDomainId("");
  };

  const noSquads = squads.isFetched && squadList.length === 0;
  const noWorkflows = !!squadId && blueprints.isFetched && workflows.length === 0;
  const noPublished = !!workflowId && workflow.isFetched && published.length === 0;

  return (
    <Dialog
      title="新建评测集"
      onClose={onClose}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button
            disabled={!squadId || !workflowId || !versionId || !projectId || create.isPending || noSquads}
            onClick={() =>
              create.mutate(
                {
                  project_id: projectId,
                  squad_id: squadId,
                  blueprint_version_id: versionId,
                  source,
                },
                { onSuccess: onCreated },
              )
            }
          >
            {create.isPending ? "创建中…" : "创建评测集"}
          </Button>
        </>
      }
    >
      <p className="text-sm leading-relaxed text-ink-2">
        评测集跟着<b>小队</b>和<b>工作流</b>走：先选小队，再钉住该队一个已发布的工作流版本。冻结后内容不可改，要改就开下一个版本。
      </p>

      {noSquads ? (
        <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 p-4">
          <p className="text-sm font-medium text-amber-200">还没有小队</p>
          <p className="mt-1 text-xs leading-relaxed text-amber-200/80">
            评测集必须归属一支小队。先创建小队并添加执行成员，再回来建评测集。
          </p>
          <Link href="/squads" className="mt-3 inline-flex items-center gap-1 text-xs text-amber-200 hover:text-amber-100">
            去小队页
            <ArrowUpRight className="h-3 w-3" />
          </Link>
        </div>
      ) : (
        <>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="小队" hint="评测集绑定到这支小队，后续按小队聚合查看。">
              <select className={inputCls} value={squadId} onChange={(e) => chooseSquad(e.target.value)}>
                <option value="">选择小队…</option>
                {squadList.map((sq) => (
                  <option key={sq.id} value={sq.id}>
                    {sq.name}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="工作流" hint="只能选本队工作流；版本必须已发布。">
              <select
                className={inputCls}
                value={workflowId}
                onChange={(e) => {
                  setWorkflowId(e.target.value);
                  setVersionId("");
                }}
                disabled={!squadId}
              >
                <option value="">{squadId ? "选择工作流…" : "先选小队"}</option>
                {workflows.map((b) => (
                  <option key={b.id} value={b.id}>
                    {b.name}
                    {b.latest_version_id ? "" : "（无已发布版本）"}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="钉住版本" hint="同题实验只比较这个版本及其候选补丁。">
              <select
                className={inputCls}
                value={versionId}
                onChange={(e) => setVersionId(e.target.value)}
                disabled={!workflowId || published.length === 0}
              >
                <option value="">
                  {workflow.isLoading ? "读取版本…" : published.length ? "选择版本…" : "没有已发布版本"}
                </option>
                {published.map((v) => (
                  <option key={v.id} value={v.id}>
                    v{v.version} · {v.id.slice(0, 8)}
                  </option>
                ))}
              </select>
            </Field>
            <Field
              label="执行项目"
              hint={
                (projects.data?.length ?? 0) === 1
                  ? "小队只有一个项目，已自动带入。"
                  : (projects.data?.length ?? 0) === 0
                    ? "小队还没加入项目；先选一个执行环境，建议随后把小队加入该项目。"
                    : "小队关联多个项目，请选择本次评测在哪个项目执行。"
              }
            >
              <select className={inputCls} value={projectId} onChange={(e) => setDomainId(e.target.value)}>
                <option value="">选择项目…</option>
                {projectOptions.map((d) => (
                  <option key={d.id} value={d.id}>
                    {d.name}
                  </option>
                ))}
              </select>
            </Field>
          </div>

          {noWorkflows ? (
            <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs leading-relaxed text-amber-200">
              这支小队还没有工作流。评测集需要钉住一个工作流版本。
              <Link
                href={`/workflows/new?squad=${encodeURIComponent(squadId)}`}
                className="ml-2 inline-flex items-center gap-1 underline underline-offset-2"
              >
                新建工作流
                <ArrowUpRight className="h-3 w-3" />
              </Link>
            </div>
          ) : null}
          {noPublished ? (
            <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs leading-relaxed text-amber-200">
              这个工作流还没有已发布版本。先发布一个版本，评测才能钉住可复现的基线。
              <Link
                href={`/workflows/${encodeURIComponent(workflowId)}`}
                className="ml-2 inline-flex items-center gap-1 underline underline-offset-2"
              >
                打开工作流
                <ArrowUpRight className="h-3 w-3" />
              </Link>
            </div>
          ) : null}

          <Field label="来源" hint="对话式生成读工作流与历史对话；历史反向生成从已通过的任务抽题。">
            <select
              className={inputCls}
              value={source}
              onChange={(e) => setSource(e.target.value as "conversation" | "history")}
            >
              <option value="conversation">对话式生成</option>
              <option value="history">历史任务反向生成</option>
            </select>
          </Field>

          <div className="rounded-lg border border-line bg-surface-2/50 px-3.5 py-2.5 text-xs text-ink-3">
            {squadList.find((s) => s.id === squadId)?.name || "未选小队"}
            {" · "}
            {workflows.find((b) => b.id === workflowId)?.name || "未选工作流"}
            {" · "}
            {published.find((v) => v.id === versionId) ? `v${published.find((v) => v.id === versionId)!.version}` : "未选版本"}
            {" · "}
            {domains.data?.find((d) => d.id === projectId)?.name || "未选项目"}
          </div>
        </>
      )}
      <ErrorNote error={create.error} />
    </Dialog>
  );
}

// ── 新增用例 ──
function NewCaseForm({ suite, onDone }: { suite: EvalSuite; onDone: () => void }) {
  const [title, setTitle] = useState("");
  const [prompt, setPrompt] = useState("");
  const [pointText, setPointText] = useState("");
  const [ruleRef, setRuleRef] = useState("rule:nonempty");
  const add = useAddEvalCase();

  return (
    <div className="grid gap-3 p-4">
      <p className="text-xs leading-relaxed text-ink-3">
        用例 = 问题描述（执行者唯一能看到的东西）+ 评分点（执行者看不到）。评分点先由确定性规则判；规则判不了的部分才交给 judge。
      </p>
      <Field label="用例标题">
        <input className={inputCls} value={title} onChange={(e) => setTitle(e.target.value)} />
      </Field>
      <Field label="问题描述" hint="执行者只拿到这段文字 + 附件，拿不到评分点（A7）。">
        <textarea className={inputCls} rows={4} value={prompt} onChange={(e) => setPrompt(e.target.value)} />
      </Field>
      <div className="grid gap-3 sm:grid-cols-[1fr_260px]">
        <Field label="评分点（mandatory functional）">
          <input className={inputCls} value={pointText} onChange={(e) => setPointText(e.target.value)} />
        </Field>
        <Field label="规则" hint="闭集：rule:nonempty / contains= / absent= / regex=">
          <input className={inputCls} value={ruleRef} onChange={(e) => setRuleRef(e.target.value)} />
        </Field>
      </div>
      <ErrorNote error={add.error} />
      <div className="flex items-center gap-2">
        <Button
          disabled={!title || !prompt || !pointText || add.isPending || suite.status !== "draft"}
          onClick={() =>
            add.mutate(
              {
                suiteId: suite.id,
                body: {
                  title,
                  prompt,
                  points: [
                    {
                      kind: "functional",
                      text: pointText,
                      mandatory: true,
                      check_kind: "rule",
                      check_ref: ruleRef,
                      evidence_hint: "产物",
                    },
                  ],
                },
              },
              { onSuccess: () => onDone() },
            )
          }
        >
          加用例
        </Button>
        <Button variant="ghost" onClick={onDone}>
          收起
        </Button>
      </div>
    </div>
  );
}

// ── Agent 生成用例：人给方向，agent 出草稿 ──
function GenerateCasesForm({
  suite,
  authorReady,
  job,
  onSubmitted,
}: {
  suite: EvalSuite;
  authorReady: boolean;
  job?: EvalJob;
  onSubmitted: (jobId: string) => void;
}) {
  const generate = useGenerateEvalCases();
  const [direction, setDirection] = useState("");
  const [count, setCount] = useState("8");
  const n = Number(count);
  const countOK = Number.isInteger(n) && n >= 1 && n <= 12;
  const presets = [
    "只改执行流程，不改对外接口和现有测试；覆盖正常路径与至少一个边界输入。",
    "重点覆盖失败恢复：工具报错、超时、重复执行时仍要给出可验收产物。",
    "先保证通过率，再看能否减少重复工具调用和无关上下文。",
  ];

  const running = !!job && !isTerminalEvalJobState(job.state);
  const result = job?.state === "done" ? (job.result as EvalCaseAuthorResult | undefined) : undefined;
  const notice = evalJobNotice(job);

  return (
    <div className="grid gap-3 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <p className="text-sm font-medium text-ink">让 agent 按方向生成用例</p>
          <p className="mt-1 max-w-2xl text-xs leading-relaxed text-ink-3">
            人只给方向（测什么、别改什么、哪些算边界），agent 负责拆成可执行问题与评分点。生成的是
            <b className="text-ink-2"> 未校验草稿 </b>，仍需逐条双向校验、人工冻结。
          </p>
        </div>
        <Pill tone={authorReady ? "ok" : "warn"}>
          {authorReady ? "内置提案者已就绪" : "等待运行时"}
        </Pill>
      </div>

      {!authorReady ? (
        <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs leading-relaxed text-amber-200">
          内置提案者还没有可用运行时。先按页面上方的提示配置运行时；角色是平台全局身份，不需要在这里另选 agent。
        </div>
      ) : null}

      <Field label="开发者方向（必填）" hint="越具体越好：目标、禁区、边界、验收口径。">
        <textarea
          className={inputCls}
          rows={4}
          value={direction}
          onChange={(e) => setDirection(e.target.value)}
          placeholder="例如：只改执行流程，不改接口；覆盖首次成功、工具失败后重试、空输入三种情况；产物必须包含验证命令和结果。"
        />
      </Field>
      <div className="flex flex-wrap gap-1.5">
        {presets.map((preset) => (
          <button
            key={preset}
            type="button"
            onClick={() => setDirection(preset)}
            title={preset}
            className="rounded-md border border-line bg-surface-2/60 px-2 py-1 text-left text-[10px] leading-relaxed text-ink-3 transition-colors hover:border-accent/40 hover:text-ink-2"
          >
            {preset.slice(0, 18)}…
          </button>
        ))}
      </div>
      <div className="grid gap-3 sm:grid-cols-2">
        <Field
          label="生成数量"
          hint="建议 ≥8：3 条冒烟 + 5 条配对，少于 8 可能跑不满全量配对。"
        >
          <input
            type="number"
            min={1}
            max={12}
            className={inputCls}
            value={count}
            onChange={(e) => setCount(e.target.value)}
          />
        </Field>
        <div className="rounded-lg border border-line bg-surface-2/45 px-3 py-2 text-[11px] leading-relaxed text-ink-3">
          出题只服从上面的开发者方向，不继承 Loop 轮次方向。轮次方向属于执行、判读与提案，不会变成对评测集的额外要求。
        </div>
      </div>

      {notice ? (
        <p className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-amber-200">
          {notice}
        </p>
      ) : null}
      <ErrorNote error={generate.error ?? job?.error} />
      {result ? (
        <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/10 p-3">
          <p className="flex items-center gap-1.5 text-sm font-medium text-emerald-300">
            <CheckCircle2 className="h-3.5 w-3.5" />
            已生成 {result.cases?.length ?? 0} 条草稿
          </p>
          <p className="mt-1.5 text-xs leading-relaxed text-ink-2">{result.summary}</p>
          <p className="mt-1 text-[10px] leading-relaxed text-emerald-200/80">
            下一步：在下面逐条点「双向校验」，或点「校验全部草稿」。
          </p>
        </div>
      ) : null}
      <div className="flex items-center gap-2">
        <Button
          disabled={!authorReady || !direction.trim() || !countOK || generate.isPending || running}
          onClick={() =>
            generate.mutate(
              {
                suiteId: suite.id,
                body: {
                  direction: direction.trim(),
                  count: n,
                },
              },
              { onSuccess: (accepted: EvalJobAccepted) => onSubmitted(accepted.job_id) },
            )
          }
        >
          <Sparkles className="h-3.5 w-3.5" />
          {running
            ? "后台生成中…"
            : generate.isPending
              ? "提交中…"
              : `生成 ${countOK ? n : "?"} 条草稿`}
        </Button>
        {!countOK ? <span className="text-xs text-amber-300">数量需在 1–12 之间</span> : null}
      </div>
    </div>
  );
}

// ── 用例列表 ──
function CaseRow({
  c,
  canValidate,
  validating,
  onValidate,
}: {
  c: EvalCase;
  canValidate: boolean;
  validating: boolean;
  onValidate: () => void;
}) {
  return (
    <div className="px-4 py-3.5">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium text-ink">{c.title}</span>
        <StatusPill map={CASE_STATUS} status={c.status} />
        {c.smoke && <Pill tone="accent">smoke</Pill>}
        {c.holdout && <Pill tone="warn">holdout</Pill>}
        <span className="ml-auto font-mono text-[10px] text-ink-3">{shortId(c.id)}</span>
        {canValidate && c.status !== "validated" ? (
          <Button
            variant="outline"
            className="h-7 px-2 text-[11px]"
            disabled={validating}
            onClick={onValidate}
          >
            {validating ? "校验中…" : c.status === "rejected" ? "重新校验" : "双向校验"}
          </Button>
        ) : null}
      </div>
      <p className="mt-1.5 line-clamp-2 text-sm leading-relaxed text-ink-2">{c.prompt}</p>
      <ul className="mt-2.5 space-y-1.5">
        {c.points.map((p) => (
          <li key={p.id} className="flex flex-wrap items-center gap-2 text-sm">
            <Pill tone="muted" mono>
              {p.kind}
            </Pill>
            <span className="min-w-0 text-ink-2">{p.text}</span>
            {p.check_ref ? (
              <Mono>{p.check_ref}</Mono>
            ) : (
              <Pill tone="muted" mono>
                {p.check_kind}
              </Pill>
            )}
            {p.mandatory && (
              <span className="text-[11px] font-medium text-red-300" title="mandatory 点任一不通过则整轮不采纳">
                mandatory
              </span>
            )}
          </li>
        ))}
      </ul>
      {c.status === "rejected" && c.validation_json ? (
        <details className="group mt-2.5">
          <summary className="cursor-pointer select-none text-xs text-amber-300 hover:text-amber-200">
            查看双向校验结果（参考实现未过，或劣化变体也没挂）
          </summary>
          <pre className="mt-2 max-h-40 overflow-auto rounded-lg border border-line bg-surface-2 p-2.5 font-mono text-[11px] leading-relaxed text-ink-2">
            {c.validation_json}
          </pre>
        </details>
      ) : null}
    </div>
  );
}

// ── 提案 ──
function ProposeForm({
  suite,
  proposerReady,
}: {
  suite: EvalSuite;
  proposerReady: boolean;
}) {
  const [base, setBase] = useState(suite.blueprint_version_id);
  const propose = useProposeEvalPatch();
  const qc = useQueryClient();
  const [jobId, setJobId] = useState<string | undefined>();
  const job = useEvalJob(jobId);

  useEffect(() => {
    if (job.data?.state === "done") {
      qc.invalidateQueries({ queryKey: ["eval-runs"] });
    }
  }, [job.data?.state, qc]);

  const running = !!job.data && !isTerminalEvalJobState(job.data.state);
  const staged = job.data?.state === "done" ? (job.data.result as StagedPatch | undefined) : undefined;
  const notice = evalJobNotice(job.data);

  return (
    <div className="grid gap-3 p-4">
      <p className="text-sm leading-relaxed text-ink-2">
        提案者只能交「闭枚举 op + 预期效果 + 重测计划」；平台做 V1–V6 与 V7 校验后落成草稿版本，发布仍归人。
      </p>
      <p className="rounded-lg border border-line bg-surface-2/45 px-3 py-2 text-[11px] leading-relaxed text-ink-3">
        提案者会自动读取最近一轮 Loop 任务的方向，不需要也不应该在评测集上重新选择。评测集只负责固定题目与判据。
      </p>
      {!proposerReady ? (
        <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs leading-relaxed text-amber-200">
          内置提案者还没有可用运行时。先在页面上方提示里配置运行时，再让 agent 提案。
        </div>
      ) : null}
      <div className="flex flex-wrap items-end gap-3">
        <div className="min-w-[280px] flex-1">
          <Field label="基线版本 id" hint="默认取套件所钉版本；换基线会被 400 拒绝，因为评测集只对钉住的那个版本负责。">
            <input className={inputCls} value={base} onChange={(e) => setBase(e.target.value)} />
          </Field>
        </div>
        <Button
          disabled={!base || !proposerReady || propose.isPending || running}
          onClick={() =>
            propose.mutate(
              { suiteId: suite.id, baseVersionId: base },
              { onSuccess: (accepted: EvalJobAccepted) => setJobId(accepted.job_id) },
            )
          }
        >
          <Sparkles className="h-3.5 w-3.5" />
          {running ? "后台提案中…" : propose.isPending ? "提交中…" : "让 agent 提案"}
        </Button>
      </div>
      {jobId ? (
        <div className="rounded-lg border border-line bg-surface-2/45 px-3 py-2 text-[11px] leading-relaxed text-ink-3">
          {running ? (
            <p>
              已在后台提案 · 已运行{" "}
              {evalJobElapsed(job.data?.elapsed_ms)} · 阶段{" "}
              <span className="font-mono">{evalJobStageLabel(job.data?.stage)}</span>。
              <b className="text-ink-2"> 可以离开此页</b>，回来会接着显示结果。
            </p>
          ) : (
            <p>
              任务已结束（job <span className="font-mono">{shortId(jobId)}</span>）。
            </p>
          )}
        </div>
      ) : null}
      {notice ? (
        <p className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-amber-200">
          {notice}
        </p>
      ) : null}
      <ErrorNote error={propose.error ?? job.error} />
      {staged && (
        <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/10 p-3">
          <p className="flex items-center gap-1.5 text-sm font-medium text-emerald-300">
            <CheckCircle2 className="h-3.5 w-3.5" />
            已落成草稿版本 <span className="font-mono text-[11px]">{shortId(staged.version_id)}</span>
          </p>
          <p className="mt-1.5 text-sm text-ink-2">预期效果：{staged.expected_effect}</p>
          <p className="mt-1 text-sm text-ink-2">重测计划：{staged.retest_plan}</p>
        </div>
      )}
    </div>
  );
}

// ── 运行记录 ──
function RunsTable({ runs, cases }: { runs: EvalRun[]; cases: EvalCase[] }) {
  const titleOf = (id: string) => cases.find((c) => c.id === id)?.title ?? shortId(id);
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <thead>
          <tr className="border-b border-line text-left font-mono text-[10px] uppercase tracking-[0.12em] text-ink-3">
            <th className="px-4 py-2 font-normal">用例</th>
            <th className="px-4 py-2 font-normal">阶段</th>
            <th className="px-4 py-2 font-normal">版本</th>
            <th className="px-4 py-2 font-normal">结果</th>
            <th className="px-4 py-2 text-right font-normal">成本</th>
            <th className="px-4 py-2 text-right font-normal">时间</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-line">
          {runs.map((r) => (
            <tr key={r.id} className="transition-colors hover:bg-surface-2/50">
              <td className="px-4 py-2.5 text-ink-2">{titleOf(r.case_id)}</td>
              <td className="px-4 py-2.5">
                <Pill tone={r.phase === "smoke" ? "warn" : "neutral"} mono>
                  {r.phase}
                </Pill>
              </td>
              <td className="px-4 py-2.5 font-mono text-[11px] text-ink-3">{shortId(r.blueprint_version_id)}</td>
              <td className="px-4 py-2.5">
                <StatusPill map={RUN_STATUS} status={r.status} />
              </td>
              <td className="px-4 py-2.5 text-right font-mono text-[11px] text-ink-3">${r.cost_usd.toFixed(2)}</td>
              <td className="px-4 py-2.5 text-right font-mono text-[11px] text-ink-3">
                {new Date(r.created_at).toLocaleTimeString("zh-CN", { hour12: false })}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// ── Agent 生成进度：详情层常驻，离开页面再回来也能接着看 ──
function GenerationJobBanner({ job, onOpen }: { job: EvalJob; onOpen: () => void }) {
  const running = !isTerminalEvalJobState(job.state);
  const result = job.state === "done" ? (job.result as EvalCaseAuthorResult | undefined) : undefined;
  const written = result?.cases?.length ?? 0;
  const notice = evalJobNotice(job);
  return (
    <div className="border-b border-line px-4 py-3">
      <div className="flex flex-wrap items-start gap-3">
        <span
          className={cn(
            "mt-0.5 flex h-8 w-8 shrink-0 items-center justify-center rounded-lg",
            running
              ? "bg-accent/10 text-accent"
              : job.state === "done"
                ? "bg-emerald-500/10 text-emerald-300"
                : "bg-amber-500/10 text-amber-300",
          )}
        >
          {running ? (
            <Loader2 className="h-4 w-4 animate-spin" />
          ) : job.state === "done" ? (
            <CheckCircle2 className="h-4 w-4" />
          ) : (
            <AlertTriangle className="h-4 w-4" />
          )}
        </span>
        <div className="min-w-0 flex-1">
          <p className="text-sm font-medium text-ink">
            {running
              ? "Agent 正在后台生成用例"
              : job.state === "done"
                ? `已生成 ${written} 条用例草稿`
                : "生成任务已结束"}
          </p>
          <p className="mt-0.5 text-xs leading-relaxed text-ink-3">
            {running
              ? `${evalJobStageLabel(job.stage)} · 已运行 ${evalJobElapsed(job.elapsed_ms)}。可以离开此页，回来仍会显示进度。`
              : job.state === "done"
                ? "草稿已写入当前版本，下面已刷新。下一步逐条双向校验，全部通过后再冻结。"
                : notice || "任务没有完成，展开生成面板可查看原因并重新提交。"}
          </p>
        </div>
        <Button variant="outline" className="h-7 px-2 text-[11px]" onClick={onOpen}>
          {running ? "查看生成" : "打开生成面板"}
        </Button>
      </div>
      {running && notice ? (
        <p className="mt-2 text-[11px] leading-relaxed text-amber-300">{notice}</p>
      ) : null}
    </div>
  );
}

// ── 版本详情 ──
function SuiteDetail({
  suiteId,
  versions,
  onSelectVersion,
  squadName,
  workflowName,
  domainName,
  proposerReady,
  runtimeReady,
}: {
  suiteId: string;
  versions: EvalSuite[];
  onSelectVersion: (suiteId: string) => void;
  squadName?: string;
  workflowName?: string;
  domainName?: string;
  proposerReady: boolean;
  runtimeReady: boolean;
}) {
  const { data, isLoading } = useEvalSuite(suiteId);
  const runs = useEvalRuns(suiteId);
  const freeze = useFreezeEvalSuite();
  const validateCase = useValidateEvalCase();
  const qc = useQueryClient();
  // 单条校验也是一个 job：提交拿 job_id，轮询到终态再刷新用例状态。
  const [validatingCaseId, setValidatingCaseId] = useState<string | undefined>();
  const [validationJobId, setValidationJobId] = useState<string | undefined>();
  const validation = useEvalJob(validationJobId);
  // Agent 生成用例的 job 挂在详情层而不是表单里：收起表单、切页再回来时，
  // 只要服务端还在跑，页面顶部仍能看到进度。
  const generateJobs = useEvalJobs(suiteId, "generate_cases");
  const [generateJobId, setGenerateJobId] = useState<string | undefined>();
  useEffect(() => {
    if (generateJobId) return;
    const candidate = generateJobs.data?.[0];
    if (!candidate) return;
    const active = !isTerminalEvalJobState(candidate.state);
    const justFinished =
      candidate.state === "done" && Date.now() - Date.parse(candidate.updated_at) < 10 * 60 * 1000;
    if (active || justFinished) setGenerateJobId(candidate.id);
  }, [generateJobs.data, generateJobId]);
  const generateJob = useEvalJob(generateJobId);
  const generateRunning = !!generateJob.data && !isTerminalEvalJobState(generateJob.data.state);
  useEffect(() => {
    if (!generateJob.data || !isTerminalEvalJobState(generateJob.data.state)) return;
    qc.invalidateQueries({ queryKey: ["eval-suite", suiteId] });
    qc.invalidateQueries({ queryKey: ["eval-suites"] });
  }, [generateJob.data?.id, generateJob.data?.state, qc, suiteId]);
  const submitGenerateJob = (jobId: string) => {
    setGenerateJobId(jobId);
    qc.invalidateQueries({ queryKey: ["eval-jobs", suiteId, "generate_cases"] });
  };

  // 校验任务到终态：用例状态（validated/rejected）已在库里变了，刷新详情；
  // 同时清掉行上的「校验中」，避免按钮一直转。
  useEffect(() => {
    if (validation.data && isTerminalEvalJobState(validation.data.state)) {
      setValidatingCaseId(undefined);
      qc.invalidateQueries({ queryKey: ["eval-suite", suiteId] });
      qc.invalidateQueries({ queryKey: ["eval-suites"] });
      qc.invalidateQueries({ queryKey: ["eval-runs", suiteId] });
    }
  }, [validation.data, qc, suiteId]);

  const [adding, setAdding] = useState(false);
  const [generating, setGenerating] = useState(false);
  const [batch, setBatch] = useState<{
    running: boolean;
    done: number;
    total: number;
    failed: number;
    error: string;
  } | null>(null);
  const frozen = data?.suite.status !== "draft";

  if (isLoading || !data) {
    return (
      <SectionCard title="版本详情">
        <div className="grid gap-3 p-4">
          <Skeleton className="h-5 w-40" />
          <Skeleton className="h-3 w-full" />
          <Skeleton className="h-3 w-3/4" />
        </div>
      </SectionCard>
    );
  }

  // 服务端契约是数组，但旧 daemon / 代理出错时会回一个对象；这里不信任形状。
  const { suite } = data;
  const cases = Array.isArray(data.cases) ? data.cases : [];
  const runList = Array.isArray(runs.data) ? runs.data : [];
  const validatedCount = cases.filter((c) => c.status === "validated").length;
  const rejectedCount = cases.filter((c) => c.status === "rejected").length;
  const draftCount = cases.filter((c) => c.status === "draft").length;
  const pendingValidation = cases.filter((c) => c.status !== "validated");
  const hasMandatoryFunctional = cases.some(
    (c) =>
      c.status === "validated" &&
      c.points?.some((p) => p.mandatory && p.kind === "functional"),
  );
  const freezeBlocker =
    suite.status !== "draft"
      ? ""
      : validatedCount === 0
        ? "至少要有 1 条已通过双向校验的用例"
        : !hasMandatoryFunctional
          ? "至少要有 1 条已校验用例带 mandatory functional 评分点"
          : "";

  // 批量校验串行：每个用例提交一个 job 并等它到终态，才知道这次校验是否
  // 未过。并发提交会把同一 suite 的并发校验堆在服务端，而 UI 也不需要。
  const validateAll = async () => {
    if (!runtimeReady || !pendingValidation.length || batch?.running) return;
    let failed = 0;
    setBatch({ running: true, done: 0, total: pendingValidation.length, failed: 0, error: "" });
    for (let i = 0; i < pendingValidation.length; i++) {
      const c = pendingValidation[i];
      try {
        const accepted = await validateCase.mutateAsync({ caseId: c.id, suiteId: suite.id });
        const done = await waitEvalJob(accepted.job_id);
        if (done.state !== "done") {
          throw new Error(evalJobNotice(done) || `校验任务以 ${done.state} 结束`);
        }
        const payload = done.result as { failures?: { reason: string }[] } | undefined;
        if (payload?.failures?.length) failed++;
      } catch (error) {
        setBatch({
          running: false,
          done: i,
          total: pendingValidation.length,
          failed,
          error: (error as Error).message,
        });
        return;
      }
      setBatch({
        running: i + 1 < pendingValidation.length,
        done: i + 1,
        total: pendingValidation.length,
        failed,
        error: "",
      });
    }
    // 批量提交的每个 job 都在服务端落了结果，列表状态已经变了 —— 统一刷新。
    qc.invalidateQueries({ queryKey: ["eval-suite", suite.id] });
    qc.invalidateQueries({ queryKey: ["eval-suites"] });
    qc.invalidateQueries({ queryKey: ["eval-runs", suite.id] });
  };

  return (
    <div className="grid gap-5">
      <SectionCard
        title={`${workflowName || suite.blueprint_id || "工作流"} · v${suite.version}`}
        action={
          <div className="flex flex-wrap items-center gap-2">
            {versions.length > 1 ? (
              <select
                className={cn(inputCls, "h-8 w-44 cursor-pointer text-xs")}
                value={suite.id}
                onChange={(e) => onSelectVersion(e.target.value)}
                title="切换同一小队与工作流下的其他版本"
              >
                {versions.map((v) => (
                  <option key={v.id} value={v.id}>
                    v{v.version} · {SUITE_STATUS[v.status]?.label ?? v.status}
                  </option>
                ))}
              </select>
            ) : (
              <Pill tone="neutral" mono>
                v{suite.version}
              </Pill>
            )}
            {suite.status === "draft" ? (
              <Button
                disabled={freeze.isPending || !!freezeBlocker}
                title={freezeBlocker || "锁定当前用例和评分点，作为后续 Loop 轮次的固定评测基线"}
                onClick={() => freeze.mutate(suite.id)}
                className="gap-1.5"
              >
                <Snowflake className="h-3.5 w-3.5" />
                {freezeBlocker ? "尚不能冻结" : "冻结此版本"}
              </Button>
            ) : (
              <Pill tone="info">
                <Snowflake className="h-3 w-3" />
                已冻结 · 内容不可再改
              </Pill>
            )}
          </div>
        }
      >
        <div className="grid gap-4 p-4">
          <div className="flex flex-wrap items-center gap-x-6 gap-y-2 text-sm">
            <span className="inline-flex min-w-0 items-center gap-1.5">
              <span className="text-xs text-ink-3">小队</span>
              <span className="truncate text-ink-2">{squadName || "未绑定小队"}</span>
            </span>
            <span className="inline-flex min-w-0 items-center gap-1.5">
              <span className="text-xs text-ink-3">工作流</span>
              {suite.blueprint_id ? (
                <Link
                  href={`/workflows/${suite.blueprint_id}`}
                  className="truncate text-ink-2 hover:text-accent"
                >
                  {workflowName || shortId(suite.blueprint_id)}
                </Link>
              ) : (
                <span className="text-ink-3">—</span>
              )}
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="text-xs text-ink-3">执行项目</span>
              <span className="truncate text-ink-2">{domainName || shortId(suite.project_id)}</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="text-xs text-ink-3">来源</span>
              <span className="text-ink-2">{suite.source === "history" ? "历史任务反向生成" : "对话式生成"}</span>
            </span>
            <span className="inline-flex items-center gap-1.5 text-xs text-ink-3">
              创建于 {relTime(suite.created_at)} · {suite.case_count} 条用例
            </span>
          </div>
          <details className="rounded-lg border border-line bg-surface-2/35 px-3 py-2 text-xs text-ink-3">
            <summary className="cursor-pointer select-none">版本与溯源信息</summary>
            <div className="mt-2 grid gap-2 sm:grid-cols-2">
              <span className="inline-flex min-w-0 items-center gap-2">
                <span>钉住版本</span>
                <Mono className="block max-w-full truncate" title={suite.blueprint_version_id || "未钉住版本"}>
                  {suite.blueprint_version_id ? `${suite.blueprint_version_id.slice(0, 12)}…` : "—"}
                </Mono>
              </span>
              <span className="inline-flex min-w-0 items-center gap-2">
                <span>内容指纹</span>
                {suite.content_hash ? (
                  <Mono>{suite.content_hash.slice(0, 12)}…</Mono>
                ) : (
                  <span>冻结时计算</span>
                )}
              </span>
            </div>
          </details>
          <div className="space-y-1.5 border-t border-line pt-3 text-xs leading-relaxed text-ink-3">
            <p>
              <b className="text-ink-2">冻结 = 锁定当前用例与评分点。</b>
              后续轮次只拿这一套同题比较；要改内容请开 v+1，历史运行记录留在旧版本上。跨版本分数不可直接比较。
            </p>
            {freezeBlocker ? (
              <p className="rounded-md border border-amber-500/30 bg-amber-500/10 px-2.5 py-2 text-amber-200">
                还不能冻结：{freezeBlocker}。
              </p>
            ) : null}
          </div>
          <ErrorNote error={freeze.error} />
        </div>
      </SectionCard>

      <SectionCard
        title="用例"
        count={cases.length}
        action={
          frozen ? (
            <span className="text-xs text-ink-3">要改用例请新建下一个版本</span>
          ) : (
            <span className="text-xs text-ink-3">草稿可编辑</span>
          )
        }
        desc={
          frozen
            ? undefined
            : "人给方向、agent 生草稿；双向校验通过且至少一条 mandatory functional 才能冻结"
        }
        descInBody={!frozen}
      >
        {generateJob.data ? (
          <GenerationJobBanner
            job={generateJob.data}
            onOpen={() => {
              setGenerating(true);
              setAdding(false);
            }}
          />
        ) : null}
        {!frozen ? (
          <div className="flex flex-wrap items-center gap-2 border-b border-line px-4 py-2.5">
            <Button
              variant="outline"
              disabled={!runtimeReady}
              title={runtimeReady ? undefined : "先给内置执行器/判读者/提案者配置运行时"}
              onClick={() => {
                setGenerating((v) => !v);
                setAdding(false);
              }}
              className="gap-1.5"
            >
              {generateRunning ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Sparkles className="h-3.5 w-3.5" />
              )}
              {generateRunning ? "生成中…" : generating ? "收起生成" : "生成用例"}
            </Button>
            <Button
              variant="outline"
              onClick={() => {
                setAdding((v) => !v);
                setGenerating(false);
              }}
              className="gap-1.5"
            >
              <Plus className="h-3.5 w-3.5" />
              手动新增
            </Button>
            <span className="text-[11px] text-ink-3">
              生成的是草稿；双向校验通过（参考实现必须过、劣化变体必须挂）后再冻结。
            </span>
          </div>
        ) : null}
        {generating && !frozen && (
          <GenerateCasesForm
            suite={suite}
            authorReady={proposerReady}
            job={generateJob.data}
            onSubmitted={submitGenerateJob}
          />
        )}
        {adding && !frozen && <NewCaseForm suite={suite} onDone={() => setAdding(false)} />}
        {!frozen && cases.length > 0 ? (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2 border-y border-line bg-surface-2/35 px-4 py-2 text-[11px] text-ink-3">
            <span>
              已校验 <b className="text-emerald-300">{validatedCount}</b>
            </span>
            <span>
              草稿 <b className="text-ink-2">{draftCount}</b>
            </span>
            <span>
              未过 <b className="text-red-300">{rejectedCount}</b>
            </span>
            {batch?.running ? (
              <span className="inline-flex items-center gap-1 text-accent">
                校验中 {batch.done}/{batch.total}
                {batch.failed ? ` · 未过 ${batch.failed}` : ""}
              </span>
            ) : null}
            <Button
              variant="outline"
              className="ml-auto h-7 px-2 text-[11px]"
              disabled={!runtimeReady || !pendingValidation.length || batch?.running}
              title={runtimeReady ? undefined : "先给内置角色配置运行时"}
              onClick={() => void validateAll()}
            >
              {batch?.running ? "批量校验中…" : `校验全部草稿（${pendingValidation.length}）`}
            </Button>
          </div>
        ) : null}
        {batch?.error ? (
          <p className="border-b border-line px-4 py-2 text-[11px] text-red-300">
            批量校验中断：{batch.error}
          </p>
        ) : null}
        <ErrorNote error={validateCase.error} />
        {validation.data && evalJobNotice(validation.data) ? (
          <p className="border-b border-line px-4 py-2 text-[11px] text-amber-200">
            {evalJobNotice(validation.data)}
          </p>
        ) : null}
        {cases.length === 0 ? (
          <Empty icon={<ListChecks className="h-5 w-5" />}>
            还没有用例。可以让 agent 按你写的方向生成一批草稿，再逐条双向校验；也可以手动新增。
            校验是双向的：参考实现必须过，劣化变体必须挂，冻结只收已校验用例。
          </Empty>
        ) : (
          <div className="divide-y divide-line">
            {cases.map((c) => (
              <CaseRow
                key={c.id}
                c={c}
                canValidate={!frozen && runtimeReady}
                validating={validatingCaseId === c.id}
                onValidate={() => {
                  setValidatingCaseId(c.id);
                  void validateCase.mutateAsync(
                    { caseId: c.id, suiteId: suite.id },
                    {
                      onSuccess: (accepted: EvalJobAccepted) => setValidationJobId(accepted.job_id),
                      onError: () => setValidatingCaseId(undefined),
                    },
                  );
                }}
              />
            ))}
          </div>
        )}
      </SectionCard>

      {suite.status === "frozen" && (
        <SectionCard title="提案" desc="agent 只提案，发布仍归人">
          <ProposeForm
            suite={suite}
            proposerReady={proposerReady}
          />
        </SectionCard>
      )}

      <SectionCard title="运行记录" count={runList.length} desc="smoke 只淘汰不排名，淘汰的候选不产生全量行">
        {runs.isLoading ? (
          <div className="grid gap-2 p-4">
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-8 w-full" />
            ))}
          </div>
        ) : runList.length === 0 ? (
          <Empty icon={<Play className="h-5 w-5" />}>
            还没有运行记录。冻结当前版本后，训练轮会按同题配对产生 smoke / full 结果。
          </Empty>
        ) : (
          <RunsTable runs={runList} cases={cases} />
        )}
      </SectionCard>
    </div>
  );
}

// ── 全局评测角色：身份属于平台，页面只检查运行时 ──
const EVAL_ROLES = [
  { key: "executor", label: "执行器" },
  { key: "judge", label: "判读者" },
  { key: "proposer", label: "提案者 / 用例作者" },
] as const;

type EvalRuntimeGap = {
  title: string;
  body: string;
  actionHref: string;
  actionLabel: string;
};

// evalRuntimeGap only reports what blocks execution. A configured set of
// global roles with an active runtime renders nothing: runtime is a global
// platform concern, not a per-suite setup step.
function evalRuntimeGap(
  status: EvalTrainingStatus | undefined,
  runtimes: Runtime[] | undefined,
): EvalRuntimeGap | null {
  if (!status) return null;
  const missing = EVAL_ROLES.filter((role) => !status[role.key]?.configured).map((r) => r.label);
  if (missing.length) {
    return {
      title: "评测角色还没准备好",
      body: `内置${missing.join("、")}尚未就绪。重启 daemon 会自动补齐；也可以去智能体页确认。`,
      actionHref: "/agents",
      actionLabel: "去智能体页",
    };
  }
  const unbound = EVAL_ROLES.filter((role) => {
    const r = status[role.key];
    return r.assignee_type !== "squad" && !r.runtime_id;
  }).map((r) => r.label);
  if (unbound.length) {
    return {
      title: "评测运行时还没就绪",
      body: `内置${unbound.join("、")}还没有绑定运行时。给它们选同一台在线机器上的运行时后，评测集会直接复用这些全局角色，不需要再单独配置 agent。`,
      actionHref: "/agents",
      actionLabel: "去配置运行时",
    };
  }
  const runtimeById = new Map((runtimes ?? []).map((r) => [r.id, r]));
  const inactive = EVAL_ROLES.flatMap((role) => {
    const r = status[role.key];
    if (r.assignee_type === "squad" || !r.runtime_id) return [];
    const runtime = runtimeById.get(r.runtime_id);
    if (!runtime) return [`${r.assignee_name || role.label}（运行时已不存在）`];
    return runtime.status !== "active" ? [`${r.assignee_name || role.label}（${runtime.name}）`] : [];
  });
  if (inactive.length) {
    return {
      title: "评测运行时不可用",
      body: `${inactive.join("、")}所在的运行时不在线或已不存在。去运行环境检查它，或给内置角色换一个可用运行时。`,
      actionHref: "/infra",
      actionLabel: "去运行环境",
    };
  }
  return null;
}

function EvalRuntimeNotice({
  gap,
  error,
}: {
  gap: EvalRuntimeGap | null;
  error: unknown;
}) {
  if (!gap && !error) return null;
  return (
    <div className="rounded-xl border border-amber-500/30 bg-amber-500/[0.06] p-3.5 shadow-xs">
      <div className="flex items-start gap-2.5">
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-300" />
        <div className="min-w-0 flex-1">
          <p className="text-[13px] font-medium text-ink">
            {gap?.title ?? "评测运行时状态读取失败"}
          </p>
          <p className="mt-0.5 text-[11.5px] leading-relaxed text-ink-2">
            {error ? String(error) : gap?.body}
          </p>
        </div>
        {gap ? (
          <Link
            href={gap.actionHref}
            className="inline-flex h-7 shrink-0 items-center gap-1 rounded-md bg-ink px-2.5 text-[11.5px] font-medium text-surface-0 transition-opacity hover:opacity-90"
          >
            {gap.actionLabel}
            <ArrowUpRight className="h-3 w-3" />
          </Link>
        ) : null}
      </div>
    </div>
  );
}

export function EvalSuitesPanel({
  initialDomainId = "",
  initialSquadId = "",
  initialSuiteId = "",
  initialCreateOpen = false,
}: {
  initialDomainId?: string;
  initialSquadId?: string;
  initialSuiteId?: string;
  initialCreateOpen?: boolean;
}) {
  const domains = useDomains();
  const squads = useSquads();
  const blueprints = useBlueprints();
  const training = useEvalTrainingStatus();
  const runtimes = useRuntimes();
  const [projectId, setDomainId] = useState(initialDomainId);
  const [squadId, setSquadId] = useState(initialSquadId);
  const [q, setQ] = useState("");
  const [selected, setSelected] = useState(initialSuiteId);
  const [createOpen, setCreateOpen] = useState(initialCreateOpen);
  const pendingSelection = useRef(initialSuiteId);
  const suites = useEvalSuites(projectId || undefined, squadId || undefined);

  const list = useMemo(() => suites.data ?? [], [suites.data]);
  const squadNames = useMemo(
    () => new Map((squads.data ?? []).map((s: Squad) => [s.id, s.name])),
    [squads.data],
  );
  const domainNames = useMemo(
    () => new Map((domains.data ?? []).map((d: Domain) => [d.id, d.name])),
    [domains.data],
  );
  const workflowNames = useMemo(
    () => new Map((blueprints.data ?? []).map((b: Blueprint) => [b.id, b.name])),
    [blueprints.data],
  );

  const groups = useMemo(() => {
    const bySquad = new Map<string, { id: string; name: string; suites: EvalSuite[] }>();
    for (const suite of list) {
      const id = suite.squad_id || "";
      let group = bySquad.get(id);
      if (!group) {
        group = {
          id,
          name: squadNames.get(id) || (id ? `小队 ${shortId(id)}` : "未绑定小队（旧数据）"),
          suites: [],
        };
        bySquad.set(id, group);
      }
      group.suites.push(suite);
    }
    return [...bySquad.values()];
  }, [list, squadNames]);

  const filteredGroups = useMemo(() => {
    const needle = q.trim().toLowerCase();
    if (!needle) return groups;
    return groups
      .map((group) => ({
        ...group,
        suites: group.suites.filter((suite) =>
          [
            group.name,
            workflowNames.get(suite.blueprint_id) || "",
            domainNames.get(suite.project_id) || "",
            `v${suite.version}`,
            suite.status,
          ]
            .join(" ")
            .toLowerCase()
            .includes(needle),
        ),
      }))
      .filter((group) => group.suites.length > 0);
  }, [domainNames, groups, q, workflowNames]);

  const filteredList = useMemo(
    () => filteredGroups.flatMap((group) => group.suites),
    [filteredGroups],
  );
  const suiteGroupCount = useMemo(
    () => new Set(filteredList.map((suite) => `${suite.squad_id}:${suite.blueprint_id}`)).size,
    [filteredList],
  );
  const selectedSuite = useMemo(
    () => filteredList.find((suite) => suite.id === selected),
    [filteredList, selected],
  );
  const versions = useMemo(() => {
    if (!selectedSuite) return [];
    return list
      .filter(
        (suite) =>
          suite.squad_id === selectedSuite.squad_id &&
          suite.blueprint_id === selectedSuite.blueprint_id,
      )
      .slice()
      .sort((a, b) => b.version - a.version);
  }, [list, selectedSuite]);

  const runtimeGap = evalRuntimeGap(training.data, runtimes.data);
  const runtimeReady = !!training.data && runtimes.isFetched && !runtimeGap;
  const proposerReady = !!training.data?.proposer.configured && !runtimeGap;

  useEffect(() => {
    if (!suites.isFetched) return;
    const pending = pendingSelection.current;
    if (pending) {
      if (filteredList.some((suite) => suite.id === pending)) {
        setSelected(pending);
        pendingSelection.current = "";
        return;
      }
      if (filteredList.length === 0) return;
      pendingSelection.current = "";
    }
    if (!filteredList.length) {
      setSelected("");
      return;
    }
    setSelected((current) =>
      filteredList.some((suite) => suite.id === current) ? current : filteredList[0].id,
    );
  }, [filteredList, suites.isFetched]);

  const frozenCount = list.filter((s) => s.status === "frozen").length;
  const caseTotal = list.reduce((n, s) => n + s.case_count, 0);
  const squadTotal = new Set(list.map((s) => s.squad_id).filter(Boolean)).size;
  const workflowTotal = new Set(list.map((s) => s.blueprint_id).filter(Boolean)).size;
  const filtersActive = !!squadId || !!projectId || !!q.trim();

  const onCreated = (suite: EvalSuite) => {
    setCreateOpen(false);
    setQ("");
    setSquadId("");
    setDomainId("");
    setSelected(suite.id);
    pendingSelection.current = suite.id;
  };

  return (
    <PageBody className="space-y-5">
      <PageHeader
        title="评测集"
        desc="评测集跟着小队和工作流走：先用 agent 按开发者方向生成草稿，再逐条双向校验，冻结后同题配对。"
        action={
          <Button onClick={() => setCreateOpen(true)} className="gap-1.5">
            <Plus className="h-3.5 w-3.5" />
            新建评测集
          </Button>
        }
      />
      <LoopTabs />

      <StatStrip
        items={[
          {
            label: "评测集版本",
            value: suites.isLoading && !list.length ? "—" : list.length,
            hint: list.length ? `${frozenCount} 个已冻结` : "还没有评测集",
          },
          {
            label: "覆盖小队 / 工作流",
            value: `${squadTotal} / ${workflowTotal}`,
            hint: "按小队与工作流归属统计",
          },
          {
            label: "用例合计",
            value: caseTotal,
            hint: "跨版本累加，含草稿版",
          },
        ]}
      />

      {runtimeGap || training.error || runtimes.error ? (
        <EvalRuntimeNotice
          gap={runtimeGap}
          error={training.error ?? runtimes.error}
        />
      ) : null}

      <div className="flex flex-wrap items-center gap-2 rounded-xl border border-line bg-surface-1 p-2.5 shadow-xs">
        <select
          className={cn(inputCls, "h-8 w-44 cursor-pointer text-xs")}
          value={squadId}
          onChange={(e) => {
            setSquadId(e.target.value);
            setSelected("");
          }}
        >
          <option value="">全部小队</option>
          {(squads.data ?? []).map((squad) => (
            <option key={squad.id} value={squad.id}>
              {squad.name}
            </option>
          ))}
        </select>
        <select
          className={cn(inputCls, "h-8 w-44 cursor-pointer text-xs")}
          value={projectId}
          onChange={(e) => {
            setDomainId(e.target.value);
            setSelected("");
          }}
        >
          <option value="">全部项目</option>
          {(domains.data ?? []).map((domain) => (
            <option key={domain.id} value={domain.id}>
              {domain.name}
            </option>
          ))}
        </select>
        <label className="relative">
          <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-3" />
          <input
            className={cn(inputCls, "h-8 w-64 pl-7 text-xs")}
            placeholder="搜小队、工作流或版本…"
            value={q}
            onChange={(e) => setQ(e.target.value)}
          />
        </label>
        {suiteGroupCount > 1 ? (
          <select
            className={cn(inputCls, "h-8 w-72 cursor-pointer text-xs")}
            value={selected}
            onChange={(e) => setSelected(e.target.value)}
            title="切换评测集"
          >
            {filteredGroups.map((group) => (
              <optgroup key={group.id || "legacy"} label={group.name}>
                {group.suites.map((suite) => (
                  <option key={suite.id} value={suite.id}>
                    {workflowNames.get(suite.blueprint_id) || `工作流 ${shortId(suite.blueprint_id)}`}
                    {` · v${suite.version} · ${SUITE_STATUS[suite.status]?.label ?? suite.status}`}
                  </option>
                ))}
              </optgroup>
            ))}
          </select>
        ) : null}
        {filtersActive ? (
          <Button
            variant="ghost"
            className="h-8 px-2 text-xs"
            onClick={() => {
              setSquadId("");
              setDomainId("");
              setQ("");
              setSelected("");
            }}
          >
            清除筛选
          </Button>
        ) : null}
        <span className="ml-auto text-[11px] text-ink-3">
          {filteredList.length} 个版本 · {filteredGroups.length} 支小队
        </span>
      </div>

      {suites.isError ? (
        <SectionCard title="评测集">
          <div className="px-4 py-6 text-sm text-err">评测集读取失败：{String(suites.error)}</div>
        </SectionCard>
      ) : suites.isLoading && !list.length ? (
        <div className="grid gap-5">
          <Skeleton className="h-28 w-full" />
          <Skeleton className="h-96 w-full" />
        </div>
      ) : list.length === 0 ? (
        <SectionCard title="从工作流建立第一套判据">
          <div className="grid gap-4 p-5 md:grid-cols-3">
            {[
              ["01", "选小队", "评测集先归属小队，再沿用该队的工作流与执行成员。"],
              ["02", "钉住工作流版本", "选择一个已发布版本，基线固定，跨版本分数才不可比。"],
              ["03", "加用例并冻结", "至少一条双向校验通过的用例；冻结后只读，改动开 v+1。"],
            ].map(([no, title, body]) => (
              <div key={no} className="rounded-lg border border-line bg-surface-2/30 p-4">
                <span className="font-mono text-[11px] text-accent">{no}</span>
                <p className="mt-2 text-sm font-medium text-ink">{title}</p>
                <p className="mt-1.5 text-xs leading-relaxed text-ink-3">{body}</p>
              </div>
            ))}
          </div>
          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-line px-5 py-4">
            <p className="text-xs text-ink-3">
              小队和工作流决定评测集身份；项目只决定用例在哪套代码与验收环境下执行。
            </p>
            <Button onClick={() => setCreateOpen(true)} className="gap-1.5">
              <Plus className="h-3.5 w-3.5" />
              新建评测集
            </Button>
          </div>
        </SectionCard>
      ) : filteredList.length === 0 ? (
        <SectionCard title="没有匹配的评测集">
          <Empty icon={<Search className="h-5 w-5" />}>
            当前筛选下没有小队、工作流或版本。清除筛选后查看全部评测集。
          </Empty>
        </SectionCard>
      ) : (
        <div className="grid gap-5">
          {selectedSuite ? (
            <SuiteDetail
              key={selectedSuite.id}
              suiteId={selectedSuite.id}
              versions={versions}
              onSelectVersion={setSelected}
              squadName={squadNames.get(selectedSuite.squad_id)}
              workflowName={workflowNames.get(selectedSuite.blueprint_id)}
              domainName={domainNames.get(selectedSuite.project_id)}
              proposerReady={proposerReady}
              runtimeReady={runtimeReady}
            />
          ) : (
            <SectionCard title="版本详情">
              <Empty icon={<ListChecks className="h-5 w-5" />}>
                当前筛选下没有可查看的评测集版本。
              </Empty>
            </SectionCard>
          )}
        </div>
      )}

      {createOpen ? (
        <CreateSuiteDialog
          initialSquadId={squadId}
          onClose={() => setCreateOpen(false)}
          onCreated={onCreated}
        />
      ) : null}
    </PageBody>
  );
}

function EvalSuitesPageInner() {
  const params = useSearchParams();
  return (
    <EvalSuitesPanel
      initialDomainId={params.get("project_id") ?? ""}
      initialSquadId={params.get("squad_id") ?? ""}
      initialSuiteId={params.get("suite") ?? ""}
      initialCreateOpen={params.get("new") === "1"}
    />
  );
}

export default function EvalSuitesPage() {
  return (
    <Suspense
      fallback={
        <PageBody>
          <Skeleton className="h-12 w-64" />
          <Skeleton className="h-24 w-full" />
        </PageBody>
      }
    >
      <EvalSuitesPageInner />
    </Suspense>
  );
}
