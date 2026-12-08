"use client";

import {
  useQuery,
  useMutation,
  useQueryClient,
  keepPreviousData,
} from "@tanstack/react-query";
import {
  listBlueprintProposals,
  getBlueprintProposalDiff,
  getBlueprintVersionDiff,
  approveBlueprintProposal,
  rejectBlueprintProposal,
  startNextRoundFromProposal,
  compareBlueprintAB,
  listRuntimes,
  createRuntime,
  deleteRuntime,
  getRuntimeModels,
  refreshRuntimeModels,
  listMachines,
  listSkills,
  createSkill,
  deleteSkill,
  configureSkillSource,
  clearSkillSource,
  checkSkillSync,
  installSkillFromRepo,
  runSkillSync,
  createSkillPullRequest,
  listHooks,
  createHook,
  getHook,
  updateHook,
  updateHookContent,
  testHook,
  deleteHook,
  listHookRuns,
  bindGoalHook,
  listGoalHooks,
  unbindGoalHook,
  bindDomainHook,
  listDomainHooks,
  unbindDomainHook,
  listAgents,
  createAgent,
  updateAgent,
  deleteAgent,
  getAgentDeleteImpact,
  listPinnedAgents,
  setAgentPin,
  listGoals,
  getGoal,
  createGoal,
  deleteGoal,
  assignGoal,
  cancelGoal,
  resolveGoalReview,
  reopenGoal,
  activateGoal,
  continueGoal,
  submitGoalReview,
  listGoalRuns,
  listGoalRunMessages,
  listGoalComments,
  listGoalTimeline,
  createGoalComment,
  listSquads,
  createSquad,
  deleteSquad,
  addSquadMember,
  listSquadMembers,
  ensureSquadDefaultWorkflow,
  listSquadRoles,
  registerSquadRole,
  removeSquadRole,
  listAllSquadRoles,
  updateSquad,
  removeSquadMember,
  listSchedules,
  createSchedule,
  updateSchedule,
  deleteSchedule,
  setScheduleEnabled,
  listScheduleRuns,
  listDomains,
  listSubGoals,
  listGoalWorkspace,
  listGoalArtifacts,
  listProjectWorkspace,
  listProjectArtifacts,
  listProjectAssetVersions,
  promoteProjectAsset,
  createSubGoal,
  listSubGoalVerifications,
  listGoalChanges,
  getDomain,
  createDomain,
  updateDomain,
  deleteDomain,
  getDomainWebhook,
  registerDomainWebhook,
  patchDomainAssignees,
  setDomainAcceptanceLevel,
  setDomainWebhookSecret,
  listConnections,
  listProjectSquads,
  listSquadProjects,
  addProjectSquad,
  removeProjectSquad,
  createSquadConnection,
  updateConnection,
  deleteConnection,
  getConnectionWebhook,
  registerConnectionWebhook,
  getImStatus,
  connectFeishu,
  disconnectFeishu,
  getPlatformSettings,
  savePlatformSettings,
  getGateStats,
  importTeam,
  listTemplates,
  getTemplate,
  refreshTemplates,
  applySquadTemplate,
  applyProjectTemplate,
  applyWorkflowTemplate,
  detachTemplate,
  getTemplateRepo,
  setTemplateRepo,
  listRsiSessions,
  getRsiSession,
  getRsiOverview,
  getTrainingLifecycle,
  getTaskUsage,
  listRsiRounds,
  updateRsiFinding,
  retryRsiSession,
  draftProposalFromFinding,
  getGoalWorkflow,
  listSquadWorkflows,
  listBlueprints,
  createBlueprint,
  deleteBlueprint,
  deleteBlueprintVersion,
  getBlueprint,
  getBlueprintGraph,
  newBlueprintDraft,
  updateBlueprintDraft,
  publishBlueprintVersion,
  listHeldGates,
  listPendingGates,
  getPlanAlignment,
  getEnvChanges,
  resolveHeldGate,
  listEvalSuites,
  createEvalSuite,
  getEvalSuite,
  addEvalCase,
  generateEvalCases,
  validateEvalCase,
  getEvalJob,
  listEvalJobs,
  waitEvalJob,
  freezeEvalSuite,
  listEvalRuns,
  getEvalTrainingStatus,
  saveEvalTrainingConfig,
  proposeEvalPatch,
} from "./api";
import { isTerminalEvalJobState } from "./eval-jobs";
import { useWSEvent } from "./ws";
import type {
  WSEvent,
  ApplySquadOverrides,
  ApplyProjectOverrides,
  ApplyWorkflowOverrides,
  RsiDetail,
  RsiRound,
  RsiSession,
  BlueprintDetail,
} from "./types";
import { removeVersionFromDetail } from "./draft-delete-feedback";

// ── Query keys ──
export const qk = {
  runtimes: ["runtimes"] as const,
  runtimeModels: (id: string) => ["runtimes", id, "models"] as const,
  machines: ["machines"] as const,
  skills: ["skills"] as const,
  hooks: ["hooks"] as const,
  hookRuns: (id: string) => ["hooks", id, "runs"] as const,
  goalHooks: (goalId: string) => ["hooks", "goal", goalId] as const,
  domainHooks: (projectId: string) => ["hooks", "domain", projectId] as const,
  agents: ["agents"] as const,
  pinnedAgents: ["agents", "pinned"] as const,
  agentDeleteImpact: (id: string) => ["agents", id, "delete-impact"] as const,
  goals: ["goals"] as const,
  goal: (id: string) => ["goals", id] as const,
  goalRuns: (goalId: string) => ["goals", goalId, "runs"] as const,
  goalComments: (goalId: string) => ["goals", goalId, "comments"] as const,
  goalTimeline: (goalId: string) => ["goals", goalId, "timeline"] as const,
  goalSubGoals: (goalId: string) => ["goals", goalId, "sub-goals"] as const,
  goalWorkspace: (goalId: string, path: string) => ["goals", goalId, "workspace", path] as const,
  goalArtifacts: (goalId: string) => ["goals", goalId, "artifacts"] as const,
  projectWorkspace: (projectId: string, path: string) => ["projects", projectId, "workspace", path] as const,
  projectArtifacts: (projectId: string) => ["projects", projectId, "artifacts"] as const,
  projectAssetVersions: (projectId: string) => ["projects", projectId, "asset-versions"] as const,
  goalChanges: (goalId: string) => ["goals", goalId, "changes"] as const,
  subGoalVerifications: (goalId: string, subGoalId: string) =>
    ["goals", goalId, "sub-goals", subGoalId, "verifications"] as const,
  heldGates: (goalId: string) => ["goals", goalId, "blueprint-gates"] as const,
  pendingGates: () => ["goal-gates"] as const,
  planAlignment: (goalId: string) => ["goals", goalId, "plan-alignment"] as const,
  envChanges: (goalId: string) => ["goals", goalId, "env-changes"] as const,
  blueprintProposals: (blueprintId: string) =>
    ["blueprints", blueprintId, "proposals"] as const,
  blueprintProposalDiff: (proposalId: string) =>
    ["blueprint-proposals", proposalId, "diff"] as const,
  blueprintVersionDiff: (baseId: string, targetId: string) =>
    ["blueprint-versions", baseId, "diff", targetId] as const,
  blueprintAB: (blueprintId: string, a: string, b: string) =>
    ["blueprints", blueprintId, "ab", a, b] as const,
  squads: ["squads"] as const,
  squad: (id: string) => ["squads", id] as const,
  squadMembers: (squadId: string) => ["squads", squadId, "members"] as const,
  squadRoles: (squadId: string) => ["squads", squadId, "roles"] as const,
  allSquadRoles: ["squad-roles"] as const,
  schedules: ["schedules"] as const,
  domains: ["domains"] as const,
  domain: (id: string) => ["domains", id] as const,
  domainWebhook: (id: string) => ["domainWebhook", id] as const,
  connections: ["connections"] as const,
  projectSquads: (projectId: string) => ["project-squads", projectId] as const,
  squadProjects: (squadId: string) => ["squad-projects", squadId] as const,
  connectionsBySquad: (squadId: string) => ["connections", { squad_id: squadId }] as const,
  connectionWebhook: (id: string) => ["connectionWebhook", id] as const,
  im: ["im"] as const,
  platformSettings: ["platform-settings"] as const,
  gateStats: ["gate-stats"] as const,
  rsiSessions: ["rsi", "sessions"] as const,
  rsiSession: (id: string) => ["rsi", "sessions", id] as const,
  rsiOverview: (days: number) => ["rsi", "overview", days] as const,
  trainingLifecycle: (projectId: string, days: number) => ["training", "lifecycle", projectId, days] as const,
  taskUsage: (days: number) => ["usage", "tasks", days] as const,
  rsiRounds: (id: string) => ["rsi", "sessions", id, "rounds"] as const,
  workflowGoal: (goalId: string) => ["workflows", "goals", goalId] as const,
  workflowSquad: (squadId: string, limit: number) =>
    ["workflows", "squads", squadId, limit] as const,
  // 工作流（Phase A）：列表 / 单体（含版本） / 规范图。
  blueprints: ["blueprints"] as const,
  blueprint: (id: string) => ["blueprints", id] as const,
  blueprintGraph: (versionId: string) => ["blueprints", "graph", versionId] as const,
  templates: ["templates"] as const,
  templateRepo: ["template-repo"] as const,
  templatesByType: (type: string) => ["templates", { type }] as const,
  template: (kind: string, id: string) => ["templates", kind, id] as const,
};

