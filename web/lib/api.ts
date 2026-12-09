import {
  GATEWAY_TIMEOUT,
  GATEWAY_TIMEOUT_MESSAGE,
  REQUEST_TIMEOUT_MESSAGE,
  isGatewayStatus,
  isGatewayTimeoutBody,
} from "./gateway";
import { linkAbort } from "./abort-link";
import { pollEvalJob } from "./eval-jobs";
import type { Runtime, Agent, Goal, Run, Comment, Squad, SquadMember, SquadRole, SquadRoleView, Schedule, Domain, TimelineItem, TeamImportResponse, TemplateSummary, TemplateDetail, ApplySquadOverrides, ApplySquadResult, ApplyProjectOverrides, ApplyProjectResult, ApplyWorkflowOverrides, ApplyWorkflowResult, TemplateRepoConfig, TemplateFetchResult, WebhookStatus, WebhookRegisterResult, Connection, ConnectionWebhookStatus, ProjectSquad, ExecutionMode, RsiSession, RsiDetail, RsiOverview, RsiRound, RsiFindingStatus, WorkflowGraph, WorkflowGoalSummary, TrainingLoop, TaskUsage, Blueprint, BlueprintVersion } from "./types";

// 默认走同源 /backend/*（Next rewrites 转发到本机 daemon 47813）——反代出
// 去时浏览器无需直连 daemon。本地直连场景可显式设置 NEXT_PUBLIC_API_URL。
const API_BASE = process.env.NEXT_PUBLIC_API_URL || "/backend";

// ApiError carries the backend's machine-readable `code` and structured
// `detail` alongside the human message and HTTP status. Extends Error so
// existing `String(e)` call sites (~40) keep working — Error.toString()
// returns the message. The real frontend (AI_Shell_WEB) uses `code` to look
// up a localized message in the remote term.json and `detail` to interpolate
// template parameters; the self-test web/ only verifies the backend outputs
// them correctly.
export class ApiError extends Error {
  code: string | null;
  detail: Record<string, unknown> | null;
  status: number;
  constructor(code: string | null, message: string, status: number, detail: Record<string, unknown> | null = null) {
    super(message);
    this.name = "ApiError";
    this.code = code;
    this.detail = detail;
    this.status = status;
  }
}

// 普通请求的等待预算。长任务已经不在请求里跑了（见下表 eval/jobs），
// 所以 30s 足够覆盖读接口；超时一律折成可读错误，而不是把浏览器那句
// "Failed to fetch" 直接甩给用户。
const DEFAULT_TIMEOUT_MS = 30_000;

async function api<T>(path: string, init?: RequestInit): Promise<T> {
  // FormData (multipart) 的 Content-Type 必须交给浏览器自动生成（带
  // boundary）；显式声明 application/json 会覆盖 boundary，服务端会把
  // multipart 字节当 JSON 解析（invalid character '-' in numeric literal）。
  const headers = init?.body instanceof FormData ? undefined : { "Content-Type": "application/json" };
  const controller = new AbortController();
  const callerSignal = init?.signal;
  // 调用方的 signal 与自己的 30s 预算要同时生效：只把 caller 的 signal 交给
  // fetch 会让超时彻底失效（fetch 只认一个 signal），只给自己的则丢掉调用方的
  // 取消。linkAbort 把 caller 的 abort 转发进 controller（见 abort-link.test.ts）。
  linkAbort(controller, callerSignal);
  const timer = setTimeout(() => controller.abort(), DEFAULT_TIMEOUT_MS);
  let res: Response;
  try {
    res = await fetch(`${API_BASE}${path}`, {
      headers,
      ...init,
      signal: controller.signal,
    });
  } catch (error) {
    // 我们自己把请求掐掉的 → 超时；调用方主动取消 → 原样抛出（轮询停止
    // 或页面卸载时的正常路径，不该被报成错误）。
    if (controller.signal.aborted && !callerSignal?.aborted) {
      throw new ApiError(GATEWAY_TIMEOUT, REQUEST_TIMEOUT_MESSAGE, 0);
    }
    throw error;
  } finally {
    clearTimeout(timer);
  }
  if (!res.ok) {
    const text = await res.text();
    const contentType = res.headers.get("content-type");
    // 网关超时页：绝不把 HTML 原文当 message 外显（Issue #10 的验收项）。
    if (isGatewayTimeoutBody(contentType, text) || isGatewayStatus(res.status)) {
      throw new ApiError(GATEWAY_TIMEOUT, GATEWAY_TIMEOUT_MESSAGE, res.status);
    }
    let code: string | null = null;
    let detail: Record<string, unknown> | null = null;
    let message = text;
    try {
      const body = JSON.parse(text) as { error?: string; code?: string; detail?: Record<string, unknown> };
      message = body.error ?? text;
      code = body.code ?? null;
      detail = body.detail ?? null;
    } catch { /* non-JSON error body, keep raw text */ }
    throw new ApiError(code, message, res.status, detail);
  }
  if (res.status === 204) return undefined as T;
  // 202 lands here too: the body is the {job_id,...} JSON, not a special case.
  return res.json();
}

// ── Runtime ──
export const listRuntimes = () => api<Runtime[]>("/runtimes");
// Remote machines registered via `workloop connect` (CLI 分支 Phase 1).
export const listMachines = () => api<import("./types").Machine[]>("/machines");
// Skills library (CLI 分支 Phase 4).
export const listSkills = () => api<import("./types").Skill[]>("/skills");
// Skills upload as a ZIP archive (SKILL.md + scripts/binary assets) via
// multipart form — the platform keeps the original archive and pushes it
// to the machines.
export const createSkill = (body: { file: File }) => {
  const fd = new FormData();
  fd.append("file", body.file);
  return api<import("./types").Skill>("/skills", { method: "POST", body: fd });
};
export const deleteSkill = (id: string) => api<void>(`/skills/${id}`, { method: "DELETE" });

// ── Skill remote source (Feature A) ──
// Source config: PUT replaces the binding; an omitted/empty token keeps the
// stored one (single-user convenience). DELETE clears the binding incl. token.
export const configureSkillSource = (
  id: string,
  body: { repo_url: string; provider?: string; branch?: string; path?: string; token?: string }
) => api<import("./types").Skill>(`/skills/${id}/source`, { method: "PUT", body: JSON.stringify(body) });
export const clearSkillSource = (id: string) =>
  api<import("./types").Skill>(`/skills/${id}/source`, { method: "DELETE" });
// Lightweight update probe: `git ls-remote` branch head vs the last-sync SHA.
// One round trip, no clone, no file diff — the "check for updates" button.
export const checkSkillSync = (id: string) =>
  api<import("./types").SkillSyncCheck>(`/skills/${id}/check`);
