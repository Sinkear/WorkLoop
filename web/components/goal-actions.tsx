"use client";

import { useState } from "react";
import { useAgents, useSquads, useAssignGoal, useCancelGoal,
  useReopenGoal, useDeleteGoal, useResolveGoalReview, useGoalRuns, useGoalComments, useActivateGoal, useContinueGoal, useDomains, useSubmitGoalReview } from "@/lib/queries";
import { Button, Dialog, Field, inputCls, ConfirmDialog, ReviewPhaseBadge } from "@/components/ui";
import { Markdown } from "@/components/markdown";
import type { Goal } from "@/lib/types";

export function GoalActions({ goal }: { goal: Goal }) {
  const assign = useAssignGoal();
  const cancel = useCancelGoal();
  const deleteGoal = useDeleteGoal();
  const reopen = useReopenGoal();
  const activate = useActivateGoal();
  const cont = useContinueGoal();
  const submitReview = useSubmitGoalReview();
  const { data: runs } = useGoalRuns(goal.id);
  const [showAssign, setShowAssign] = useState(false);
  const [showDelete, setShowDelete] = useState(false);
  const [showSubmitReview, setShowSubmitReview] = useState(false);

  const isTerminal =
    goal.status === "done" || goal.status === "failed" || goal.status === "cancelled";
  // A paused goal: active but no running/queued run (the human stopped the
  // run). Show "继续" to re-trigger the owner. agent/squad goals only — a
  // human-owned goal has no run to continue (its attention is the wake).
  const hasLiveRun = (runs ?? []).some((r) => r.status === "running" || r.status === "queued");
  const canContinue =
    goal.status === "active" && !hasLiveRun &&
    (goal.assignee_type === "agent" || goal.assignee_type === "squad");

  return (
    <div className="flex gap-2 flex-wrap items-center">
      <Button onClick={() => setShowAssign(true)}>分配</Button>

      {canContinue && (
        <Button onClick={() => cont.mutate(goal.id)} disabled={cont.isPending}>
          {cont.isPending ? "继续中…" : "继续"}
        </Button>
      )}

      {goal.status === "backlog" && (
        <Button onClick={() => activate.mutate(goal.id)} disabled={activate.isPending}>
          {activate.isPending ? "激活中…" : "激活"}
        </Button>
      )}

      {goal.status === "active" && (
        <Button
          variant="outline"
          onClick={() => { submitReview.reset(); setShowSubmitReview(true); }}
        >
          提交审核
        </Button>
      )}

      {!isTerminal && (
        <Button variant="danger" onClick={() => cancel.mutate(goal.id)} disabled={cancel.isPending}>
          {cancel.isPending ? "取消中…" : "取消"}
        </Button>
      )}

      {(goal.status === "failed" || goal.status === "cancelled") && (
        <Button variant="outline" onClick={() => reopen.mutate(goal.id)} disabled={reopen.isPending}>
          {reopen.isPending ? "重开中…" : "重开"}
        </Button>
      )}

      <Button variant="danger" onClick={() => setShowDelete(true)}>删除</Button>

      {/* review 态的审批面板已挪到任务对话区（2026-11-28 用户反馈：顶栏
          操作区混排审批内容导致格式乱码）；顶栏只留一个锚点按钮把视线
          引到对话区的审批卡。 */}
      {goal.status === "review" && (
        <Button variant="outline" onClick={() => {
          document.getElementById("review-panel-anchor")?.scrollIntoView({ behavior: "smooth", block: "center" });
        }}>
          待审批 · 去处理
        </Button>
      )}

      {showAssign && <AssignDialog goal={goal} onClose={() => setShowAssign(false)} />}
      {showSubmitReview && (
        <SubmitReviewDialog
          goal={goal}
          onClose={() => { submitReview.reset(); setShowSubmitReview(false); }}
          pending={submitReview.isPending}
          error={submitReview.isError ? String(submitReview.error) : null}
          onSubmit={(reason) =>
            submitReview.mutate(
              { id: goal.id, reason },
              { onSuccess: () => setShowSubmitReview(false) }
            )
          }
        />
      )}
      {showDelete && (
        <ConfirmDialog
          title="确认删除"
          message={`确定要删除 Goal「${goal.title}」吗？此操作不可撤销。`}
          onConfirm={() => deleteGoal.mutate(goal.id, { onSuccess: () => setShowDelete(false) })}
          onClose={() => setShowDelete(false)}
          loading={deleteGoal.isPending}
        />
      )}

      {(assign.isError || cancel.isError || deleteGoal.isError || cont.isError ||
        reopen.isError || activate.isError || submitReview.isError) && (
        <p className="text-sm text-red-400 w-full">
          {String(assign.error ?? cancel.error ?? deleteGoal.error ?? cont.error ??
            reopen.error ?? activate.error ?? submitReview.error)}
        </p>
      )}
    </div>
  );
}

