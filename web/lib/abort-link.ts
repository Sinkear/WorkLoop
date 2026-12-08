// 请求取消的合流（Issue #10 复评）。
//
// fetch 只认一个 signal：调用方传了自己的 signal 就直接交给 fetch，会让内置的
// 30s 超时彻底失效（AbortController 的 timer 掐不动请求）；只给内置的，又丢掉
// 了调用方的取消（页面卸载 / 停止轮询）。所以把调用方的 abort 转发进内置
// controller，两个来源都能掐断同一个请求。

/**
 * linkAbort 让 controller 跟随 source 一起取消。
 * source 已取消时立即取消 controller；否则挂一次性监听，取消后自行解绑。
 */
export function linkAbort(controller: AbortController, source?: AbortSignal | null): void {
  if (!source) return;
  if (source.aborted) {
    controller.abort(source.reason);
    return;
  }
  source.addEventListener("abort", () => controller.abort(source.reason), { once: true });
}