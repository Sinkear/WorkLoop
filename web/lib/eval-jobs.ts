// 评测集长任务（eval_job）的客户端状态机。
//
// 服务端把「生成用例 / 轮次 / 复评 / 提案 / 用例校验」从 HTTP 请求里剥离成
// 持久化 job：提交立刻回 202 + job_id，之后由轮询拿 stage / elapsed / result。
// 这里集中放「什么算终态」「怎么从状态判断给用户看什么」「怎么等一个 job」，
// 页面与 queries 都复用同一套判断，避免三处各写一份 if。

import type { EvalJob } from "./types";

/** 终态：再轮询也不会变化。 */
export const TERMINAL_EVAL_JOB_STATES = ["done", "failed", "rejected", "interrupted"] as const;

export type TerminalEvalJobState = (typeof TERMINAL_EVAL_JOB_STATES)[number];

export function isTerminalEvalJobState(state: string | undefined | null): boolean {
  return !!state && (TERMINAL_EVAL_JOB_STATES as readonly string[]).includes(state);
}

/**
 * evalJobStageLabel localizes the service's machine-readable stage. Unknown
 * stages fall back to the raw value so a new backend stage is visible instead
 * of silently reading as "排队中".
 */
export function evalJobStageLabel(stage: string | undefined | null): string {
  switch (stage) {
    case "":
    case undefined:
    case null:
    case "queued":
      return "排队中";
    case "authoring":
      return "正在生成草稿";
    case "executing_round":
      return "正在执行用例";
    case "rejudging":
      return "正在复核判定";
    case "proposing":
      return "正在生成提案";
    case "validating":
      return "正在双向校验";
    case "persisting":
      return "正在落库";
    case "done":
      return "已完成";
    case "failed":
      return "已失败";
    case "rejected":
      return "已拒绝";
    default:
      return stage;
  }
}

/** evalJobElapsed renders elapsed_ms as a short human duration. */
export function evalJobElapsed(ms: number | undefined | null): string {
  const seconds = Math.max(0, Math.round((ms ?? 0) / 1000));
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  const rest = seconds % 60;
  return rest ? `${minutes}m ${rest}s` : `${minutes}m`;
}

/**
 * evalJobNotice 把非成功终态折成一句可读提示。
 *
 * rejected 不是崩溃：它是「任务跑完了，但 suite 在期间被冻结/关闭，所以
 * 结果不落库」。用户应该看到的是「去开新版本」，而不是「重试」。
 */
export function evalJobNotice(job: Pick<EvalJob, "state" | "error"> | undefined | null): string {
  if (!job) return "";
  const detail = (job.error || "").trim();
  switch (job.state) {
    case "failed":
      return detail ? `任务失败：${detail}` : "任务失败，服务端没有给出原因。";
    case "rejected":
      return detail
        ? `任务被拒绝（评测集在任务期间已变更）：${detail}`
        : "任务被拒绝：评测集在任务期间已冻结或关闭，请开新版本后重试。";
    case "interrupted":
      return "服务端重启时这个任务仍在执行，已被标记为中断。重新提交即可继续。";
    default:
      return "";
  }
}

/**
 * pollEvalJob 等一个 job 到终态。
 *
 * 依赖注入是为了可测：页面传真实 getEvalJob + setTimeout，测试传假实现，
 * 不需要 mock fetch 或假计时器。单飞轮询（上一次返回后才发下一次）而不是
 * setInterval，避免慢响应时请求堆积。
 */
export async function pollEvalJob(
  jobId: string,
  deps: {
    fetchJob: (id: string) => Promise<EvalJob>;
    sleep: (ms: number) => Promise<void>;
    now: () => number;
  },
  opts?: { intervalMs?: number; timeoutMs?: number },
): Promise<EvalJob> {
  const intervalMs = opts?.intervalMs ?? 1500;
  const timeoutMs = opts?.timeoutMs ?? 30 * 60 * 1000;
  const deadline = deps.now() + timeoutMs;
  for (;;) {
    const job = await deps.fetchJob(jobId);
    if (isTerminalEvalJobState(job.state)) return job;
    if (deps.now() >= deadline) {
      throw new Error(`任务 ${jobId} 在等待预算内没有结束（state=${job.state}, stage=${job.stage}）`);
    }
    await deps.sleep(intervalMs);
  }
}