// ReviewPanel is the human checkpoint (DESIGN.md §4): the goal is parked
// in review — the human decides approve (platform delivers: merge + re-verify
// + push) or reject (back to the agent with the reason as the next scope).
// The evidence bundle from the last run is shown so the decision is made on
// facts, not trust.
//
// 归属变迁（2026-11-28 用户反馈）：原先渲染在顶栏 GoalActions 的
// flex-wrap 操作行里，和分配/取消/删除按钮混排成"格式乱码"；审批是任务
// 对话的一部分（agent 汇报 → 人拍板 → agent 继续），现在作为系统卡
// 渲染在任务对话区顶部（goals/[id]/page.tsx 引用），顶栏只留锚点按钮。
//
// F1: an "authorize:" park is a MID-PIPELINE gate, not acceptance — its
// approve means "continue" (no merge, no close). Every outcome label below
// branches on authorizePark so the human sees what the button actually does.
export function ReviewPanel({ goal }: { goal: Goal }) {
  const resolve = useResolveGoalReview();
  const { data: domains } = useDomains();
  // A scratch domain has nothing to merge — approval closes the loop
  // directly (the deliverable is the project directory's contents).
  const scratch = domains?.find((d) => d.id === goal.project_id)?.type === "scratch";
  // An authorization gate (goal authorize): approve = release to continue.
  const authorizePark = goal.review_request?.startsWith("authorize:") ?? false;
  const { data: runs } = useGoalRuns(goal.id);
  const { data: comments } = useGoalComments(goal.id);
  const { data: agents } = useAgents();
  const [reason, setReason] = useState("");
  const [rejectForm, setRejectForm] = useState<"" | "reject" | "redirect">("");
  const [justResolved, setJustResolved] = useState<string | null>(null);

  const agentName = (id: string) => agents?.find((a) => a.id === id)?.name ?? id.slice(0, 8);
  // 审查意见 / 人的话 — 审批时直接可见，不用滚到评论区（squad 审查的
  // 价值就在审批这一刻）。最近 4 条，倒序。
  const recentComments = (comments ?? []).slice(-4).reverse();

  // The deliver step runs ASYNC after approve — the goal stays in review
  // until merge+re-verify+push finishes (or fails back). Give the human
  // immediate feedback instead of a dead button (the regression: approving
  // showed no change and got clicked 4 times).
  const resolveOutcome =
    justResolved ?? (goal.review_request?.startsWith("deliver:") ? "deliver_failed" : null);

  // 被审批对象 = 触发卡点的 run（DESIGN.md 决策 4-4）：agent 目标 = assignee
  // 的 run，squad 目标 = leader run（is_leader_run）。不能用"最新 completed"
  // ——审查 run 在触发 run 之后入队，时间近似会把审批对象错位成审查 run
  // （审查意见/失败被当成被审批的证据）。
  const ownerRun = (r: { agent_id: string; is_leader_run: boolean }) =>
    goal.assignee_type === "squad" ? r.is_leader_run : r.agent_id === goal.assignee_id;
  const lastRun = (runs ?? [])
    .filter((r) => (r.status === "completed" || r.status === "failed") && ownerRun(r))
    .at(-1);
  let evidence: Record<string, unknown> | null = null;
  if (lastRun?.evidence) {
    try { evidence = JSON.parse(lastRun.evidence); } catch { /* not JSON */ }
  }

  // 本轮审查 run = 完成于触发 run 之后的非 owner run（review 窗口内唯一允许
  // 的 run——决策 2-3 冻结 mention）。审查意见区只显示它们的产出；worker
  // 汇报（证据区已展示）与历史轮次的意见不占本轮审批视线。
  const reviewRuns = new Set(
    (runs ?? [])
      .filter((r) => r.finished_at && !ownerRun(r) && (lastRun?.finished_at ?? "") < r.finished_at)
      .map((r) => r.id)
  );
  const agentComments = recentComments.filter(
    (c) => c.author_type === "agent" && c.run_id && reviewRuns.has(c.run_id)
  );
  // Owner run's agent comments (its result/answer — 决策 4-4 revised: the
  // agent communicates via goal comment, not platform-extracted result_summary).
  // Searched across the FULL comment feed (not just recentComments' 4-item
  // window) — the owner's report may have been pushed down by review opinions.
  const ownerReportComments = (comments ?? []).filter(
    (c) => c.author_type === "agent" && c.run_id === lastRun?.id
  ).slice(-3).reverse();
  const otherComments = recentComments.filter(
    (c) => c.author_type !== "agent" && !(c.run_id && reviewRuns.has(c.run_id))
  );

  // 审查窗口三阶段（决策 6-19 延伸）：待审查 / 审查中 → 审批按钮不出现，
  // 横幅点名 reviewer——审查完成（意见齐了）才轮到人审。
  const phase = goal.review_phase || "awaiting_approval";
  const pendingReviewers = (runs ?? []).filter(
    (r) => r.role === "review" && (r.status === "queued" || r.status === "running")
  );
  const reviewerNames = pendingReviewers.map((r) => agentName(r.agent_id));

  return (
    <div className="rounded-2xl border border-amber-500/40 bg-amber-500/10 w-full shadow-sm shadow-amber-500/5 overflow-hidden">
      {/* 卡点原因（独立行，小字两行排） */}
      <div className="px-4 py-3 border-b border-amber-500/30 space-y-1.5">
        <div className="flex items-center gap-2">
          <ReviewPhaseBadge phase={phase} />
          {goal.human_iterations > 0 && (
            <span className="text-xs text-amber-300">已驳回 {goal.human_iterations} 次</span>
          )}
        </div>
        {goal.review_request && (
          <p className="text-xs text-amber-300 leading-relaxed">{goal.review_request}</p>
        )}
      </div>

      <div className="p-4 space-y-3">
        {/* 审查意见：最新 agent 评论置顶（白底卡片与琥珀底区分——审批先看它） */}
        {agentComments.length > 0 && (
          <div className="bg-surface-1 rounded-xl border border-line/80 p-3 space-y-2">
            <div className="text-[11px] font-medium text-ink-3 uppercase tracking-wide">审查意见</div>
            {agentComments.map((c) => (
              <div key={c.id}>
                <span className="font-medium text-ink text-xs">{agentName(c.author_id)}</span>
                <div className="max-h-48 overflow-y-auto mt-1">
                  <Markdown content={c.content} agentName={agentName} className="text-ink-2" />
                </div>
              </div>
            ))}
          </div>
        )}

        {/* Agent 汇报（owner run 的 comment——折叠，默认收起） */}
        {ownerReportComments.length > 0 && (
          <details className="text-xs" open={agentComments.length === 0}>
            <summary className="cursor-pointer font-medium text-amber-300">Agent 汇报</summary>
            <div className="mt-1.5 max-h-56 overflow-y-auto space-y-1.5">
              {ownerReportComments.map((c) => (
                <Markdown key={c.id} content={c.content} agentName={agentName} className="text-amber-300" />
              ))}
            </div>
          </details>
        )}

        {/* 证据包（折叠）——diff 统计 + 机器验证输出 + 结构化约束 + agent 自述 */}
        {evidence && (
          <details className="text-xs">
            <summary className="cursor-pointer text-amber-300">证据包（{lastRun?.id.slice(0, 8)}）</summary>
            <pre className="mt-2 whitespace-pre-wrap bg-amber-500/15 p-2 rounded text-amber-300 max-h-64 overflow-auto">
              {String(evidence.diff_stat ?? "")}
              {"\n"}
              {String(evidence.verify ?? "")}
              {evidence.guards ? `\n${String(evidence.guards)}` : ""}
              {evidence.agent ? `\n\n—— agent 自述 ——\n${String(evidence.agent)}` : ""}
            </pre>
          </details>
        )}

        {/* 其他交流（人的话 / 系统消息，折叠） */}
        {otherComments.length > 0 && (
          <details className="text-xs">
            <summary className="cursor-pointer font-medium text-amber-300">其他交流（{otherComments.length}）</summary>
            <div className="mt-1.5 space-y-1.5">
              {otherComments.map((c) => {
                const author =
                  c.author_type === "human" ? "你" : "系统";
                return (
                  <div key={c.id} className="bg-amber-500/15 rounded-lg p-2">
                    <span className="font-medium text-amber-300">{author}</span>
                    <Markdown content={c.content} agentName={agentName} className="text-amber-300 mt-0.5" />
                  </div>
                );
              })}
            </div>
          </details>
        )}

      {resolveOutcome === "approved" && (
        <p className="text-sm text-emerald-300 font-medium">
          {authorizePark
            ? "已批准——agent 将继续执行下一步。"
            : scratch
              ? "已批准——按汇报验收，任务完成。"
              : "已批准——平台正在合入（merge + 复验 + push），完成后此卡自动关闭。"}
        </p>
      )}
      {resolveOutcome === "rejected" && (
        <p className="text-sm text-amber-300 font-medium">已驳回——agent 将带你的理由重新执行。</p>
      )}
      {resolveOutcome === "deliver_failed" && (
        <p className="text-sm text-red-300 font-medium">上次合入失败（冲突/验证红）——可重新批准重试合入，或驳回让 agent 修。</p>
      )}
      {resolve.isError && (
        <p className="text-sm text-red-400">✗ 决策未生效：{String(resolve.error)}</p>
      )}

      {phase !== "awaiting_approval" ? (
        <div className="flex items-center gap-2 bg-surface-1 rounded-xl border border-sky-500/30 p-3">
          <span className="text-sm text-sky-300">
            {phase === "reviewing" ? "审查中：" : "待审查："}
            <span className="font-medium">{reviewerNames.join("、") || "—"}</span>
            {phase === "awaiting_review" ? "（已入队，即将开始）" : ""}
            ——审查完成后你可审批
          </span>
        </div>
      ) : !rejectForm ? (
        <div className="flex gap-2">
          <Button
            onClick={() =>
              resolve.mutate(
                { id: goal.id, decision: "approve" },
                { onSuccess: () => setJustResolved("approved") }
              )
            }
            disabled={resolve.isPending || resolveOutcome === "approved"}
          >
            {resolve.isPending
              ? "处理中…"
              : resolveOutcome === "approved"
                ? (authorizePark ? "已批准，继续中…" : scratch ? "已批准，完成" : "已批准，合入中…")
                : (authorizePark ? "批准并继续" : scratch ? "批准（按汇报验收）" : "批准并自动合入")}
          </Button>
          <Button variant="outline" onClick={() => setRejectForm("reject")} disabled={resolveOutcome === "approved"}>
            驳回
          </Button>
          <Button variant="ghost" onClick={() => setRejectForm("redirect")} disabled={resolveOutcome === "approved"}>
            改判
          </Button>
        </div>
      ) : (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            resolve.mutate(
              { id: goal.id, decision: rejectForm, reason },
              { onSuccess: () => { setRejectForm(""); setReason(""); setJustResolved("rejected"); } }
            );
          }}
          className="space-y-2"
        >
          <textarea
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            className={inputCls}
            rows={3}
            placeholder={rejectForm === "reject" ? "驳回理由——会成为 agent 下一轮的执行范围" : "改判理由——会成为 agent 下一轮的执行范围"}
          />
          <div className="flex gap-2">
            <Button type="submit" variant="danger" disabled={resolve.isPending || !reason.trim()}>
              {resolve.isPending ? "退回中…" : rejectForm === "reject" ? "驳回并退回 agent" : "改判并退回 agent"}
            </Button>
            <Button variant="ghost" onClick={() => setRejectForm("")}>返回</Button>
          </div>
        </form>
      )}
      {/* resolve.isError 已在上面以「✗ 决策未生效」展示——这里不再重复渲染。 */}
      </div>
    </div>
  );
}

