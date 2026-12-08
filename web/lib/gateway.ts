// 网关超时识别。
//
// daemon 前面通常还有一层反向代理 / API 网关，它有自己的等待上限，而且比
// 应用更早超时。它返回的不是我们的 JSON，而是自己生成的 HTML 错误页——旧
// 的 api() 在 !res.ok 时把响应体原样当成 message 抛出，结果是：
//   1. 用户看到一大段 `<html>...504 Gateway Time-out...` 原文；
//   2. 「服务端其实还在跑」被读成「接口坏了」；
//   3. 长任务没有办法重试或等待，只能刷新页面赌一次。
//
// 这里只做一件事：判断一个响应体是不是网关页面，把它折叠成可本地化的
// GATEWAY_TIMEOUT 代码 + 一句中文提示，正文永不外显。

export const GATEWAY_TIMEOUT = "GATEWAY_TIMEOUT";

/** 面向用户的中文提示（不包含网关原文）。 */
export const GATEWAY_TIMEOUT_MESSAGE =
  "网关在等待服务端时超时了（常见于 504）。长任务已经改为后台执行：回到页面刷新即可查看进度，不必重复提交。";

/** 请求本身没能在预算内返回（不是网关回的 HTML，而是浏览器侧放弃）。 */
export const REQUEST_TIMEOUT_MESSAGE = "请求超时：服务端在预算时间内没有返回。请稍后重试。";

/**
 * isGatewayTimeoutBody 判断响应是不是「网关页面」而不是应用响应。
 *
 * 判据只用 content-type 与开头标记，不匹配正文里的 "504" 字样：应用自己
 * 的 JSON 错误里也可能出现 504 这个数字，误判会把真实错误吞掉。
 */
export function isGatewayTimeoutBody(contentType: string | null, body: string): boolean {
  if (contentType && contentType.toLowerCase().includes("text/html")) return true;
  const head = body.replace(/^\uFEFF/, "").trimStart().slice(0, 200).toLowerCase();
  return head.startsWith("<!doctype html") || head.startsWith("<html");
}

/**
 * 网关返回但没带 content-type 的情况（有些反代只回状态码 + 纯文本）。504
 * 语义上就是「上游没在预算内回答」，同样折叠成超时代码。
 */
export function isGatewayStatus(status: number): boolean {
  return status === 504;
}