// ── Platform settings (M3) ──
export function usePlatformSettings() {
  return useQuery({ queryKey: qk.platformSettings, queryFn: getPlatformSettings });
}
export function useSavePlatformSettings() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: savePlatformSettings,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.platformSettings }),
  });
}

// ── Runtime hooks ──
export function useRuntimes() {
  return useQuery({ queryKey: qk.runtimes, queryFn: listRuntimes });
}
export function useRuntimeModels(id: string) {
  return useQuery({
    queryKey: qk.runtimeModels(id),
    queryFn: () => getRuntimeModels(id),
    enabled: !!id,
    staleTime: 60000,
  });
}
// Manual re-detection from the model dialog. The response IS the fresh
// catalog, so write it straight into useRuntimeModels' cache (the dialog
// re-renders without waiting for a GET) and refresh the runtime list, whose
// rows show the model count from runtime.models. Mutation data is the new
// RuntimeModels, so callers can also read detected_at from it.
export function useRefreshRuntimeModels() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (runtimeId: string) => refreshRuntimeModels(runtimeId),
    onSuccess: (data) => {
      qc.setQueryData(qk.runtimeModels(data.runtime_id), data);
      qc.invalidateQueries({ queryKey: qk.runtimes });
    },
  });
}
export function useMachines() {
  // 机器在线状态是全局共享的（侧栏管家门、运行环境页），轮询要有但要轻：
  // 后台标签页不轮询，间隔给到 15s——够快看出掉线，不至于每 10s 拖一次列表。
  return useQuery({
    queryKey: qk.machines,
    queryFn: listMachines,
    refetchInterval: 15_000,
    refetchIntervalInBackground: false,
  });
}
export function useSkills() {
  return useQuery({ queryKey: qk.skills, queryFn: listSkills });
}
export function useCreateSkill() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createSkill,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.skills }),
  });
}
export function useDeleteSkill() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteSkill,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.skills }),
  });
}

// ── Skill 远端仓库源同步（Feature A）──
// 写操作刷新技能列表：source/last_sync_* 列都在列表行上，check 结果由
// 组件本地 state 承载（无需 query 缓存失效）。
function invalidateSkillSync(qc: ReturnType<typeof useQueryClient>, _id: string) {
  qc.invalidateQueries({ queryKey: qk.skills });
}

export function useConfigureSkillSource() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: {
      id: string;
      body: { repo_url: string; provider?: string; branch?: string; path?: string; token?: string };
    }) => configureSkillSource(vars.id, vars.body),
    onSuccess: (_data, vars) => invalidateSkillSync(qc, vars.id),
  });
}

export function useClearSkillSource() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => clearSkillSource(id),
    onSuccess: (_data, id) => invalidateSkillSync(qc, id),
  });
}

// 轻量检查：ls-remote SHA vs 上次同步基线，一次网络往返，无 clone。
// 结果由调用方 setState 承载（SkillSyncDialog），远端探测失败（403/网络）
// 是业务结果，不自动重试。
export function useSkillSyncCheck() {
  return useMutation({
    mutationFn: (id: string) => checkSkillSync(id),
  });
}

// 从仓库安装新 skill：clone + 注册 + 绑源 + 记基线一步完成。
export function useInstallSkillFromRepo() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: {
      repo_url: string;
      provider?: string;
      branch?: string;
      path?: string;
      token?: string;
    }) => installSkillFromRepo(body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.skills });
      qc.invalidateQueries({ queryKey: qk.templates });
    },
  });
}

export function useRunSkillSync() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { id: string; direction: "pull" }) =>
      runSkillSync(vars.id, vars.direction),
    onSuccess: (_data, vars) => invalidateSkillSync(qc, vars.id),
  });
}

export function useCreateSkillPullRequest() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { id: string; title?: string; body?: string }) =>
      createSkillPullRequest(vars.id, { title: vars.title, body: vars.body }),
    onSuccess: (_data, vars) => invalidateSkillSync(qc, vars.id),
  });
}

// ── Hooks（生命周期钩子，spec: tmp/hooks-spec.md v0.2） ──
// 绑定行（goal/domain 生效集）与运行历史都挂在 ["hooks", …] 前缀下：
// hook:started / hook:completed 事件一次 invalidate 全部刷新。
export function useHookEvents() {
  const qc = useQueryClient();
  const invalidate = () => qc.invalidateQueries({ queryKey: qk.hooks });
  useWSEvent("hook:started", invalidate);
  useWSEvent("hook:completed", invalidate);
}

