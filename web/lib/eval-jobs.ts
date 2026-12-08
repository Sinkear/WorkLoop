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