// Install a NEW skill by pulling it from a remote repository (clone +
// register + bind + baseline in one call). The "upload via repository" flow.
export const installSkillFromRepo = (
  body: { repo_url: string; provider?: string; branch?: string; path?: string; token?: string }
) => api<import("./types").Skill>("/skills/install-from-repo", { method: "POST", body: JSON.stringify(body) });
// pull replaces local files with the remote ones. Direct push is REMOVED:
// local changes go upstream via createSkillPullRequest (review + approval).
export const runSkillSync = (id: string, direction: "pull") =>
  api<import("./types").SyncResult>(`/skills/${id}/sync`, {
    method: "POST",
    body: JSON.stringify({ direction }),
  });
export const createSkillPullRequest = (id: string, body?: { title?: string; body?: string }) =>
  api<import("./types").SkillPullRequestResult>(`/skills/${id}/pull-request`, {
    method: "POST",
    body: JSON.stringify(body ?? {}),
  });
export const createRuntime = (body: Omit<Runtime, "id" | "created_at" | "models" | "models_at">) =>
  api<Runtime>("/runtimes", { method: "POST", body: JSON.stringify(body) });
export const deleteRuntime = (id: string) =>
  api<void>(`/runtimes/${id}`, { method: "DELETE" });
// The runtime's probe-detected model catalog (read-only; never a selector).
export const getRuntimeModels = (id: string) =>
  api<import("./types").RuntimeModels>(`/runtimes/${id}/models`);
// Manual re-detection: asks the owning machine to probe this CLI again and
// returns the same RuntimeModels shape as the GET above. 404 = runtime gone,
// 409 = machine offline, 5xx = probe failed (JSON {error}); all surface as
// ApiError so the dialog can map them to readable copy.
export const refreshRuntimeModels = (id: string) =>
  api<import("./types").RuntimeModels>(`/runtimes/${id}/models/refresh`, { method: "POST" });

// ── Agent ──
export const listAgents = () => api<Agent[]>("/agents");
export const createAgent = (body: Omit<Agent, "id" | "created_at" | "builtin_role">) =>
  api<Agent>("/agents", { method: "POST", body: JSON.stringify(body) });
export const updateAgent = (id: string, body: Record<string, unknown>) =>
  api<Agent>(`/agents/${id}`, { method: "PUT", body: JSON.stringify(body) });

export const deleteAgent = (id: string) =>
  api<void>(`/agents/${id}`, { method: "DELETE" });

// AgentDeleteImpact is the pre-delete impact report (GET
// /agents/{id}/delete-impact): what a delete removes (schedules, run rows)
// and what it keeps (finished goals, whose assignee then reads "已删除
// agent"). Blockers are hard stops (active runs / goals still holding the
// agent); the backend re-checks them, the dialog only mirrors them.
export interface AgentDeleteBlocker {
  kind: string;
  count: number;
  message: string;
}
export interface AgentDeleteImpact {
  agent_id: string;
  can_delete: boolean;
  active_runs: number;
  active_goals: number;
  runs: number;
  schedules: number;
  enabled_schedules: number;
  terminal_goals: number;
  sub_goals: number;
  blockers: AgentDeleteBlocker[];
}
export const getAgentDeleteImpact = (id: string) =>
  api<AgentDeleteImpact>(`/agents/${id}/delete-impact`);

// ── Agent pin (sidebar) ──
// Pin state lives in the agent_pin table (single-user, per-agent only). Row
// existence = pinned. PUT toggles; GET returns the pinned id set. The
// external frontend pairs GET /agents/pinned with GET /agents to render each
// agent's pin button state; this self-test page does the same.
export const setAgentPin = (id: string, pinned: boolean) =>
  api<{ agent_id: string; pinned: boolean }>(`/agents/${id}/pin`, {
    method: "PUT",
    body: JSON.stringify({ pinned }),
  });
export const listPinnedAgents = () => api<string[]>("/agents/pinned");

// ── Goal ──
export const listGoals = () => api<Goal[]>("/goals");
export const getGoal = (id: string) => api<Goal>(`/goals/${id}`);
// CreateGoalBody 同时是「新建任务」表单的提交契约：execution_mode 决定
// 该 goal 是否进入训练分析；三个高级项只在 train 时透传（后端按默认值补齐）。
export interface CreateGoalBody {
  title: string;
  description?: string;
  parent_id?: string;
  project_id?: string;
  assignee_type?: string;
  assignee_id?: string;
  status?: string;
  category?: string; // hitl | hootl（后端空值→hitl）
  handoff_note?: string;
  created_by_type?: string;
  created_by_id?: string;
  execution_mode?: ExecutionMode;
  iteration_focus?: string;
  content_capture?: "none" | "redacted" | "full";
  budget_usd?: number;
  sample_rate?: number; // 0..1（不是百分数）
  // 钉住一个 published 工作流版本；''/缺省 = 按小队默认解析，解析不到则自动拆解。
  blueprint_version_id?: string;
  // 显式“不使用默认工作流”：小队任务默认会自动 pin 该队默认工作流，
  // 勾选此项才走自动拆解。
  skip_default_workflow?: boolean;
  // Loop 模式：服务端在解析小队默认工作流后，要求该小队+工作流已有冻结评测集。
  require_eval_suite?: boolean;
}
export const createGoal = (body: CreateGoalBody) =>
  api<Goal>("/goals", { method: "POST", body: JSON.stringify(body) });
export const deleteGoal = (id: string) =>
  api<void>(`/goals/${id}`, { method: "DELETE" });
export const assignGoal = (
  id: string,
  body: { assignee_type: string; assignee_id: string; handoff_note?: string }
) => api<Goal>(`/goals/${id}/assign`, { method: "POST", body: JSON.stringify(body) });
export const cancelGoal = (id: string) =>
  api<Goal>(`/goals/${id}/cancel`, { method: "POST" });
export const reopenGoal = (id: string, reason?: string) =>
  api<Goal>(`/goals/${id}/reopen`, { method: "POST", body: JSON.stringify({ reason: reason ?? "" }) });
export const resolveGoalReview = (
  id: string,
  body: { decision: "approve" | "reject" | "redirect"; reason?: string }
) => api<Goal>(`/goals/${id}/review`, { method: "POST", body: JSON.stringify(body) });
export const activateGoal = (id: string) =>
  api<Goal>(`/goals/${id}/activate`, { method: "POST" });
// Explicit human/agent hand-off to review (contract task 8.2): the active
// owner declares the deliverable ready; the goal is parked for a human.
export const submitGoalReview = (id: string, reason?: string) =>
  api<{ goal: Goal }>(`/goals/${id}/submit-review`, { method: "POST", body: JSON.stringify({ reason: reason ?? "" }) });
