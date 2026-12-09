import type { Agent } from "@/lib/types";

// 四类全局内置角色的展示名。builtin_role 是稳定身份；type=steward 仅为旧行兜底。
export const BUILTIN_ROLE_LABEL: Record<string, string> = {
  steward: "管家",
  executor: "执行器",
  judge: "判读者",
  proposer: "提案者",
};

// 管家身份以 builtin_role 为准，兼容尚未回填 builtin_role 的旧 type=steward 行。
export function isSteward(a: Pick<Agent, "builtin_role" | "type">): boolean {
  return a.builtin_role === "steward" || a.type === "steward";
}

export function builtinRoleLabel(a: Pick<Agent, "builtin_role" | "type">): string {
  return BUILTIN_ROLE_LABEL[a.builtin_role] ?? (a.type === "steward" ? "管家" : "");
}