function AssignDialog({ goal, onClose }: { goal: Goal; onClose: () => void }) {
  const assign = useAssignGoal();
  const { data: agents } = useAgents();
  const { data: squads } = useSquads();
  const [assigneeType, setAssigneeType] = useState(goal.assignee_type || "agent");
  const [assigneeId, setAssigneeId] = useState(goal.assignee_id || "");
  const [handoff, setHandoff] = useState(goal.handoff_note || "");

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    assign.mutate(
      { id: goal.id, assignee_type: assigneeType, assignee_id: assigneeId, handoff_note: handoff },
      { onSuccess: onClose }
    );
  };

  return (
    <Dialog
      title="分配 Goal"
      onClose={onClose}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>取消</Button>
          <Button type="submit" form="assign-form" disabled={assign.isPending}>
            {assign.isPending ? "分配中…" : "分配"}
          </Button>
        </>
      }
    >
      <form id="assign-form" onSubmit={handleSubmit} className="space-y-4">
        <Field label="负责人类型">
          <select value={assigneeType} onChange={(e) => { setAssigneeType(e.target.value); setAssigneeId(""); }} className={inputCls}>
            <option value="agent">Agent</option>
            <option value="squad">Squad</option>
          </select>
        </Field>
        {assigneeType === "agent" && (
          <Field label="选择 Agent">
            <select value={assigneeId} onChange={(e) => setAssigneeId(e.target.value)} className={inputCls} required>
              <option value="">选择…</option>
              {agents?.map((a) => (
                <option key={a.id} value={a.id}>{a.name}</option>
              ))}
            </select>
          </Field>
        )}
        {assigneeType === "squad" && (
          <Field label="选择 Squad">
            <select value={assigneeId} onChange={(e) => setAssigneeId(e.target.value)} className={inputCls} required>
              <option value="">选择…</option>
              {squads?.map((s) => (
                <option key={s.id} value={s.id}>{s.name}</option>
              ))}
            </select>
          </Field>
        )}
        <Field label="Handoff Note" hint="告诉 agent 这次运行的范围/约束">
          <textarea value={handoff} onChange={(e) => setHandoff(e.target.value)} className={inputCls} rows={4} placeholder="告诉 agent 这次运行的范围/约束…" />
        </Field>
        {assign.isError && (
          <p className="text-sm text-red-400">{String(assign.error)}</p>
        )}
      </form>
    </Dialog>
  );
}