// Continue a paused goal (run stopped by the human, goal still active):
// enqueue a fresh owner run with a pause-resume wake note.
export const continueGoal = (id: string) =>
  api<Run | null>(`/goals/${id}/continue`, { method: "POST" });

// ── Sub-goal ──
export const listSubGoals = (goalId: string) => api<import("./types").SubGoal[]>(`/goals/${goalId}/sub-goals`);

// ── Goal workspace (scratch projects) ──
export const listGoalWorkspace = (goalId: string, path = "") =>
  api<import("./types").WorkspaceListing>(
    `/goals/${goalId}/workspace?path=${encodeURIComponent(path)}`
  );

export function goalWorkspaceFileUrl(goalId: string, path: string, download = false): string {
  const q = new URLSearchParams({ path });
  if (download) q.set("download", "1");
  return `${API_BASE}/goals/${goalId}/workspace/file?${q.toString()}`;
}

export async function getGoalWorkspaceFileText(goalId: string, path: string): Promise<string> {
  const res = await fetch(goalWorkspaceFileUrl(goalId, path));
  if (!res.ok) {
    const text = await res.text();
    throw new ApiError(null, text, res.status);
  }
  return res.text();
}

// ── Artifacts (frozen node outputs) ──
export const listGoalArtifacts = (goalId: string) =>
  api<import("./types").RunArtifact[]>(`/goals/${goalId}/artifacts`);

export function goalArtifactUrl(id: string, download = false): string {
  return `${API_BASE}/artifacts/${id}${download ? "?download=1" : ""}`;
}

// ── Project workspace / assets (scratch projects) ──
export const listProjectWorkspace = (projectId: string, path = "") =>
  api<import("./types").WorkspaceListing>(
    `/projects/${projectId}/workspace?path=${encodeURIComponent(path)}`
  );

export function projectWorkspaceFileUrl(projectId: string, path: string, download = false): string {
  const q = new URLSearchParams({ path });
  if (download) q.set("download", "1");
  return `${API_BASE}/projects/${projectId}/workspace/file?${q.toString()}`;
}

export async function getProjectWorkspaceFileText(projectId: string, path: string): Promise<string> {
  const res = await fetch(projectWorkspaceFileUrl(projectId, path));
  if (!res.ok) {
    const text = await res.text();
    throw new ApiError(null, text, res.status);
  }
  return res.text();
}

export const listProjectArtifacts = (projectId: string, goalId?: string) =>
  api<import("./types").RunArtifact[]>(
    `/projects/${projectId}/artifacts${goalId ? `?goal_id=${encodeURIComponent(goalId)}` : ""}`
  );

export const listProjectAssetVersions = (projectId: string) =>
  api<import("./types").ProjectAssetVersion[]>(`/projects/${projectId}/assets/versions`);

export const promoteProjectAsset = (
  projectId: string,
  body: { artifact_id: string; path: string; note?: string }
) =>
  api<{ version: number }>(`/projects/${projectId}/assets/promote`, {
    method: "POST",
    body: JSON.stringify(body),
  });

export async function getGoalArtifactText(id: string): Promise<string> {
  const res = await fetch(goalArtifactUrl(id));
  if (!res.ok) {
    const text = await res.text();
    throw new ApiError(null, text, res.status);
  }
  return res.text();
}
export const createSubGoal = (
  goalId: string,
  body: { title: string; description?: string; assignee_id: string; verifier_id?: string; depends_on?: string[] }
) => api<import("./types").SubGoal>(`/goals/${goalId}/sub-goals`, { method: "POST", body: JSON.stringify(body) });
// A sub-goal's verification rounds (v2: the audit trail behind verified/rejected).
export const listSubGoalVerifications = (goalId: string, subGoalId: string) =>
  api<import("./types").VerificationResult[]>(`/goals/${goalId}/sub-goals/${subGoalId}/verifications`);

// ── Change (v2) ──
// A goal's changes with revision history — the owner's integration view.
export const listGoalChanges = (goalId: string) =>
  api<import("./types").ChangeDetail[]>(`/goals/${goalId}/changes`);

// ── Run ──
export const listGoalRuns = (goalId: string) =>
  api<Run[]>(`/goals/${goalId}/runs`);
export interface ChatMessage {
  role: string; // user|assistant|tool|system
  content: string;
  tool_calls: string; // JSON
  created_at: string;
}
export const listGoalRunMessages = (goalId: string, runId: string) =>
  api<ChatMessage[]>(`/goals/${goalId}/runs/${runId}/messages`);
// Processor runs (compile/intake) have no goal — the goal-less variant.
export const listRunMessages = (runId: string) =>
  api<ChatMessage[]>(`/runs/${runId}/messages`);

// ── Comment ──
export const listGoalComments = (goalId: string) =>
  api<Comment[]>(`/goals/${goalId}/comments`);
export const listGoalTimeline = (goalId: string) =>
  api<TimelineItem[]>(`/goals/${goalId}/timeline`);
export const createGoalComment = (
  goalId: string,
  body: { author_type: string; author_id: string; content: string; parent_id?: string }
) => api<Comment>(`/goals/${goalId}/comments`, { method: "POST", body: JSON.stringify(body) });

// ── Squad ──
export const listSquads = () => api<Squad[]>("/squads");
export const createSquad = (body: {
  name: string;
  leader_id: string;
  description?: string;
  instructions?: string;
}) => api<Squad>("/squads", { method: "POST", body: JSON.stringify(body) });
export const deleteSquad = (id: string) =>
  api<void>(`/squads/${id}`, { method: "DELETE" });
export const updateSquad = (
  id: string,
  body: { name: string; description: string; leader_id: string; instructions: string; default_workflow_id?: string }
) => api<Squad>(`/squads/${id}`, { method: "PUT", body: JSON.stringify(body) });

export const removeSquadMember = (squadId: string, memberId: string) =>
  api<void>(`/squads/${squadId}/members/${memberId}`, { method: "DELETE" });

export const addSquadMember = (
  squadId: string,
  body: { member_type: string; member_id: string; role?: string }
) => api<SquadMember>(`/squads/${squadId}/members`, { method: "POST", body: JSON.stringify(body) });
export const listSquadMembers = (squadId: string) =>
  api<SquadMember[]>(`/squads/${squadId}/members`);

// 补齐小队的默认工作流：后端幂等——已有已发布工作流就复用并设为默认，
// 没有就生成一条可执行的默认流程并发布 v1。Web 建小队时后端已自动调用，
// 这个显式入口用于修复历史小队（以及建任务前兜底）。
export const ensureSquadDefaultWorkflow = (squadId: string) =>
  api<{
    squad: Squad;
    blueprint: Blueprint;
    version?: import("./types").BlueprintVersion;
    created: boolean;
  }>(`/squads/${squadId}/default-workflow`, { method: "POST" });

// ── Squad role vocabulary registry (proposal §11.8) ──