export function useHooks() {
  return useQuery({ queryKey: qk.hooks, queryFn: listHooks });
}
export function useCreateHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createHook,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.hooks }),
  });
}
export function useUpdateHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: {
      id: string;
      body: {
        name?: string;
        description?: string;
        interpreter?: string;
        timeout_sec?: number;
        enabled?: boolean;
        params?: Record<string, string>;
      };
    }) => updateHook(vars.id, vars.body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.hooks });
    },
  });
}
export function useUpdateHookContent() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { id: string; content: string }) =>
      updateHookContent(vars.id, { content: vars.content }),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.hooks }),
  });
}
export function useTestHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { id: string; event?: import("./types").HookEvent }) =>
      testHook(vars.id, vars.event ? { event: vars.event } : undefined),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.hooks }),
  });
}
export function useDeleteHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteHook,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.hooks }),
  });
}
export function useHookRuns(id: string, limit = 20, enabled = true) {
  return useQuery({
    queryKey: qk.hookRuns(id),
    queryFn: () => listHookRuns(id, limit),
    enabled,
  });
}
// goal 的生效集（domain 继承 + goal 级，goal 覆盖同 hook+event 的 domain 绑定）。
export function useGoalHooks(goalId: string, enabled = true) {
  return useQuery({
    queryKey: qk.goalHooks(goalId),
    queryFn: () => listGoalHooks(goalId),
    enabled,
  });
}
export function useBindGoalHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: {
      goalId: string;
      body: { hook_id: string; event: import("./types").HookEvent; seq?: number; params?: Record<string, string> };
    }) => bindGoalHook(vars.goalId, vars.body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goalHooks(vars.goalId) });
      qc.invalidateQueries({ queryKey: qk.hooks });
    },
  });
}
export function useUnbindGoalHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { goalId: string; bindingId: string }) =>
      unbindGoalHook(vars.goalId, vars.bindingId),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goalHooks(vars.goalId) });
      qc.invalidateQueries({ queryKey: qk.hooks });
    },
  });
}
export function useDomainHooks(projectId: string, enabled = true) {
  return useQuery({
    queryKey: qk.domainHooks(projectId),
    queryFn: () => listDomainHooks(projectId),
    enabled,
  });
}
export function useBindDomainHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: {
      projectId: string;
      body: { hook_id: string; event: import("./types").HookEvent; seq?: number; params?: Record<string, string> };
    }) => bindDomainHook(vars.projectId, vars.body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.domainHooks(vars.projectId) });
      qc.invalidateQueries({ queryKey: qk.hooks });
    },
  });
}
export function useUnbindDomainHook() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (vars: { projectId: string; bindingId: string }) =>
      unbindDomainHook(vars.projectId, vars.bindingId),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.domainHooks(vars.projectId) });
      qc.invalidateQueries({ queryKey: qk.hooks });
    },
  });
}
export function useCreateRuntime() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createRuntime,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.runtimes }),
  });
}
export function useDeleteRuntime() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteRuntime,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.runtimes }),
  });
}

// ── Agent hooks ──
export function useAgents() {
  return useQuery({ queryKey: qk.agents, queryFn: listAgents });
}
export function useCreateAgent() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createAgent,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.agents }),
  });
}
export function useUpdateAgent() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: { id: string; name: string; runtime_id: string; system_prompt: string; model: string; env: Record<string, string>; max_concurrent: number }) =>
      updateAgent(id, body),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.agents }),
  });
}

export function useDeleteAgent() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteAgent,
    onSuccess: () => {
      // Deleting an agent cleans up its pin row server-side; refresh both.
      qc.invalidateQueries({ queryKey: qk.agents });
      qc.invalidateQueries({ queryKey: qk.pinnedAgents });
    },
  });
}

// useAgentDeleteImpact fetches the pre-delete impact report for the delete
// confirm dialog. Disabled while no agent is selected (dialog closed); the
// dialog opens only after a click, so one fetch per open (staleTime keeps a
// quick cancel→reopen from re-hitting the API, refetch on open is fine).
export function useAgentDeleteImpact(id: string | null) {
  return useQuery({
    queryKey: qk.agentDeleteImpact(id ?? ""),
    queryFn: () => getAgentDeleteImpact(id as string),
    enabled: !!id,
    staleTime: 5_000,
    retry: false,
  });
}

// ── Agent pin (sidebar) hooks ──
// usePinnedAgents returns the pinned agent id set. Pair with useAgents: the
// page renders each agent's pin button state from pinnedSet.has(a.id).
export function usePinnedAgents() {
  return useQuery({ queryKey: qk.pinnedAgents, queryFn: listPinnedAgents });
}
// useSetAgentPin toggles one agent's pin. Invalidates the pinned set so the
// sidebar + the full list's button states flip immediately.
export function useSetAgentPin() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, pinned }: { id: string; pinned: boolean }) => setAgentPin(id, pinned),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.pinnedAgents }),
  });
}

// ── Goal hooks ──
export function useGoals() {
  return useQuery({ queryKey: qk.goals, queryFn: listGoals });
}
export function useGoal(id: string) {
  return useQuery({ queryKey: qk.goal(id), queryFn: () => getGoal(id) });
}
export function useCreateGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createGoal,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.goals }),
  });
}
export function useDeleteGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteGoal,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.goals }),
  });
}
export function useAssignGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: { id: string; assignee_type: string; assignee_id: string; handoff_note?: string }) =>
      assignGoal(id, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.goals });
    },
  });
}
export function useCancelGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: cancelGoal,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.goals });
      // Cancel now skips parked blueprint nodes, so the global gate feed and
      // nav badge must refresh without waiting for the 15s poll.
      qc.invalidateQueries({ queryKey: qk.pendingGates() });
    },
  });
}
export function useReopenGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => reopenGoal(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.goals });
    },
  });
}
export function useActivateGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: activateGoal,
    onSuccess: (_data, id) => {
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.goal(id) });
    },
  });
}
// Continue a paused goal (run stopped, goal still active): enqueues a fresh
// owner run. Invalidate runs + goal so the runs panel + the "正在执行" chip flip.
export function useContinueGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: continueGoal,
    onSuccess: (_data, id) => {
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.goal(id) });
      qc.invalidateQueries({ queryKey: ["goals", id, "runs"] });
    },
  });
}
// Explicit submit-for-review (contract task 8.2): the goal flips active→review
// and waits for a human decision. Invalidate goal/goals/timeline so the card,
// list chip and feed all show the review state.
export function useSubmitGoalReview() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, reason }: { id: string; reason?: string }) =>
      submitGoalReview(id, reason),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.goal(vars.id) });
      qc.invalidateQueries({ queryKey: qk.goalTimeline(vars.id) });
    },
  });
}
export function useResolveGoalReview() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: { id: string; decision: "approve" | "reject" | "redirect"; reason?: string }) =>
      resolveGoalReview(id, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.goal(vars.id) });
    },
  });
}

// ── Run hooks ──
export function useGoalRuns(goalId: string) {
  return useQuery({
    queryKey: qk.goalRuns(goalId),
    queryFn: () => listGoalRuns(goalId),
  });
}
export function useGoalRunMessages(goalId: string, runId: string, enabled = true) {
  return useQuery({
    queryKey: ["goal-runs", runId, "messages"],
    queryFn: () => listGoalRunMessages(goalId, runId),
    enabled: enabled && !!runId,
  });
}

// ── Sub-goal hooks ──
export function useSubGoals(goalId: string) {
  return useQuery({
    queryKey: qk.goalSubGoals(goalId),
    queryFn: () => listSubGoals(goalId),
  });
}
export function useCreateSubGoal() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ goalId, ...body }: { goalId: string; title: string; description?: string; assignee_id: string; verifier_id?: string; depends_on?: string[] }) =>
      createSubGoal(goalId, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goalSubGoals(vars.goalId) });
      qc.invalidateQueries({ queryKey: qk.goalChanges(vars.goalId) });
    },
  });
}

// A sub-goal's verification rounds — fetched lazily when its row expands.
export function useSubGoalVerifications(goalId: string, subGoalId: string, enabled = true) {
  return useQuery({
    queryKey: qk.subGoalVerifications(goalId, subGoalId),
    queryFn: () => listSubGoalVerifications(goalId, subGoalId),
    enabled: enabled && !!subGoalId,
  });
}

// ── Change hooks (v2) ──
export function useGoalChanges(goalId: string) {
  return useQuery({
    queryKey: qk.goalChanges(goalId),
    queryFn: () => listGoalChanges(goalId),
  });
}

// Scratch goal workspace: browse the durable project dir (materials/outputs).
// Poll while the goal runs so products appear without a manual refresh.
export function useGoalWorkspace(goalId: string, path: string) {
  return useQuery({
    queryKey: qk.goalWorkspace(goalId, path),
    queryFn: () => listGoalWorkspace(goalId, path),
    refetchInterval: 5000,
  });
}