// SubmitReviewDialog: explicit active → review hand-off (contract task 8.2).
// The reason is optional and lands in review_request + a system comment.
function SubmitReviewDialog({
  goal, onClose, onSubmit, pending, error,
}: {
  goal: Goal;
  onClose: () => void;
  onSubmit: (reason: string) => void;
  pending: boolean;
  error: string | null;
}) {
  const [reason, setReason] = useState("");
  return (
    <Dialog
      title="提交审核"
      onClose={onClose}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>取消</Button>
          <Button type="submit" form="submit-review-form" disabled={pending}>
            {pending ? "提交中…" : "提交"}
          </Button>
        </>
      }
    >
      <form
        id="submit-review-form"
        onSubmit={(e) => {
          e.preventDefault();
          onSubmit(reason.trim());
        }}
        className="space-y-4"
      >
        <p className="text-sm text-ink-2 leading-relaxed">
          确定把 Goal「{goal.title}」提交审核吗？提交后由人验收交付物，Goal 进入待审批状态。
        </p>
        <Field label="说明（可选）" hint="会展示在审批卡片上，告诉审查者交付物在哪、看什么">
          <textarea
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            className={inputCls}
            rows={4}
            placeholder="例如：交付物在 feed 的汇报里，重点看 diff 与验证输出…"
          />
        </Field>
        {error && <p className="text-sm text-red-400">{error}</p>}
      </form>
    </Dialog>
  );
}