export const listSquadRoles = (squadId: string) =>
  api<SquadRole[]>(`/squads/${squadId}/roles`);
export const registerSquadRole = (
  squadId: string,
  body: { name: string; description?: string }
) => api<SquadRole>(`/squads/${squadId}/roles`, { method: "POST", body: JSON.stringify(body) });
export const removeSquadRole = (squadId: string, name: string) =>
  api<void>(`/squads/${squadId}/roles/${name}`, { method: "DELETE" });
// Cross-squad vocabulary — the blueprint author's alignment listing.
export const listAllSquadRoles = () =>
  api<SquadRoleView[]>(`/squad-roles`);

// ── Domain ──
export const listDomains = () => api<Domain[]>("/domains");
export const getDomain = (id: string) => api<Domain>(`/domains/${id}`);
export const createDomain = (body: {
  name: string;
  git_url: string;
  type?: string; // repo | scratch（无仓库项目：持久项目目录，人卡点强制）
  default_branch?: string;
  git_identity?: string;
  git_credentials?: string;
  issue_repo?: string;
  issue_assignee?: string;
  issue_assignee_type?: string;
  issue_provider?: string;
  pull_assignee?: string; // PR 拉取处理方（'' = 不拉取 PR）
  pull_assignee_type?: string; // agent | squad
  acceptance_level?: string; // ''（待定） | hitl | hootl
}) => api<Domain>("/domains", { method: "POST", body: JSON.stringify(body) });

// updateDomain edits a domain's mutable config (issue handler etc.).
export const updateDomain = (id: string, body: {
  name?: string;
  git_url?: string;
  default_branch?: string;
  git_identity?: string;
  git_credentials?: string;
  issue_repo?: string;
  issue_assignee?: string;
  issue_assignee_type?: string;
  issue_provider?: string;
  pull_assignee?: string; // PR 拉取处理方（'' = 不拉取 PR）
  pull_assignee_type?: string; // agent | squad
  acceptance_level?: string; // 非空才覆盖；清空走 setDomainAcceptanceLevel
}) => api<Domain>(`/domains/${id}`, { method: "PUT", body: JSON.stringify(body) });
// Set or clear the project-level acceptance mode explicitly ('' = 待定).
export const setDomainAcceptanceLevel = (id: string, level: string) =>
  api<Domain>(`/domains/${id}/acceptance`, { method: "PATCH", body: JSON.stringify({ level }) });
export const deleteDomain = (id: string) =>
  api<void>(`/domains/${id}`, { method: "DELETE" });

// ── Domain webhook（每仓库 secret + 宿主 hook 探测 + 投递日志） ──
// GET returns the computed status: effective secret source, the host's
// registered hooks (GitHub only) and the latest delivery log rows.
export const getDomainWebhook = (id: string) =>
  api<WebhookStatus>(`/domains/${id}/webhook`);
// Register (or update) the host repo's webhook pointing at this site's
// /webhooks/{provider} passthrough. `secret` defaults to the effective one
// (repo-level first, then platform-level) when omitted.
export const registerDomainWebhook = (
  id: string,
  body: { url: string; secret?: string; events?: string[] }
) => api<WebhookRegisterResult>(`/domains/${id}/webhook/register`, { method: "POST", body: JSON.stringify(body) });
// Patch ONLY the four routing fields — skips the git-connectivity gate so a
// squad page can rebind a repo that is temporarily unreachable.
export const patchDomainAssignees = (
  id: string,
  body: { issue_assignee: string; issue_assignee_type: string; pull_assignee: string; pull_assignee_type: string }
) => api<Domain>(`/domains/${id}/assignees`, { method: "PATCH", body: JSON.stringify(body) });
// Set or clear this repo's webhook secret. An empty string clears it and
// falls back to the platform secret; the same secret is used by deliveries.
export const setDomainWebhookSecret = (id: string, secret: string) =>
  api<Domain>(`/domains/${id}/webhook/secret`, { method: "PUT", body: JSON.stringify({ secret }) });
// ── Connection（仓库连接：per-connection webhook 地址与 secret） ──
// 同一仓库可以被多个小队各建一条 connection，各自有独立的
// /webhooks/{provider}/{id} 端点，注册 hook 时互不覆盖。
// ── ProjectSquad（小队加入项目：不依赖仓库/webhook） ──
export const listProjectSquads = (projectId: string) =>
  api<ProjectSquad[]>(`/domains/${projectId}/squads`);
export const listSquadProjects = (squadId: string) =>
  api<ProjectSquad[]>(`/squads/${squadId}/projects`);
export const addProjectSquad = (projectId: string, squadId: string) =>
  api<ProjectSquad>(`/domains/${projectId}/squads`, {
    method: "POST",
    body: JSON.stringify({ squad_id: squadId }),
  });
export const removeProjectSquad = (projectId: string, squadId: string) =>
  api<void>(`/domains/${projectId}/squads/${squadId}`, { method: "DELETE" });

export const listConnections = (squadId?: string) =>
  api<Connection[]>(`/connections${squadId ? `?squad_id=${encodeURIComponent(squadId)}` : ""}`);
// Create returns the connection with a one-time plaintext `secret` field.
export const createSquadConnection = (
  squadId: string,
  body: { project_id: string; events?: string[]; secret?: string },
) => api<Connection>(`/squads/${squadId}/connections`, { method: "POST", body: JSON.stringify(body) });
export const updateConnection = (
  id: string,
  body: { events?: string[]; secret?: string },
) => api<Connection>(`/connections/${id}`, { method: "PATCH", body: JSON.stringify(body) });
export const deleteConnection = (id: string) =>
  api<void>(`/connections/${id}`, { method: "DELETE" });
export const getConnectionWebhook = (id: string) =>
  api<ConnectionWebhookStatus>(`/connections/${id}/webhook`);
// Register the host repo's webhook for THIS connection (github only). The
// URL must be exactly the connection's endpoint (origin + webhook_path).
export const registerConnectionWebhook = (
  id: string,
  body: { url: string; events?: string[] },
) => api<WebhookRegisterResult>(`/connections/${id}/webhook/register`, { method: "POST", body: JSON.stringify(body) });
export const stopRun = (goalId: string, runId: string) =>
  api<void>(`/goals/${goalId}/runs/${runId}/stop`, { method: "POST" });

// The config-time git probe (决策 6-24): tests UNSAVED form values — repo
// URL, branch, token read permission — via `git ls-remote` on the daemon.
export const testDomainGit = (body: { git_url: string; default_branch: string; git_credentials: string }) =>
  api<import("./types").DomainGitTestResult>(`/domains/test`, { method: "POST", body: JSON.stringify(body) });