// Frozen node outputs (declared artifact contract). Poll while the goal runs.
export function useGoalArtifacts(goalId: string) {
  return useQuery({
    queryKey: qk.goalArtifacts(goalId),
    queryFn: () => listGoalArtifacts(goalId),
    refetchInterval: 5000,
  });
}

// Project-level workspace: materials/ (pinned inputs), assets/ (promoted) and
// the goal list. Only scratch projects expose it.
export function useProjectWorkspace(projectId: string, path: string) {
  return useQuery({
    queryKey: qk.projectWorkspace(projectId, path),
    queryFn: () => listProjectWorkspace(projectId, path),
  });
}

export function useProjectArtifacts(projectId: string) {
  return useQuery({
    queryKey: qk.projectArtifacts(projectId),
    queryFn: () => listProjectArtifacts(projectId),
    refetchInterval: 10000,
  });
}

export function useProjectAssetVersions(projectId: string) {
  return useQuery({
    queryKey: qk.projectAssetVersions(projectId),
    queryFn: () => listProjectAssetVersions(projectId),
  });
}

export function usePromoteProjectAsset(projectId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: { artifact_id: string; path: string; note?: string }) =>
      promoteProjectAsset(projectId, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.projectAssetVersions(projectId) });
      qc.invalidateQueries({ queryKey: ["projects", projectId, "workspace"] });
    },
  });
}

// ── Comment hooks ──
export function useGoalComments(goalId: string) {
  return useQuery({
    queryKey: qk.goalComments(goalId),
    queryFn: () => listGoalComments(goalId),
  });
}
export function useGoalTimeline(goalId: string) {
  return useQuery({
    queryKey: qk.goalTimeline(goalId),
    queryFn: () => listGoalTimeline(goalId),
  });
}
export function useCreateGoalComment() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ goalId, ...body }: { goalId: string; author_type: string; author_id: string; content: string; parent_id?: string }) =>
      createGoalComment(goalId, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.goalComments(vars.goalId) });
    },
  });
}

// ── Squad hooks ──
export function useSquads() {
  return useQuery({ queryKey: qk.squads, queryFn: listSquads });
}
export function useCreateSquad() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createSquad,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.squads });
      // 后端在建小队时同时生成默认工作流；刷新工作流列表，引导里的
      // 「工作流」步骤和任务表单的可选列表才会立刻对上。
      qc.invalidateQueries({ queryKey: ["blueprints"] });
    },
  });
}
export function useDeleteSquad() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteSquad,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.squads }),
  });
}

// 历史小队/模板小队缺默认工作流时的修复入口：成功后会同时刷新小队与
// 工作流列表，任务表单下一次选择这支小队就能拿到默认工作流。
export function useEnsureSquadDefaultWorkflow() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (squadId: string) => ensureSquadDefaultWorkflow(squadId),
    onSuccess: (_data, squadId) => {
      qc.invalidateQueries({ queryKey: qk.squads });
      qc.invalidateQueries({ queryKey: qk.squad(squadId) });
      qc.invalidateQueries({ queryKey: ["blueprints"] });
    },
  });
}
export function useSquadMembers(squadId: string) {
  return useQuery({
    queryKey: qk.squadMembers(squadId),
    queryFn: () => listSquadMembers(squadId),
    // 新建工作流时还没选小队；没有 id 就不要去打 /squads//members。
    enabled: Boolean(squadId),
  });
}
export function useAddSquadMember() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ squadId, ...body }: { squadId: string; member_type: string; member_id: string; role?: string }) =>
      addSquadMember(squadId, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.squadMembers(vars.squadId) });
    },
  });
}

// ── Squad role vocabulary registry (proposal §11.8) ──

export function useSquadRoles(squadId: string) {
  return useQuery({
    queryKey: qk.squadRoles(squadId),
    queryFn: () => listSquadRoles(squadId),
  });
}
export function useAllSquadRoles() {
  return useQuery({
    queryKey: qk.allSquadRoles,
    queryFn: () => listAllSquadRoles(),
  });
}
export function useRegisterSquadRole() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ squadId, ...body }: { squadId: string; name: string; description?: string }) =>
      registerSquadRole(squadId, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.squadRoles(vars.squadId) });
      qc.invalidateQueries({ queryKey: qk.allSquadRoles });
    },
  });
}
export function useRemoveSquadRole() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ squadId, name }: { squadId: string; name: string }) =>
      removeSquadRole(squadId, name),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.squadRoles(vars.squadId) });
      qc.invalidateQueries({ queryKey: qk.allSquadRoles });
    },
  });
}

export function useUpdateSquad() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: { id: string; name: string; description: string; leader_id: string; instructions: string; default_workflow_id?: string }) =>
      updateSquad(id, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.squads });
    },
  });
}

export function useRemoveSquadMember() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ squadId, memberId }: { squadId: string; memberId: string }) =>
      removeSquadMember(squadId, memberId),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.squadMembers(vars.squadId) });
    },
  });
}

// ── Domain hooks ──
export function useDomains() {
  return useQuery({ queryKey: qk.domains, queryFn: listDomains });
}
export function useDomain(id: string) {
  return useQuery({ queryKey: qk.domain(id), queryFn: () => getDomain(id), enabled: !!id });
}
export function useCreateDomain() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createDomain,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.domains }),
  });
}
export function useUpdateDomain() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, body }: { id: string; body: Parameters<typeof updateDomain>[1] }) =>
      updateDomain(id, body),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.domains }),
  });
}
export function useDeleteDomain() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteDomain,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.domains }),
  });
}
export function useSetDomainAcceptanceLevel() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, level }: { id: string; level: string }) =>
      setDomainAcceptanceLevel(id, level),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.domains });
      qc.invalidateQueries({ queryKey: qk.domain(vars.id) });
    },
  });
}

// ── Domain webhook hooks ──
// The panel stays "alive": the host's hook state and the delivery log are
// re-polled while it is open (a real delivery may land at any moment).
export function useDomainWebhook(id: string, enabled = true) {
  return useQuery({
    queryKey: qk.domainWebhook(id),
    queryFn: () => getDomainWebhook(id),
    enabled: enabled && !!id,
    refetchInterval: 15000,
  });
}
export function useRegisterDomainWebhook(id: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: Parameters<typeof registerDomainWebhook>[1]) => registerDomainWebhook(id, body),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.domainWebhook(id) }),
  });
}
// Setting/clearing the repo secret changes three views: the domain list
// badge, the single domain (webhook_secret field) and this status endpoint
// (secret_source / secret_set / hooks).
export function useSetDomainWebhookSecret(id: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (secret: string) => setDomainWebhookSecret(id, secret),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.domains });
      qc.invalidateQueries({ queryKey: qk.domain(id) });
      qc.invalidateQueries({ queryKey: qk.domainWebhook(id) });
    },
  });
}
// Patches only the four routing fields (skips the git-connectivity gate).
// `id` is optional so a page that owns one domain can pass it at the hook
// level; otherwise the per-call projectId is used for invalidation.
export function usePatchDomainAssignees(id?: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ projectId, ...body }: { projectId: string } & Parameters<typeof patchDomainAssignees>[1]) =>
      patchDomainAssignees(projectId, body),
    onSuccess: (_data, vars) => {
      const did = id || vars.projectId;
      qc.invalidateQueries({ queryKey: qk.domains });
      qc.invalidateQueries({ queryKey: qk.domain(did) });
      qc.invalidateQueries({ queryKey: qk.domainWebhook(did) });
    },
  });
}

