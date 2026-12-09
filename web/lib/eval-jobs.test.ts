// 评测集长任务的客户端契约（Issue #10）：网关 HTML 识别、终态判断、等待循环。
// 这些判断是「504 不外显」「页面可离开、回来还能接力」的前端落点，所以单测
// 直接测函数，不 mock fetch。

import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  GATEWAY_TIMEOUT_MESSAGE,
  isGatewayStatus,
  isGatewayTimeoutBody,
} from "./gateway.ts";
import {
  evalJobElapsed,
  evalJobNotice,
  evalJobStageLabel,
  isTerminalEvalJobState,
  pollEvalJob,
  TERMINAL_EVAL_JOB_STATES,
} from "./eval-jobs.ts";
import type { EvalJob } from "./types.ts";

const html504 = `<!DOCTYPE html>
<html><head><title>504 Gateway Time-out</title></head>
<body><center><h1>504 Gateway Time-out</h1></center><hr><center>openresty</center></body></html>`;

function job(overrides: Partial<EvalJob> = {}): EvalJob {
  return {
    id: "job-1",
    suite_id: "suite-1",
    kind: "generate_cases",
    subject_id: "",
    state: "running",
    stage: "authoring",
    elapsed_ms: 1200,
    error: "",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:01Z",
    ...overrides,
  };
}

describe("gateway timeout recognition", () => {
  it("识别 text/html 的网关 504 页", () => {
    assert.equal(isGatewayTimeoutBody("text/html; charset=utf-8", html504), true);
  });

  it("没有 content-type 但正文是 HTML 也算网关页", () => {
    assert.equal(isGatewayTimeoutBody(null, html504), true);
    assert.equal(isGatewayTimeoutBody(null, "\uFEFF  <!doctype html><html></html>"), true);
  });

  it("应用自己的 JSON 错误不能被误判成网关页", () => {
    const body = JSON.stringify({ error: "eval suite is frozen", code: "validation" });
    assert.equal(isGatewayTimeoutBody("application/json", body), false);
    // 正文里出现 504 这个数字也不构成判据。
    assert.equal(isGatewayTimeoutBody("application/json", '{"error":"gateway 504"}'), false);
  });

  it("504 状态码即使没有 HTML 正文也折叠成超时", () => {
    assert.equal(isGatewayStatus(504), true);
    assert.equal(isGatewayStatus(500), false);
    assert.equal(isGatewayStatus(202), false);
  });

  it("提示文案不包含网关原文", () => {
    assert.equal(GATEWAY_TIMEOUT_MESSAGE.includes("<html"), false);
    assert.match(GATEWAY_TIMEOUT_MESSAGE, /后台/);
  });
});

describe("eval job states", () => {
  it("终态集合覆盖 done/failed/rejected/interrupted", () => {
    assert.deepEqual([...TERMINAL_EVAL_JOB_STATES], ["done", "failed", "rejected", "interrupted"]);
    assert.equal(isTerminalEvalJobState("running"), false);
    assert.equal(isTerminalEvalJobState("pending"), false);
    assert.equal(isTerminalEvalJobState("done"), true);
    assert.equal(isTerminalEvalJobState(undefined), false);
  });

  it("rejected 提示引导开新版本，而不是无脑重试", () => {
    const notice = evalJobNotice(
      job({ state: "rejected", error: "eval suite s1 is frozen and immutable" }),
    );
    assert.match(notice, /拒绝/);
    assert.match(notice, /frozen/);
  });

  it("interrupted 提示来自重启恢复，可重新提交", () => {
    const notice = evalJobNotice(job({ state: "interrupted", error: "" }));
    assert.match(notice, /中断/);
    assert.match(notice, /重新提交/);
  });

  it("成功终态没有提示", () => {
    assert.equal(evalJobNotice(job({ state: "done" })), "");
  });

  it("阶段文案按服务端稳定值本地化，未知阶段原样显示", () => {
    assert.equal(evalJobStageLabel("queued"), "排队中");
    assert.equal(evalJobStageLabel("authoring"), "正在生成草稿");
    assert.equal(evalJobStageLabel("executing_round"), "正在执行用例");
    assert.equal(evalJobStageLabel("validating"), "正在双向校验");
    assert.equal(evalJobStageLabel(""), "排队中");
    assert.equal(evalJobStageLabel("new_stage"), "new_stage");
  });

  it("耗时显示为秒或分秒，不显示负数", () => {
    assert.equal(evalJobElapsed(1200), "1s");
    assert.equal(evalJobElapsed(61_000), "1m 1s");
    assert.equal(evalJobElapsed(60_000), "1m");
    assert.equal(evalJobElapsed(-5), "0s");
  });
});

describe("pollEvalJob", () => {
  it("等到达终态才返回，并保持单飞轮询", async () => {
    const states = ["pending", "running", "running", "done"];
    let calls = 0;
    const result = await pollEvalJob(
      "job-1",
      {
        fetchJob: async () => job({ state: states[Math.min(calls++, states.length - 1)] as EvalJob["state"] }),
        sleep: async () => {},
        now: () => 0,
      },
      { intervalMs: 1, timeoutMs: 1000 },
    );
    assert.equal(result.state, "done");
    assert.equal(calls, 4);
  });

  it("超过等待预算抛错，不无限轮询", async () => {
    let now = 0;
    await assert.rejects(
      pollEvalJob(
        "job-1",
        {
          fetchJob: async () => job({ state: "running" }),
          sleep: async () => {
            now += 10_000;
          },
          now: () => now,
        },
        { intervalMs: 1, timeoutMs: 30_000 },
      ),
      /没有结束/,
    );
  });
});