// ── Logs (daemon file log + runtime level) ──
export const fetchLogs = (params: { after?: string; before?: string; limit?: number; level?: string }) => {
  const qs = new URLSearchParams();
  if (params.after) qs.set("after", params.after);
  if (params.before) qs.set("before", params.before);
  if (params.limit) qs.set("limit", String(params.limit));
  if (params.level) qs.set("level", params.level);
  const q = qs.toString();
  return api<{ level: string; lines: import("./types").LogLine[] }>(`/logs${q ? "?" + q : ""}`);
};
export const getLogLevel = () => api<{ level: string }>("/logs/level");
export const setLogLevel = (level: string) =>
  api<{ level: string }>("/logs/level", { method: "PUT", body: JSON.stringify({ level }) });

// ── Gate health (M2) ──
export const getGateStats = () => api<import("./types").GateStat[]>("/gate-decisions/stats");

// ── IM (Feishu connect) ──
export interface ImStatus {
  status: string; // idle | waiting_qr | waiting_message | connected | failed
  receive_id: string;
  app_id: string;
  error: string;
  qr: { url: string; img_base64: string; expires_at: number };
}
export const getImStatus = () => api<ImStatus>("/im/feishu/status");
export const connectFeishu = () =>
  api<{ qr: { url: string; img_base64: string; expires_at: number }; status: string }>("/im/feishu/connect", { method: "POST" });
export const disconnectFeishu = () =>
  api<void>("/im/feishu/connect", { method: "DELETE" });

// ── Platform settings (M3: IM inbound parser agent + digest time) ──
export interface PlatformSettings {
  intake_agent: string; // agent id: who parses the owner's IM messages
  digest_time: string; // HH:MM local, '' = 09:00 default
  webhook_secret: string; // platform webhook secret, shared across providers ('' = polling only)
}
export const getPlatformSettings = () => api<PlatformSettings>("/settings/platform");
export const savePlatformSettings = (body: PlatformSettings) =>
  api<PlatformSettings>("/settings/platform", { method: "PUT", body: JSON.stringify(body) });

// ── Schedule ──
export const listSchedules = () => api<Schedule[]>("/schedules");
// ScheduleBody is the full "saved task template" a schedule carries (Phase C):
// the same workflow/analysis fields a hand-created goal uses. The pin is
// resolved at SAVE time ('' = auto-decompose), never re-resolved at fire time.
export interface ScheduleBody {
  name: string;
  title_template: string;
  description?: string;
  assignee_type?: string;
  assignee_id: string;
  project_id: string;
  cron_expression: string;
  timezone?: string;
  category?: string; // hitl | hootl
  blueprint_version_id?: string; // '' = 自动拆解（不挂工作流）
  execution_mode?: string; // infer | train（train = 执行后迭代工作流）
  content_capture?: string; // none | redacted | full
  sample_rate?: number; // 0..1
  budget_usd?: number;
}
export const createSchedule = (body: ScheduleBody) =>
  api<Schedule>("/schedules", { method: "POST", body: JSON.stringify(body) });
// The API is a full replacement: send the complete body, including the Phase C
// fields — omitting them would clear the saved pin/mode ('' is a real value).
export const updateSchedule = (id: string, body: ScheduleBody) =>
  api<Schedule>(`/schedules/${id}`, { method: "PUT", body: JSON.stringify(body) });
export const deleteSchedule = (id: string) =>
  api<void>(`/schedules/${id}`, { method: "DELETE" });
export const listScheduleRuns = (id: string) =>
  api<import("./types").ScheduleRun[]>(`/schedules/${id}/runs`);
export const setScheduleEnabled = (id: string, enabled: boolean) =>
  api<Schedule>(`/schedules/${id}/enabled`, { method: "PUT", body: JSON.stringify({ enabled }) });

// ── Team import (processor-run-driven) ──
export const importTeam = (body: {
  git_url: string;
  git_credentials?: string;
  default_branch?: string;
}) => api<TeamImportResponse>("/teams/import", { method: "POST", body: JSON.stringify(body) });

// ── Templates (GitCode YAML template library: list / detail / refresh / apply) ──
// ?type=squad|project filters (full kind strings also accepted; "" = all).
export const listTemplates = (type?: string) =>
  api<TemplateSummary[]>(`/templates${type ? `?type=${type}` : ""}`);
// kind is the path segment: "squad" | "project" (full "squad-template" also
// accepted by the backend's normalizeKindFilter).
export const getTemplate = (kind: string, id: string) =>
  api<TemplateDetail>(`/templates/${kind}/${id}`);
// Force-refetch the template repo. Private template repos pass a token;
// public repos pass nothing.
export const refreshTemplates = (token?: string) =>
  api<TemplateFetchResult>("/templates/refresh", {
    method: "POST",
    body: JSON.stringify(token ? { token } : {}),
  });

// The practice-library source ({git_url, branch}); empty git_url means the
// deployer has not configured one yet (the UI shows the configure form).
export const getTemplateRepo = () => api<TemplateRepoConfig>(`/templates/repo`);
export const setTemplateRepo = (body: TemplateRepoConfig) =>
  api<TemplateRepoConfig>(`/templates/repo`, { method: "PUT", body: JSON.stringify(body) });
export const applySquadTemplate = (id: string, body: ApplySquadOverrides) =>
  api<ApplySquadResult>(`/templates/squads/${id}/apply`, { method: "POST", body: JSON.stringify(body) });
export const applyProjectTemplate = (id: string, body: ApplyProjectOverrides) =>
  api<ApplyProjectResult>(`/templates/projects/${id}/apply`, { method: "POST", body: JSON.stringify(body) });
// Apply a workflow template: resolve the owning squad, rewrite member
// placeholders to real agent ids, create a squad-owned blueprint and (by
// default) publish v1.
export const applyWorkflowTemplate = (id: string, body: ApplyWorkflowOverrides) =>
  api<ApplyWorkflowResult>(`/templates/workflows/${id}/apply`, { method: "POST", body: JSON.stringify(body) });
// 解除加入：只清掉“已加入”徽标（及同名推导的 legacy 状态），不删除副本。
export const detachTemplate = (kind: string, id: string) =>
  api<{ ok: boolean; kind: string; id: string }>(
    `/templates/${encodeURIComponent(kind)}/${encodeURIComponent(id)}/applied`,
    { method: "DELETE" }
  );