// ── Connection hooks（仓库连接：每条连接独立 webhook + secret） ──
// A squad-scoped key lives under the same ["connections"] prefix, so every
// mutation invalidates both the global list and any open squad's filtered view.
export function useProjectSquads(projectId: string) {
  return useQuery({
    queryKey: qk.projectSquads(projectId),
    queryFn: () => listProjectSquads(projectId),
    enabled: !!projectId,
  });
}
export function useSquadProjects(squadId?: string) {
  return useQuery({
    queryKey: qk.squadProjects(squadId ?? ""),
    queryFn: () => listSquadProjects(squadId!),
    enabled: !!squadId,
  });
}
export function useAddProjectSquad() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ projectId, squadId }: { projectId: string; squadId: string }) =>
      addProjectSquad(projectId, squadId),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.projectSquads(vars.projectId) });
      qc.invalidateQueries({ queryKey: qk.domains });
    },
  });
}
export function useRemoveProjectSquad() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ projectId, squadId }: { projectId: string; squadId: string }) =>
      removeProjectSquad(projectId, squadId),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.projectSquads(vars.projectId) });
      qc.invalidateQueries({ queryKey: qk.domains });
    },
  });
}
export function useConnections(squadId?: string) {
  return useQuery({
    queryKey: squadId ? qk.connectionsBySquad(squadId) : qk.connections,
    queryFn: () => listConnections(squadId),
  });
}
export function useCreateConnection() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ squadId, ...body }: { squadId: string; project_id: string; events?: string[]; secret?: string }) =>
      createSquadConnection(squadId, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.connections });
      // 创建 connection 同时把小队加入项目（project_squad）；项目详情的
      // 小队卡与 legacy assignee 视图都要刷新。
      qc.invalidateQueries({ queryKey: ["project-squads"] });
      qc.invalidateQueries({ queryKey: qk.domains });
    },
  });
}
export function useUpdateConnection() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: { id: string; events?: string[]; secret?: string }) =>
      updateConnection(id, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.connections });
      qc.invalidateQueries({ queryKey: qk.connectionWebhook(vars.id) });
    },
  });
}
export function useDeleteConnection() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteConnection,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.connections }),
  });
}
// The status endpoint stays alive while a card is open: a real delivery can
// land at any moment, and the host hook list is what "已注册/缺事件" derives from.
export function useConnectionWebhook(id: string, enabled = true) {
  return useQuery({
    queryKey: qk.connectionWebhook(id),
    queryFn: () => getConnectionWebhook(id),
    enabled: enabled && !!id,
    refetchInterval: 15000,
  });
}
export function useRegisterConnectionWebhook(id: string) {
  const qc = useQueryClient();
  return useMutation({
    // id 可随变量覆盖：新建弹窗在拿到 create 响应之前并不知道 connection id。
    mutationFn: ({ id: target, ...body }: { id?: string; url: string; events?: string[] }) =>
      registerConnectionWebhook(target || id, body),
    onSuccess: (_data, vars) => {
      qc.invalidateQueries({ queryKey: qk.connectionWebhook(vars.id || id) });
      qc.invalidateQueries({ queryKey: qk.connections });
    },
  });
}

// ── Gate health hooks ──
export function useGateStats() {
  return useQuery({ queryKey: qk.gateStats, queryFn: getGateStats });
}

// ── IM hooks ──
export function useImStatus() {
  return useQuery({
    queryKey: qk.im,
    queryFn: getImStatus,
    refetchInterval: 3000, // the connect flow advances server-side (QR → connected)
  });
}
export function useConnectFeishu() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: connectFeishu,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.im }),
  });
}
export function useDisconnectFeishu() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: disconnectFeishu,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.im }),
  });
}

// ── Schedule hooks ──
export function useSchedules() {
  return useQuery({ queryKey: qk.schedules, queryFn: listSchedules });
}
export function useCreateSchedule() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createSchedule,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.schedules }),
  });
}
export function useUpdateSchedule() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...body }: Parameters<typeof updateSchedule>[1] & { id: string }) =>
      updateSchedule(id, body),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.schedules }),
  });
}
export function useDeleteSchedule() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: deleteSchedule,
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.schedules }),
  });
}
export function useSetScheduleEnabled() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) => setScheduleEnabled(id, enabled),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.schedules }),
  });
}
// A schedule's firing history — fetched lazily when its detail opens.
export function useScheduleRuns(scheduleId: string, enabled = true) {
  return useQuery({
    queryKey: ["schedules", scheduleId, "runs"],
    queryFn: () => listScheduleRuns(scheduleId),
    enabled: enabled && !!scheduleId,
  });
}

// ── Team import hooks ──
export function useImportTeam() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: importTeam,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.agents });
      qc.invalidateQueries({ queryKey: qk.squads });
      qc.invalidateQueries({ queryKey: qk.skills });
      qc.invalidateQueries({ queryKey: qk.domains });
    },
  });
}

// ── Template hooks (GitCode YAML template library + apply) ──
// type filters the list: "squad" | "project" | undefined (all). The cache key
// carries the type so switching the tab refetches independently.
export function useTemplates(type?: string) {
  return useQuery({
    queryKey: type ? qk.templatesByType(type) : qk.templates,
    queryFn: () => listTemplates(type),
  });
}
// One template's full detail (metadata + raw YAML + decoded spec). Fetched
// lazily when a template's apply dialog opens.
export function useTemplate(kind: string, id: string, enabled = true) {
  return useQuery({
    queryKey: qk.template(kind, id),
    queryFn: () => getTemplate(kind, id),
    enabled: enabled && !!id,
  });
}
// Force-refetch the template repo (private repos pass a token). On success
// invalidate the list + any open detail so the new snapshot shows.
export function useRefreshTemplates() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (token?: string) => refreshTemplates(token),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.templates });
    },
  });
}
// The configured practice-library source. Kept separate from the template
// list so the “configure source” empty state can render before any fetch.
export function useTemplateRepo() {
  return useQuery({ queryKey: qk.templateRepo, queryFn: getTemplateRepo });
}

export function useSetTemplateRepo() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: setTemplateRepo,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.templateRepo });
      qc.invalidateQueries({ queryKey: qk.templates });
    },
  });
}

// Apply a squad template: agents (+embedded skills) → squad → members.
// On success invalidate agents/squads (the apply created platform rows).
export function useApplySquadTemplate() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, body }: { id: string; body: ApplySquadOverrides }) =>
      applySquadTemplate(id, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.agents });
      qc.invalidateQueries({ queryKey: qk.squads });
      qc.invalidateQueries({ queryKey: qk.skills });
      // The team apply also creates the squad's default workflow.
      qc.invalidateQueries({ queryKey: ["blueprints"] });
    },
  });
}
// Apply a project template: repo → domain → team → goals → schedules. On
// success invalidate every root the apply may have created.
export function useApplyProjectTemplate() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, body }: { id: string; body: ApplyProjectOverrides }) =>
      applyProjectTemplate(id, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.domains });
      qc.invalidateQueries({ queryKey: qk.agents });
      qc.invalidateQueries({ queryKey: qk.squads });
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.schedules });
      qc.invalidateQueries({ queryKey: qk.templates });
      qc.invalidateQueries({ queryKey: ["blueprints"] });
    },
  });
}

// Apply a workflow template: creates a squad-owned blueprint and publishes v1.
// Invalidate the workflow/blueprint lists so the copy appears immediately.
export function useApplyWorkflowTemplate() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, body }: { id: string; body: ApplyWorkflowOverrides }) =>
      applyWorkflowTemplate(id, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.blueprints });
      qc.invalidateQueries({ queryKey: qk.squads });
      qc.invalidateQueries({ queryKey: qk.templates });
    },
  });
}

