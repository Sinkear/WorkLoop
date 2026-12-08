// 对话面板末尾的「有优化提案」跳转入口口径。
//
// 只有任务终态、能定位到该任务自己的工作流、并且该工作流上确实有提案时才
// 展示入口——否则宁可不展示，也不要给用户一个点了没内容的死链或泛入口。
// 工作流 id 优先取该任务的迭代会话（会话快照了当时所属工作流），回退到
// 任务钉住版本投影出来的 blueprint_id。

const TERMINAL = new Set(["done", "failed", "cancelled"]);

/** 任务是否已终态（迭代/提案只在终态后才有意义）。 */
export function isGoalTerminal(status: string): boolean {
  return TERMINAL.has(status);
}

/** 提案页签深链；工作流 id 为空时返回 null（调用方不得渲染链接）。 */
export function proposalHref(blueprintId: string | null | undefined): string | null {
  const id = (blueprintId ?? "").trim();
  return id ? `/workflows/${id}#wf-proposals` : null;
}

export function proposalEntryVisible(input: {
  goalStatus: string;
  sessionBlueprintId?: string | null;
  goalBlueprintId?: string | null;
  /** 提案列表请求是否已有结果（加载中不能断言"没有提案"）。 */
  proposalsLoaded: boolean;
  proposalCount: number;
}): boolean {
  if (!TERMINAL.has(input.goalStatus)) return false;
  if (!input.proposalsLoaded) return false;
  if (input.proposalCount <= 0) return false;
  return !!proposalHref(input.sessionBlueprintId || input.goalBlueprintId);
}