// ── RSI 训练分析（docs/research/rsi-summary.md §5.5） ──
// 列表是裸数组；详情是一个聚合对象；overview 只吃 days。PATCH/POST 返回 {ok:true}，
// 调用方只需要“成功与否”，后续数据靠 invalidate 重新拉。
// 后端目前只认 limit（1..200，默认 50），状态/时间筛选在前端做。
export const listRsiSessions = (params?: { limit?: number }) => {
  const qs = new URLSearchParams();
  if (params?.limit) qs.set("limit", String(params.limit));
  const q = qs.toString();
  return api<RsiSession[]>(`/rsi/sessions${q ? "?" + q : ""}`);
};
export const getRsiSession = (id: string) => api<RsiDetail>(`/rsi/sessions/${id}`);
export const listRsiRounds = (id: string) => api<RsiRound[]>(`/rsi/sessions/${id}/rounds`);
export const getRsiOverview = (days = 30) => api<RsiOverview>(`/rsi/overview?days=${days}`);
export const updateRsiFinding = (id: string, status: Exclude<RsiFindingStatus, "open">) =>
  api<{ ok: true }>(`/rsi/findings/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ status }),
  });
export const retryRsiSession = (id: string) =>
  api<{ ok: true }>(`/rsi/sessions/${id}/retry`, { method: "POST" });
// Phase C: 把一条发现变成待审提案（只对已钉版本且已编译的任务有效）。后端
// 对不可转的情况返回真实原因（无工作流/未编译/节点已被占用/校验拒绝），
// 调用方必须把错误显示出来，不做乐观成功。
export const draftProposalFromFinding = (findingId: string) =>
  api<{ proposal: import("./types").BlueprintProposal }>(
    `/rsi/findings/${findingId}/proposal`,
    { method: "POST" },
  );

// ── 编排图（W-RSI v2） ──
// goal 详情读 live 图（未冻结，随子任务/验证推进变化）；squad 详情读最近
// goal 的摘要行。两者都是只读，PATCH 不在这里。
export const getGoalWorkflow = (goalId: string) =>
  api<WorkflowGraph>(`/workflows/goals/${goalId}`);

export const listSquadWorkflows = (squadId: string, limit = 10) =>
  api<WorkflowGoalSummary[]>(
    `/workflows/squads/${squadId}?limit=${Math.max(1, Math.min(50, Math.trunc(limit)))}`
  );

// ── 工作流（Phase A，docs/BLUEPRINT-PROPOSAL.md §5）：结构化编排权威 ──
// 规范图与执行图共用 WorkflowGraph 形状（§4.12），前端零布局改动复用
// workflow-graph 组件渲染。goal.blueprint_version_id 钉 published 版本，
// Activate 时编译成 gated sub_goal。
// projectId 让服务端按项目验收级别过滤：HOOTL 项目下不列出含 gate 的工作流
// （筛选器是体验，V7 才是保证——创建/激活仍会被 400 挡住）。
export const listBlueprints = (squadId?: string, projectId?: string) => {
  const qs = new URLSearchParams();
  if (squadId) qs.set("squad_id", squadId);
  if (projectId) qs.set("project_id", projectId);
  const q = qs.toString();
  return api<import("./types").Blueprint[]>(q ? `/blueprints?${q}` : "/blueprints");
};

// ── Phase E 评测集（API 在 internal/server/handler/eval.go）────────────
// 读接口在 daemon 上永远可用；执行接口（validate/rounds/rejudge）需要
// executor + judge，未配置时服务端 409 并说明缺哪一半。
export const listEvalSuites = (projectId?: string, squadId?: string) => {
  const params = new URLSearchParams();
  if (projectId) params.set("project_id", projectId);
  if (squadId) params.set("squad_id", squadId);
  const query = params.toString();
  return api<import("./types").EvalSuite[]>(`/eval/suites${query ? `?${query}` : ""}`);
};

export const createEvalSuite = (body: {
  project_id: string;
  squad_id?: string;
  blueprint_version_id: string;
  blueprint_id?: string;
  source?: "conversation" | "history";
}) =>
  api<import("./types").EvalSuite>("/eval/suites", {
    method: "POST",
    body: JSON.stringify(body),
  });

export const getEvalSuite = (id: string) =>
  api<{ suite: import("./types").EvalSuite; cases: import("./types").EvalCase[] }>(
    `/eval/suites/${id}`,
  );

export const addEvalCase = (
  suiteId: string,
  body: {
    title: string;
    prompt: string;
    attachments?: string[];
    domain_tags?: string[];
    smoke?: boolean;
    holdout?: boolean;
    points: import("./types").EvalPoint[];
  },
) =>
  api<import("./types").EvalCase>(`/eval/suites/${suiteId}/cases`, {
    method: "POST",
    body: JSON.stringify(body),
  });

// ── 评测集长任务（Issue #10）──
// 一个 agent 回合可能要几分钟；把它塞进请求会让网关先超时（HTML 504），
// 客户端断连还会取消 r.Context() 让用例不落库。现在统一走 job：
// 提交拿 job_id（202），再轮询 GET /eval/jobs/{id}。
export const submitEvalJob = (
  suiteId: string,
  kind: import("./types").EvalJobKind,
  input?: unknown,
  caseId?: string,
) =>
  api<import("./types").EvalJobAccepted>(`/eval/suites/${suiteId}/jobs`, {
    method: "POST",
    body: JSON.stringify({ kind, input: input ?? {}, case_id: caseId }),
  });

export const getEvalJob = (jobId: string) =>
  api<import("./types").EvalJob>(`/eval/jobs/${jobId}`);

// 页面重新挂载时找回还在飞的 job：进度记录在服务端，组件状态不是唯一来源。
export const listEvalJobs = (
  suiteId: string,
  kind?: import("./types").EvalJobKind,
  activeOnly = false,
) => {
  const params = new URLSearchParams();
  if (kind) params.set("kind", kind);
  if (activeOnly) params.set("state", "active");
  const query = params.toString();
  return api<import("./types").EvalJob[]>(`/eval/suites/${suiteId}/jobs${query ? `?${query}` : ""}`);
};

// 必须拿到结果才能继续的流程（「校验全部草稿」要逐条计数失败）用这个把
// job 等完；纯展示走 queries 的 useEvalJob 轮询。
export const waitEvalJob = (jobId: string, opts?: { intervalMs?: number; timeoutMs?: number }) =>
  pollEvalJob(
    jobId,
    {
      fetchJob: getEvalJob,
      sleep: (ms) => new Promise<void>((resolve) => setTimeout(resolve, ms)),
      now: () => Date.now(),
    },
    opts,
  );

// 人给方向，agent 生成整批草稿；生成后仍需逐条双向校验与人工冻结。
// 202 + job_id：结果从 job.result 读（形状仍是 EvalCaseAuthorResult）。
export const generateEvalCases = (
  suiteId: string,
  body: { direction: string; count?: number },
) => submitEvalJob(suiteId, "generate_cases", body);

export const validateEvalCase = (caseId: string, suiteId: string) =>
  submitEvalJob(suiteId, "validate", {}, caseId);

export const runEvalRound = (
  suiteId: string,
  body: {
    baseline_version_id?: string;
    candidate_version_id: string;
    round_no?: number;
    config?: Record<string, unknown>;
  },
) => submitEvalJob(suiteId, "rounds", body);

export const rejudgeEvalSuite = (suiteId: string, versionId: string) =>
  submitEvalJob(suiteId, "rejudge", { version_id: versionId });

export const freezeEvalSuite = (id: string) =>
  api<import("./types").EvalSuite>(`/eval/suites/${id}/freeze`, { method: "POST" });

export const listEvalRuns = (suiteId: string, limit = 200) =>
  api<import("./types").EvalRun[]>(`/eval/suites/${suiteId}/runs?limit=${limit}`);

export const getEvalTrainingStatus = () =>
  api<import("./types").EvalTrainingStatus>("/eval/training");

export const saveEvalTrainingConfig = (body: import("./types").EvalTrainingConfigInput) =>
  api<import("./types").EvalTrainingStatus>("/eval/training", {
    method: "PUT",
    body: JSON.stringify(body),
  });

// proposer 出的是一个闭枚举 patch 对象，平台校验后落成草稿版本；发布仍归人。
// 提案同样是一个 agent 回合：202 + job_id，job.result 才是 StagedPatch。
export const proposeEvalPatch = (suiteId: string, baseVersionId: string) =>
  submitEvalJob(suiteId, "propose", { base_version_id: baseVersionId });

// 创建（web 工作流编辑器唯一后门之外的正规入口）：content 是完整的规范 JSON
// 字符串，保存即过 V1–V6 校验，失败 400 带逐条原因。
export const createBlueprint = (body: {
  name: string;
  description?: string;
  content: string;
  squad_id: string;
}) =>
  api<import("./types").Blueprint>("/blueprints", {
    method: "POST",
    body: JSON.stringify(body),
  });

// ── 工作流人工门（B-3，§4.2）：goal 运行中等待人拍板的决策卡 ──
// held gates = 工作流节点 type=gate 且已持门（state=running）：只列 OPEN 的，
// 已决策/被剪掉的不会出现。resolve 即拍板：落库 chosen action + 剪掉未选
// 分支 + 释放选中分支。
export const listHeldGates = (goalId: string) =>
  api<{ gates: import("./types").HeldGate[] }>(`/goals/${goalId}/blueprint-gates`);

// 全局待审核门：所有任务里处于 held（等人拍板）的人工门，工作台 feed 与
// 导航 badge 共用。只读；拍板仍走 resolveHeldGate。
export const listPendingGates = () =>
  api<{ gates: import("./types").PendingGate[] }>("/goal-gates");

export const resolveHeldGate = (
  goalId: string,
  nodeKey: string,
  body: { action: string; reason?: string }
) =>
  api<{ resolved: boolean; node_key: string; action: string }>(
    `/goals/${goalId}/blueprint-gates/${nodeKey}`,
    { method: "POST", body: JSON.stringify(body) }
  );

// 计划 vs 实际对账（BUG-4）：只读 join，UI 用它替代「人眼对比两张图」。
export const getPlanAlignment = (goalId: string) =>
  api<import("./types").PlanAlignment>(`/goals/${goalId}/plan-alignment`);

// scratch 环境变更账本（BUG-4 P2）：执行者对作业环境做了什么（前/后版本、
// 快照、manifest sha256），让交付可归因、可回滚、可审计。
export const getEnvChanges = (goalId: string) =>
  api<import("./types").EnvChange[]>(`/goals/${goalId}/env-changes`);

export const getBlueprint = (id: string) =>
  api<import("./types").BlueprintDetail>(`/blueprints/${id}`);

// 删除工作流（连带其版本与提案）。非终态目标仍钉住它的某个版本时服务端 409，
// 错误消息原样展示；终态目标保留历史 pin，不会被改写。
export const deleteBlueprint = (id: string) =>
  api<void>(`/blueprints/${id}`, { method: "DELETE" });

export const newBlueprintDraft = (id: string, changelog: string) =>
  api<import("./types").BlueprintVersion>(`/blueprints/${id}/versions`, {
    method: "POST",
    body: JSON.stringify({ changelog }),
  });

export const updateBlueprintDraft = (versionId: string, content: string) =>
  api<import("./types").BlueprintVersion>(`/blueprint-versions/${versionId}`, {
    method: "PUT",
    body: JSON.stringify({ content }),
  });

// 删除一个草稿版本（乱填草稿的清理口）：已发布版本是工作流的权威与历史，服务端 409；
// 被目标钉住或被提案引用的草稿同样 409，错误消息原样展示。
export const deleteBlueprintVersion = (versionId: string) =>
  api<void>(`/blueprint-versions/${versionId}`, { method: "DELETE" });

export const publishBlueprintVersion = (versionId: string, changelog: string) =>
  api<import("./types").BlueprintVersion>(`/blueprint-versions/${versionId}/publish`, {
    method: "POST",
    body: JSON.stringify({ changelog }),
  });

export const getBlueprintGraph = (versionId: string) =>
  api<WorkflowGraph>(`/workflows/blueprints/${versionId}`);

// ── 工作流提案（Phase C，§12）：结构化补丁 → 人工批准 → 新草稿 ──
export const listBlueprintProposals = (blueprintId: string) =>
  api<{ proposals: import("./types").BlueprintProposal[] }>(
    `/blueprints/${blueprintId}/proposals`
  );

export const getBlueprintProposalDiff = (proposalId: string) =>
  api<import("./types").BlueprintProposalDiff>(
    `/blueprint-proposals/${proposalId}/diff`
  );

// 版本对版本 diff（issue #31 P1）：两个已存在版本的字段级对比。
// base/target 位置不可互换——patched 恒为 target（新）版本。
export const getBlueprintVersionDiff = (versionId: string, targetVersionId: string) =>
  api<import("./types").BlueprintVersionDiff>(
    `/blueprint-versions/${versionId}/diff/${targetVersionId}`
  );

export const approveBlueprintProposal = (proposalId: string) =>
  api<{
    proposal: import("./types").BlueprintProposal;
    draft: import("./types").BlueprintVersion;
    // issue #31 P4：批准 RSI 提案时服务端自动创建下一轮训练 goal（backlog
    // 未启动）。空串 = 没有创建（旧后端/非 RSI 提案）；前端读它做引导。
    next_round_goal_id: string;
    // 服务端附加字段（Go handler 同一响应里带出）：created=false 表示复用了
    // 已存在的下一轮 goal（幂等）；创建失败时批准本身仍成功，错误放这里。
    next_round_created?: boolean;
    next_round_error?: string;
  }>(`/blueprint-proposals/${proposalId}/approve`, { method: "POST" });

export const rejectBlueprintProposal = (proposalId: string) =>
  api<import("./types").BlueprintProposal>(`/blueprint-proposals/${proposalId}/reject`, {
    method: "POST",
  });

// 提案 → 下一轮（RSI 闭环的显式入口）：发布应用版本 + 克隆原训练目标 + 钉新版
// （start=true 直接开跑；false 落 backlog）。
export const startNextRoundFromProposal = (proposalId: string, start = true) =>
  api<{ goal: import("./types").Goal; created: boolean }>(
    `/blueprint-proposals/${proposalId}/next-round`,
    { method: "POST", body: JSON.stringify({ start }) }
  );

// 同题 A/B（§12.3）：两个 goal 执行指标并排 + delta。
export const compareBlueprintAB = (blueprintId: string, goalA: string, goalB: string) =>
  api<import("./types").ABCompareResult>(
    `/workflows/blueprints/${blueprintId}/ab?goal_a=${goalA}&goal_b=${goalB}`
  );

// ── Hooks (lifecycle hooks, spec: tmp/hooks-spec.md v0.2 §5.1) ──

export const listHooks = () => api<import("./types").HookListItem[]>("/hooks");
export const createHook = (body: {
  name: string;
  description?: string;
  content: string;
  interpreter?: string;
  timeout_sec?: number;
  params?: Record<string, string>;
}) => api<import("./types").Hook>("/hooks", { method: "POST", body: JSON.stringify(body) });
export const getHook = (id: string) => api<import("./types").Hook>(`/hooks/${id}`);
// meta 更新走指针语义：不传的字段保持原值；params 传了即整体替换（传 {} 清空）。
export const updateHook = (
  id: string,
  body: {
    name?: string;
    description?: string;
    interpreter?: string;
    timeout_sec?: number;
    enabled?: boolean;
    params?: Record<string, string>;
  }
) => api<import("./types").Hook>(`/hooks/${id}`, { method: "PUT", body: JSON.stringify(body) });
// 更新脚本内容（会更新 content_hash —— tripwire 徽标由此点亮）。
export const updateHookContent = (id: string, body: { content: string }) =>
  api<import("./types").Hook>(`/hooks/${id}/content`, { method: "PUT", body: JSON.stringify(body) });
// 试跑：合成样例 payload 真实执行一次，返回 hook_run 记录。
export const testHook = (id: string, body?: { event?: import("./types").HookEvent }) =>
  api<import("./types").HookRun>(`/hooks/${id}/test`, { method: "POST", body: JSON.stringify(body ?? {}) });
export const deleteHook = (id: string) =>
  api<{ deleted: string }>(`/hooks/${id}`, { method: "DELETE" });
export const listHookRuns = (id: string, limit?: number) =>
  api<import("./types").HookRun[]>(`/hooks/${id}/runs${limit ? `?limit=${limit}` : ""}`);

// 绑定（goal 级 / domain 级）。seq 是同事件内的执行顺序（升序）；
// params 是绑定级参数，浅合并覆盖 hook 默认参数。
export const bindGoalHook = (goalId: string, body: { hook_id: string; event: import("./types").HookEvent; seq?: number; params?: Record<string, string> }) =>
  api<import("./types").HookBinding>(`/goals/${goalId}/hooks`, { method: "POST", body: JSON.stringify(body) });
// 生效集：domain 继承 + goal 级（goal 覆盖 domain 同 hook+event）。
export const listGoalHooks = (goalId: string) =>
  api<import("./types").HookBinding[]>(`/goals/${goalId}/hooks`);
export const unbindGoalHook = (goalId: string, bindingId: string) =>
  api<{ deleted: string }>(`/goals/${goalId}/hooks/${bindingId}`, { method: "DELETE" });
export const bindDomainHook = (projectId: string, body: { hook_id: string; event: import("./types").HookEvent; seq?: number; params?: Record<string, string> }) =>
  api<import("./types").HookBinding>(`/domains/${projectId}/hooks`, { method: "POST", body: JSON.stringify(body) });
export const listDomainHooks = (projectId: string) =>
  api<import("./types").HookBinding[]>(`/domains/${projectId}/hooks`);
export const unbindDomainHook = (projectId: string, bindingId: string) =>
  api<{ deleted: string }>(`/domains/${projectId}/hooks/${bindingId}`, { method: "DELETE" });

// ── 对话工作台历史（服务端持久化，bug 2）──
// 列表只回元数据，打开某一段时才拉整段消息；换浏览器/换 origin 都能看到。
export const listChatConversations = () =>
  api<{ conversations: import("./types").ChatConversationMeta[] }>("/chat/conversations");

export const getChatConversation = (id: string) =>
  api<import("./types").ChatConversation>(`/chat/conversations/${encodeURIComponent(id)}`);

export const saveChatConversation = (
  id: string,
  body: {
    title: string;
    participants: string[];
    messages: unknown[];
    created_at: number;
    updated_at: number;
  }
) =>
  api<import("./types").ChatConversationMeta>(`/chat/conversations/${encodeURIComponent(id)}`, {
    method: "PUT",
    body: JSON.stringify(body),
  });

export const deleteChatConversation = (id: string) =>
  api<void>(`/chat/conversations/${encodeURIComponent(id)}`, { method: "DELETE" });

// ── 对话回合日志（Issue #4）：服务端可回放的 summary + 有界窗口 + 会话锚点 ──
export type ChatTurn = {
  conversation_id: string;
  seq: number;
  agent_id?: string;
  session_id?: string;
  role: "user" | "assistant" | "system" | "summary";
  text: string;
  created_at: number;
};

export type ChatTurnReplay = {
  conversation_id: string;
  summary?: string;
  turns: ChatTurn[];
  session_id?: string;
  total: number;
};

export const getChatTurnReplay = (id: string, params?: { agentId?: string; limit?: number }) => {
  const q = new URLSearchParams();
  if (params?.agentId) q.set("agent_id", params.agentId);
  if (params?.limit) q.set("limit", String(params.limit));
  const qs = q.toString();
  return api<ChatTurnReplay>(
    `/chat/conversations/${encodeURIComponent(id)}/replay${qs ? `?${qs}` : ""}`
  );
};

export const deleteChatTurns = (id: string) =>
  api<void>(`/chat/conversations/${encodeURIComponent(id)}/turns`, { method: "DELETE" });


// ── Loop 工作台 · 训练生命周期 ──
export const getTrainingLifecycle = (params?: { projectId?: string; days?: number }) => {
  const qs = new URLSearchParams();
  if (params?.projectId) qs.set("project_id", params.projectId);
  qs.set("days", String(params?.days ?? 90));
  return api<{ loops: TrainingLoop[] }>(`/training/lifecycle?${qs.toString()}`);
};

// ── Loop 工作台 · 成本与上下文 ──
export const getTaskUsage = (days = 30) =>
  api<{ tasks: TaskUsage[] }>(`/usage/tasks?days=${days}`);