// 解除加入只改徽标簿记，不改副本；刷新模板列表即可让按钮重新可点。
export function useDetachTemplate() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ kind, id }: { kind: string; id: string }) => detachTemplate(kind, id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.templates });
    },
  });
}


// ── WebSocket event → cache invalidation ──
export function useGoalEvents() {
  const qc = useQueryClient();
  // Goal-scoped events: invalidate the list AND the specific goal's detail —
  // the detail page (attention badge, handoff note, review state) must not
  // go stale until a page reload. Payloads carry goal_id (goal:created and
  // goal:assigned carry the Goal struct under `id` instead).
  const invalidateGoal = (p: WSEvent["payload"]) => {
    qc.invalidateQueries({ queryKey: qk.goals });
    const m = p as Record<string, unknown> | undefined;
    const id = m?.goal_id ?? m?.id;
    if (typeof id === "string" && id) {
      qc.invalidateQueries({ queryKey: qk.goal(id) });
      qc.invalidateQueries({ queryKey: qk.goalChanges(id) });
    }
  };
  useWSEvent("goal:created", invalidateGoal);
  useWSEvent("goal:assigned", invalidateGoal);
  useWSEvent("goal:finished", invalidateGoal);
  useWSEvent("goal:retrying", invalidateGoal);
  useWSEvent("goal:retry_failed", invalidateGoal);
  useWSEvent("goal:deleted", invalidateGoal);
  useWSEvent("goal:reviewing", invalidateGoal);
  useWSEvent("goal:approved", invalidateGoal);
  useWSEvent("goal:review_resolved", invalidateGoal);
  useWSEvent("goal:delivered", invalidateGoal);
  useWSEvent("goal:deliver_failed", invalidateGoal);
  // run.terminal re-derives the goal's attention (the Coordinator persists
  // it) — the detail badge follows without a reload. NOTE the dot: the
  // backend publishes "run.terminal" (P1-2, 决策 6-15⑧).
  useWSEvent("run.terminal", (p) => {
    const m = p as Record<string, unknown> | undefined;
    const id = m?.goal_id;
    if (typeof id === "string" && id) {
      qc.invalidateQueries({ queryKey: qk.goal(id) });
      qc.invalidateQueries({ queryKey: qk.goalRuns(id) });
      qc.invalidateQueries({ queryKey: qk.goalChanges(id) });
      qc.invalidateQueries({ queryKey: qk.goalTimeline(id) });
    }
  });
  // The review window's PHASE derives from the goal's review runs (决策 6-19
  // 延伸): claim flips awaiting_review → reviewing, terminal flips to
  // awaiting_approval. The goal row and the runs panel refresh together so
  // the phase badge and the approval gating follow live.
  const invalidateRuns = (p: WSEvent["payload"]) => {
    const m = p as Record<string, unknown> | undefined;
    const id = m?.goal_id;
    if (typeof id === "string" && id) {
      qc.invalidateQueries({ queryKey: qk.goal(id) });
      qc.invalidateQueries({ queryKey: qk.goalRuns(id) });
      qc.invalidateQueries({ queryKey: qk.goals });
      // timeline 也必须刷新——否则 run 取消后执行 flow 卡/状态条仍从
      // 旧数据里读到 run_status:"running"，脉冲钉在已取消的 run 上。
      qc.invalidateQueries({ queryKey: qk.goalTimeline(id) });
    }
  };
  useWSEvent("run:claimed", invalidateRuns);
  useWSEvent("run:enqueued", invalidateRuns);
  useWSEvent("run:cancelled", invalidateRuns);
  // change.* events re-derive attention too, and refresh the change panel.
  useWSEvent("change.ready", invalidateGoal);
  useWSEvent("change.integrated", invalidateGoal);
  useWSEvent("change.conflict", invalidateGoal);
  // Agent lifecycle events
  useWSEvent("agent:created", () => qc.invalidateQueries({ queryKey: qk.agents }));
  useWSEvent("agent:deleted", () => {
    qc.invalidateQueries({ queryKey: qk.agents });
    qc.invalidateQueries({ queryKey: qk.pinnedAgents });
  });
  // Pin toggle: another tab/session changed pin state — refresh the set so
  // the sidebar + button states follow live without a reload.
  useWSEvent("agent:pin_changed", () => qc.invalidateQueries({ queryKey: qk.pinnedAgents }));
  // Squad events — the member events invalidate the whole "squads" prefix so
  // an open squad detail page sees roster changes too (P1-2, 决策 6-15⑧).
  useWSEvent("squad:created", () => qc.invalidateQueries({ queryKey: qk.squads }));
  useWSEvent("squad:deleted", () => qc.invalidateQueries({ queryKey: qk.squads }));
  useWSEvent("squad:member_added", () => qc.invalidateQueries({ queryKey: ["squads"] }));
  useWSEvent("squad:member_removed", () => qc.invalidateQueries({ queryKey: ["squads"] }));
  // Schedule events
  useWSEvent("schedule:created", () => qc.invalidateQueries({ queryKey: qk.schedules }));
  // Domain events
  useWSEvent("domain:created", () => qc.invalidateQueries({ queryKey: qk.domains }));
  useWSEvent("domain:deleted", () => qc.invalidateQueries({ queryKey: qk.domains }));
  // Team import events
  useWSEvent("team:imported", () => {
    qc.invalidateQueries({ queryKey: qk.agents });
    qc.invalidateQueries({ queryKey: qk.squads });
    qc.invalidateQueries({ queryKey: qk.skills });
    qc.invalidateQueries({ queryKey: qk.domains });
    qc.invalidateQueries({ queryKey: ["team-import"] });
  });
  useWSEvent("team:import_failed", () => qc.invalidateQueries({ queryKey: ["team-import"] }));
}

// ── RSI 训练分析 hooks ──
// 列表/详情不做服务端筛选：单机规模下会话只有几十上百条，客户端筛更跟手，
// 也避免状态筛选切换时整页转圈。
export function useRsiSessions() {
  return useQuery({
    queryKey: qk.rsiSessions,
    queryFn: () => listRsiSessions(),
    // 有会话还在等待/分析时，列表每 10s 刷新一次，状态自己走完；
    // 全部终态就停，避免常驻轮询。
    refetchInterval: (query) => {
      const rows = query.state.data as RsiSession[] | undefined;
      const active = rows?.some((s) => s.status === "waiting" || s.status === "analyzing");
      return active ? 10_000 : false;
    },
  });
}
export function useRsiDetail(id: string) {
  return useQuery({
    queryKey: qk.rsiSession(id),
    queryFn: () => getRsiSession(id),
    enabled: !!id,
    // 终态前 5s 轮询：analyzing 是后台 job，状态会自己往前走。
    // 终态（ready/failed/skipped）停轮询，别让详情页一直打后端。
    refetchInterval: (query) => {
      const status = (query.state.data as RsiDetail | undefined)?.session?.status;
      return status === "waiting" || status === "analyzing" ? 5000 : false;
    },
  });
}
export function useRsiOverview(days = 30) {
  return useQuery({ queryKey: qk.rsiOverview(days), queryFn: () => getRsiOverview(days) });
}
/**
 * 优化轮次账本。轮次只在分析完成后追加，所以会话还在 waiting/analyzing 时
 * 由详情页传 active=true 做轮询；终态后停掉（手动重跑会被 invalidate 重新拉取）。
 */
