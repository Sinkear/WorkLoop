import type { BlueprintDetail } from "./types";

/**
 * 删除草稿版本（DELETE /blueprint-versions/{id}）的用户可见结果。
 *
 * 删除链路本身早已完整（按钮 → useDeleteBlueprintVersion → api DELETE →
 * service.DeleteVersion），但落库成功时界面上只有「确认框自行消失」这一个
 * 动作、失败时服务端原因又被拼在提问句末尾——用户看起来就是「点了没反应、
 * 草稿还在」。这里把结果收敛成三件可断言的事：从详情缓存立刻摘除该版本、
 * 成功给一句确认、失败给出可读原因（409 引用/发布拒绝原样透出）。
 */

/**
 * 删除成功后从蓝图详情缓存里摘掉该版本。
 *
 * 删除接口已成功返回，列表不必等下一次 refetch 才更新——否则刷新失败或
 * 延迟时草稿仍留在页面上，等于「删了却没删」。返回新对象、不就地改写，
 * 让 React Query 认定缓存数据已变化（原地 push/splice 会被判为同一份数据
 * 而不触发重渲染）。缓存里没有该版本或详情未加载时原样返回，不构造假数据。
 */
export function removeVersionFromDetail(
  detail: BlueprintDetail | undefined,
  versionId: string
): BlueprintDetail | undefined {
  if (!detail) return detail;
  if (!detail.versions.some((v) => v.id === versionId)) return detail;
  return { ...detail, versions: detail.versions.filter((v) => v.id !== versionId) };
}

/** 删除草稿成功的确认文案（成功必须有反馈，而不是「对话框消失了」）。 */
export function draftDeleteSuccessText(version: number): string {
  return `已删除草稿 v${version}；已发布版本不受影响。`;
}

/**
 * 删除草稿失败的可读原因。
 *
 * - 409：服务端拒绝（仍被目标钉住 / 被提案引用，或该版本已发布）——原因原样
 *   透出，前面点明「被拒绝」，避免被当成又一次「没反应」；
 * - 404：该草稿已不存在（可能已被删掉 / 已被发布顶掉），说明现状而不是让用户
 *   再点一次；
 * - 其它（网络、未知）：保留原始信息，不吞原因。
 */
export function draftDeleteErrorText(err: unknown): string {
  const message = err instanceof Error ? err.message : String(err);
  const status = typeof (err as { status?: unknown })?.status === "number"
    ? (err as { status: number }).status
    : 0;
  if (status === 404) return `该草稿不存在（可能已被删除）：${message}`;
  if (status === 409) return `服务端拒绝删除：${message}`;
  return message;
}