export function useRsiRounds(id: string, active = false) {
  return useQuery({
    queryKey: qk.rsiRounds(id),
    queryFn: () => listRsiRounds(id),
    enabled: !!id,
    refetchInterval: active ? 5000 : false,
  });
}
export function useUpdateRsiFinding() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ id, status }: { id: string; status: "confirmed" | "dismissed" }) =>
      updateRsiFinding(id, status),
    // 确认/忽略改变 detail 里的 finding 状态与列表里的 finding_count，
    // 统一刷 "rsi" 前缀（数量少，不做逐 key 维护）。
    onSuccess: () => qc.invalidateQueries({ queryKey: ["rsi"] }),
  });
}
export function useRetryRsiSession() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: retryRsiSession,
    onSuccess: () => qc.invalidateQueries({ queryKey: ["rsi"] }),
  });
}
// Phase C：单条发现 → 待审提案。成功后要刷两处：迭代的 findings
// （proposal_id 变了 → 按钮变"查看提案"）和该工作流的提案列表（工作流页）。
// 不吞错误：mutation 的 error 由调用点直接渲染给用户。
export function useDraftProposalFromFinding() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (findingId: string) => draftProposalFromFinding(findingId),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["rsi"] });
      qc.invalidateQueries({ queryKey: ["blueprints"] });
      qc.invalidateQueries({ queryKey: ["blueprintProposals"] });
    },
  });
}

// ── 编排图（W-RSI v2） ──
// live 图只读；goal 详情打开时拉一次，切回窗口时 TanStack 会自动 refetch。
export function useGoalWorkflow(goalId: string) {
  return useQuery({
    queryKey: qk.workflowGoal(goalId),
    queryFn: () => getGoalWorkflow(goalId),
    enabled: !!goalId,
  });
}

// squad 近期 goal 的编排摘要；列表页只需要前 10 条。
export function useSquadWorkflows(squadId: string, limit = 10) {
  return useQuery({
    queryKey: qk.workflowSquad(squadId, limit),
    queryFn: () => listSquadWorkflows(squadId, limit),
    enabled: !!squadId,
  });
}

// ── 工作流（Phase A，docs/BLUEPRINT-PROPOSAL.md）：结构化编排权威 ──
// 只读查询；写操作（新草稿/改草稿/发布）走 mutation 后失效 blueprints 键。

// 工作流列表（列表页）。
export function useBlueprints(squadId?: string, projectId?: string) {
  return useQuery({
    queryKey: [...qk.blueprints, { squadId: squadId ?? "", projectId: projectId ?? "" }],
    queryFn: () => listBlueprints(squadId, projectId),
  });
}

// 创建工作流（新工作流页）：保存即校验，服务端 400 的逐条原因原样透传给表单。
export function useCreateBlueprint() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: { name: string; description?: string; content: string; squad_id: string }) =>
      createBlueprint(body),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["blueprints"] }),
  });
}

// 单个工作流 + 其版本列表（详情页）。keepPreviousData：发布/开草稿后
// invalidate 刷新时旧内容保持挂载，不闪骨架屏（m01573「页面刷新了一下」）。
export function useBlueprint(id: string) {
  return useQuery({
    queryKey: qk.blueprint(id),
    queryFn: () => getBlueprint(id),
    enabled: !!id,
    placeholderData: keepPreviousData,
  });
}

// 一个版本的规范图（WorkflowGraph 形状，复用 workflow-graph 渲染）。
// keepPreviousData：切换版本按钮时保留上一张图，避免整图闪空白。
export function useBlueprintGraph(versionId: string) {
  return useQuery({
    queryKey: qk.blueprintGraph(versionId),
    queryFn: () => getBlueprintGraph(versionId),
    enabled: !!versionId,
    placeholderData: keepPreviousData,
  });
}

// 删除工作流（列表页与详情页共用）：成功后失效整棵 blueprints 键。
export function useDeleteBlueprint() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => deleteBlueprint(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["blueprints"] }),
  });
}

// 删除草稿版本（乱填草稿的清理口）：已发布/被引用的情况由服务端 409 拒绝。
// 删除草稿版本（乱填草稿的清理口）：已发布/被引用的情况由服务端 409 拒绝。
// 成功时先把该版本从详情缓存摘掉：删除接口已返回成功，版面不必等下一次
// refetch 才更新（刷新延迟/失败时草稿仍留着，等于「删了没删」）。
export function useDeleteBlueprintVersion(blueprintId?: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (versionId: string) => deleteBlueprintVersion(versionId),
    onSuccess: (_data, versionId) => {
      if (blueprintId) {
        qc.setQueryData<BlueprintDetail>(qk.blueprint(blueprintId), (prev) =>
          removeVersionFromDetail(prev, versionId)
        );
      }
      return qc.invalidateQueries({ queryKey: ["blueprints"] });
    },
  });
}

// 开新草稿（从最新版本 fork 出 v+1 draft）。
export function useNewBlueprintDraft(id: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (changelog: string) => newBlueprintDraft(id, changelog),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["blueprints"] }),
  });
}

// 更新草稿内容（发布门会全量校验 V1–V6）。
export function useUpdateBlueprintDraft() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (p: { versionId: string; content: string }) =>
      updateBlueprintDraft(p.versionId, p.content),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["blueprints"] }),
  });
}

// 发布（draft → published，内容自此不可变）。
export function usePublishBlueprintVersion() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (p: { versionId: string; changelog: string }) =>
      publishBlueprintVersion(p.versionId, p.changelog),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["blueprints"] }),
  });
}

// ── 工作流人工门（B-3，§4.2）──
// goal 详情页决策卡：listHeldGates 只列 OPEN 的门（held，等人拍板）；
// 拍板后失效 goal 全家桶（goal 状态、编排图、子任务、决策卡本身都要刷新
// —— 被拍板释放的分支会让执行图立刻变化）。
export function useHeldGates(goalId: string | null) {
  return useQuery({
    queryKey: qk.heldGates(goalId!),
    queryFn: () => listHeldGates(goalId!),
    enabled: !!goalId,
  });
}

// 全局待审核门：工作台与导航共用。15s 轮询足够——人工门本来就是异步的，
// 但审核延迟直接卡住执行，所以别等到用户手动刷新。
export function usePendingGates() {
  return useQuery({
    queryKey: qk.pendingGates(),
    queryFn: listPendingGates,
    refetchInterval: 15_000,
    refetchIntervalInBackground: false,
  });
}

// 计划 vs 实际对账（BUG-4）：偏离是常态信号，不轮询；goal 事件刷新够用。
export function usePlanAlignment(goalId: string | null) {
  return useQuery({
    queryKey: qk.planAlignment(goalId!),
    queryFn: () => getPlanAlignment(goalId!),
    enabled: !!goalId,
  });
}

export function useEnvChanges(goalId: string | null) {
  return useQuery({
    queryKey: qk.envChanges(goalId!),
    queryFn: () => getEnvChanges(goalId!),
    enabled: !!goalId,
  });
}

export function useResolveHeldGate(goalId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (p: { nodeKey: string; action: string; reason?: string }) =>
      resolveHeldGate(goalId, p.nodeKey, { action: p.action, reason: p.reason }),
    onSuccess: () => {
      // 全家桶：goal 状态、编排图、子任务、决策卡本身都要刷新
      // ——被拍板释放的分支会让执行图立刻变化。
      qc.invalidateQueries({ queryKey: qk.goal(goalId) });
      qc.invalidateQueries({ queryKey: qk.workflowGoal(goalId) });
      qc.invalidateQueries({ queryKey: qk.pendingGates() });
    },
  });
}


// ── 工作流提案（Phase C，§12）：结构化补丁 + 人工批准 + 三色 diff + A/B ──
export function useBlueprintProposals(blueprintId: string | null) {
  return useQuery({
    queryKey: qk.blueprintProposals(blueprintId!),
    queryFn: () => listBlueprintProposals(blueprintId!),
    enabled: !!blueprintId,
  });
}

export function useBlueprintProposalDiff(proposalId: string | null) {
  return useQuery({
    queryKey: qk.blueprintProposalDiff(proposalId!),
    queryFn: () => getBlueprintProposalDiff(proposalId!),
    enabled: !!proposalId,
  });
}

// 版本对版本 diff（issue #31 P1）：两份都齐了才发请求；方向不同结果不同
// （base/patched 与 changelog 都跟着换），所以 queryKey 含两个 id。
export function useBlueprintVersionDiff(baseVersionId: string | null, targetVersionId: string | null) {
  return useQuery({
    queryKey: qk.blueprintVersionDiff(baseVersionId!, targetVersionId!),
    queryFn: () => getBlueprintVersionDiff(baseVersionId!, targetVersionId!),
    enabled: !!baseVersionId && !!targetVersionId,
  });
}

export function useApproveBlueprintProposal(blueprintId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (proposalId: string) => approveBlueprintProposal(proposalId),
    onSuccess: (r) => {
      // 批准产出新草稿（可能还自动建了下一轮训练 goal）：版本列表、规范图、
      // 提案列表、goal 列表全要刷新。next_round_goal_id 由调用方读取做引导。
      if (r.next_round_goal_id) qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.blueprint(blueprintId) });
      qc.invalidateQueries({ queryKey: qk.blueprintProposals(blueprintId) });
    },
  });
}

export function useRejectBlueprintProposal(blueprintId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (proposalId: string) => rejectBlueprintProposal(proposalId),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.blueprintProposals(blueprintId) });
    },
  });
}

export function useStartNextRoundFromProposal(blueprintId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ proposalId, start }: { proposalId: string; start?: boolean }) =>
      startNextRoundFromProposal(proposalId, start ?? true),
    onSuccess: () => {
      // 下一轮 = 新 goal（可能置 review/active）+ 版本发布 + 提案应用版本状态变化。
      qc.invalidateQueries({ queryKey: qk.goals });
      qc.invalidateQueries({ queryKey: qk.blueprint(blueprintId) });
      qc.invalidateQueries({ queryKey: qk.blueprintProposals(blueprintId) });
    },
  });
}

export function useBlueprintAB(blueprintId: string | null, goalA: string | null, goalB: string | null) {
  return useQuery({
    queryKey: qk.blueprintAB(blueprintId!, goalA!, goalB!),
    queryFn: () => compareBlueprintAB(blueprintId!, goalA!, goalB!),
    enabled: !!blueprintId && !!goalA && !!goalB,
  });
}

// ── Phase E 评测集：suite 是版本化的（冻结后不可改），因此 key 带 id。
export function useEvalSuites(projectId?: string, squadId?: string, enabled = true) {
  return useQuery({
    queryKey: ["eval-suites", projectId ?? "", squadId ?? ""],
    queryFn: () => listEvalSuites(projectId, squadId),
    enabled,
  });
}

export function useEvalSuite(id?: string) {
  return useQuery({
    queryKey: ["eval-suite", id ?? ""],
    queryFn: () => getEvalSuite(id!),
    enabled: !!id,
  });
}

export function useEvalRuns(suiteId?: string) {
  return useQuery({
    queryKey: ["eval-runs", suiteId ?? ""],
    queryFn: () => listEvalRuns(suiteId!, 200),
    enabled: !!suiteId,
  });
}

export function useEvalTrainingStatus() {
  return useQuery({ queryKey: ["eval-training"], queryFn: getEvalTrainingStatus });
}

export function useSaveEvalTrainingConfig() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: saveEvalTrainingConfig,
    onSuccess: (data) => {
      qc.setQueryData(["eval-training"], data);
    },
  });
}

export function useCreateEvalSuite() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: createEvalSuite,
    onSuccess: () => qc.invalidateQueries({ queryKey: ["eval-suites"] }),
  });
}

export function useAddEvalCase() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ suiteId, body }: { suiteId: string; body: Parameters<typeof addEvalCase>[1] }) =>
      addEvalCase(suiteId, body),
    onSuccess: (_d, v) => {
      qc.invalidateQueries({ queryKey: ["eval-suite", v.suiteId] });
      qc.invalidateQueries({ queryKey: ["eval-suites"] });
    },
  });
}

// 生成用例不再是一次同步 mutation：提交只拿到 job_id（202），进度与结果由
// useEvalJob 轮询。缓存失效放到 job 到达终态时（见评测集页的 effect），而不是
// 提交成功时——否则刷新到的是还没落库的空用例列表。
export function useGenerateEvalCases() {
  return useMutation({
    mutationFn: ({ suiteId, body }: { suiteId: string; body: Parameters<typeof generateEvalCases>[1] }) =>
      generateEvalCases(suiteId, body),
  });
}

// 页面需要「等一个 job 到终态」的串行流程（批量校验），从这一层透出，
// 保持页面只 import @/lib/queries 一个数据入口。
export { waitEvalJob };

// 一个 suite 最近的同类 job：重新挂载表单时用它找回还在飞的任务。
export function useEvalJobs(suiteId?: string, kind?: import("./types").EvalJobKind) {
  return useQuery({
    queryKey: ["eval-jobs", suiteId ?? "", kind ?? ""],
    queryFn: () => listEvalJobs(suiteId!, kind, false),
    enabled: !!suiteId,
    refetchInterval: 5000,
  });
}

// 单个 job 的轮询：3s 一次，到终态就不再请求。refetchInterval 拿不到终态时
// 返回 false，是真的停（不是空转）。
export function useEvalJob(id?: string, intervalMs = 3000) {
  return useQuery({
    queryKey: ["eval-job", id ?? ""],
    queryFn: () => getEvalJob(id!),
    enabled: !!id,
    refetchInterval: (query) => {
      const state = (query.state.data as { state?: string } | undefined)?.state;
      return state && isTerminalEvalJobState(state) ? false : intervalMs;
    },
  });
}

export function useValidateEvalCase() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ caseId, suiteId }: { caseId: string; suiteId: string }) =>
      validateEvalCase(caseId, suiteId),
    onSuccess: (_job, v) => {
      qc.invalidateQueries({ queryKey: ["eval-runs", v.suiteId] });
    },
  });
}

export function useFreezeEvalSuite() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: freezeEvalSuite,
    onSuccess: (su) => {
      qc.invalidateQueries({ queryKey: ["eval-suite", su.id] });
      qc.invalidateQueries({ queryKey: ["eval-suites"] });
    },
  });
}

export function useProposeEvalPatch() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ suiteId, baseVersionId }: { suiteId: string; baseVersionId: string }) =>
      proposeEvalPatch(suiteId, baseVersionId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["eval-runs"] }),
  });
}


// Loop 工作台 · 训练生命周期（评测集 → 任务 → 发现 → 采纳 → 下一轮）。
export function useTrainingLifecycle(projectId = "", days = 90) {
  return useQuery({
    queryKey: qk.trainingLifecycle(projectId, days),
    queryFn: () => getTrainingLifecycle({ projectId, days }),
    refetchInterval: 30_000,
  });
}

// Loop 工作台 · 成本页（按任务的金额 + 上下文占用）。30s 轮询让进行中的
// 任务随着 usage_update 落库自动长大，不需要手动刷新。
export function useTaskUsage(days = 30) {
  return useQuery({
    queryKey: qk.taskUsage(days),
    queryFn: () => getTaskUsage(days),
    refetchInterval: 30_000,
  });
}
