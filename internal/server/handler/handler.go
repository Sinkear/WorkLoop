// Package handler is the HTTP boundary for goal/run/agent/runtime/squad/
// comment/schedule CRUD.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/authscope"
	"github.com/Sinkear/workloop/internal/daemon"
	"github.com/Sinkear/workloop/internal/issue"
	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/notify"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

type Handlers struct {
	// Store backs read-only checks that do not belong to one service (eval
	// config resolution / agent existence). Optional in tests.
	Store    *store.Store
	Runtime  *service.RuntimeService
	Agent    *service.AgentService
	Goal     *service.GoalService
	Run      *service.RunService
	Comment  *service.CommentService
	Squad    *service.SquadService
	Schedule *service.ScheduleService
	Domain   *service.DomainService
	Settings *service.SettingsService
	IM       *notify.Connector
	// IssueWebhooks are the real-time issue triggers (M4-B), keyed by
	// provider ("github" | "gitcode"); absent = that provider's webhook
	// disabled (polling still covers intake).
	IssueWebhooks map[string]*issue.WebhookHandler
	// Daemon backs the git-side checks the CRUD layer cannot do itself
	// (决策 6-24: the domain git test runs git ls-remote — the daemon owns
	// git exec). nil = the check is skipped (tests construct handlers
	// without it).
	Daemon *daemon.Daemon
	// Machines is the remote-machine registry (the workloop CLI's link,
	// CLI 分支 Phase 1).
	Machines *service.MachineService
	// Skills is the skills library (CLI 分支 Phase 4).
	Skills *service.SkillService
	// AgentPin manages the sidebar-pin preference for agents (single-user:
	// per-agent only, no user dimension). Backs PUT /agents/{id}/pin and
	// GET /agents/pinned — the external frontend's "pin to sidebar" button.
	AgentPin *service.AgentPinService
	// TeamImport is the team-definition-repo import processor-run lifecycle.
	TeamImport *service.TeamImportService
	// Templates serves the GitCode YAML template library (list/get/refresh).
	Templates *service.TemplateService
	// TemplateApply orchestrates a template apply through the existing
	// services (agents/squad/domain/goal/schedule).
	TemplateApply *service.TemplateApplyService
	// Intake is the NL intake pipeline (Feishu IM + Web assistant).
	Intake *notify.IntakeService
	// Connection is the first-class squad ↔ repo binding: each row owns its
	// own webhook path + secret (contract: 仓库连接).
	Connection *service.ConnectionService
	// ProjectSquad is the collaboration membership (squad works for a
	// project), independent of the optional repo connection.
	ProjectSquad *service.ProjectSquadService
	// RSI is the training-session / trace-analysis service (训练分析).
	RSI *service.RSIService
	// Eval is the Phase E evaluation-set service (nil = feature off).
	Eval *service.EvalService
	// Jobs runs the long evaluation tasks off the request path (nil = built on
	// first submit from Eval; a test may inject one with a shorter timeout).
	Jobs *service.EvalJobRunner
	// jobsOnce guards the lazy build of Jobs (see eval_jobs.go).
	jobsOnce sync.Once
	// EvalExec holds the executor + judge used by the two execution endpoints.
	// nil = reads work, runs answer 409.
	EvalExec *service.EvalRuntime
	// Training is the resolved probe config (for GET /eval/training).
	Training *service.TrainingConfig
	// Judge is the resolved judging identity (nil = not loaded).
	Judge *service.JudgeConfig
	// Proposer is the resolved asking identity (nil = not loaded).
	Proposer *service.ProposerConfig
	// Blueprint is the spec-graph service (Phase A, docs/BLUEPRINT-PROPOSAL.md):
	// versioned orchestration blueprints — create/draft/publish + spec-graph
	// rendering. A goal pins a published version and the compiler turns it
	// into gated sub_goal rows.
	Blueprint *service.BlueprintService
	// ChatHistory persists the web chat workbench's conversations
	// (server-side so every browser sees the same history).
	ChatHistory *service.ChatHistoryService
	// ChatTurns is the server-side, replayable turn log of a conversation
	// (Issue #4): summary + bounded window, session anchor, HTTP read/replay.
	ChatTurns *service.ChatTurnService
	// Workspace reads a scratch goal's persistent project directory (materials
	// in, outputs out). nil = endpoint unavailable (tests may omit it).
	Workspace *service.WorkspaceService
	// Artifacts stores the immutable snapshots of declared node outputs.
	Artifacts *service.ArtifactService
	// Assets promotes goal artifacts into durable project-level assets.
	Assets *service.AssetService
	// Hooks is the lifecycle-hooks registry + bus-subscribed executor
	// (spec: tmp/hooks-spec.md v0.2). nil-safe: absent = hook endpoints
	// return 500s and no lifecycle firing (tests may omit it).
	Hooks *service.HookService
}

func (h *Handlers) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /runtimes", h.listRuntimes)
	mux.HandleFunc("POST /runtimes", h.createRuntime)
	mux.HandleFunc("GET /runtimes/{id}", h.getRuntime)
	mux.HandleFunc("GET /runtimes/{id}/models", h.getRuntimeModels)
	mux.HandleFunc("POST /runtimes/{id}/models/refresh", h.refreshRuntimeModels)
	mux.HandleFunc("DELETE /runtimes/{id}", h.deleteRuntime)

	mux.HandleFunc("GET /agents", h.listAgents)
	mux.HandleFunc("POST /agents", h.createAgent)
	mux.HandleFunc("GET /agents/{id}", h.getAgent)
	mux.HandleFunc("PUT /agents/{id}", h.updateAgent)
	mux.HandleFunc("DELETE /agents/{id}", h.deleteAgent)
	// Read-only preflight for the delete confirm dialog: live-work blockers
	// and the cascade counts (runs/schedules/terminal history).
	mux.HandleFunc("GET /agents/{id}/delete-impact", h.agentDeleteImpact)
	mux.HandleFunc("GET /agents/{id}/history", h.agentHistory)
	// Sidebar pin: PUT toggles one agent's pin, GET lists pinned ids. The
	// static /agents/pinned path wins over the /agents/{id} wildcard in
	// Go 1.22 ServeMux (more specific pattern first), so they don't collide.
	mux.HandleFunc("PUT /agents/{id}/pin", h.setAgentPin)
	mux.HandleFunc("GET /agents/pinned", h.listPinnedAgents)

	mux.HandleFunc("GET /goals", h.listGoals)
	mux.HandleFunc("POST /goals", h.createGoal)
	mux.HandleFunc("GET /goals/{id}", h.getGoal)
	mux.HandleFunc("DELETE /goals/{id}", h.deleteGoal)
	mux.HandleFunc("POST /goals/{id}/assign", h.assignGoal)
	mux.HandleFunc("POST /goals/{id}/cancel", h.cancelGoal)
	mux.HandleFunc("POST /goals/{id}/review", h.resolveGoalReview)
	mux.HandleFunc("POST /goals/{id}/submit-review", h.submitGoalReview)
	mux.HandleFunc("POST /goals/{id}/reopen", h.reopenGoal)
	mux.HandleFunc("POST /goals/{id}/activate", h.activateGoal)
	mux.HandleFunc("GET /goal-gates", h.listPendingGates)
	// Chat workbench history: list metadata, load one transcript, upsert,
	// delete. The transcript is the web client's opaque JSON array.
	mux.HandleFunc("GET /chat/conversations", h.listChatConversations)
	mux.HandleFunc("GET /chat/conversations/{id}", h.getChatConversation)
	mux.HandleFunc("PUT /chat/conversations/{id}", h.saveChatConversation)
	mux.HandleFunc("DELETE /chat/conversations/{id}", h.deleteChatConversation)
	// Server-side turn log (Issue #4): replayable summary + bounded window, the
	// session anchor, and the append/clear contract for the chat runtime.
	mux.HandleFunc("GET /chat/conversations/{id}/turns", h.listChatTurns)
	mux.HandleFunc("POST /chat/conversations/{id}/turns", h.appendChatTurn)
	mux.HandleFunc("GET /chat/conversations/{id}/replay", h.getChatReplay)
	mux.HandleFunc("DELETE /chat/conversations/{id}/turns", h.deleteChatTurns)
	mux.HandleFunc("GET /goals/{id}/blueprint-gates", h.listBlueprintGates)
	mux.HandleFunc("GET /goals/{id}/plan-alignment", h.getPlanAlignment)
	mux.HandleFunc("GET /goals/{id}/env-changes", h.listEnvChanges)
	// Scratch goal workspace: browse materials/ and outputs/ directly (the
	// repo-less counterpart of git branches). List one dir; read one file.
	mux.HandleFunc("GET /goals/{id}/workspace", h.getGoalWorkspace)
	mux.HandleFunc("GET /goals/{id}/workspace/file", h.getGoalWorkspaceFile)
	// Project-level workspace: materials/ (pinned), assets/ (promoted) and the
	// goal list. The task page only sees one goal's sandbox.
	mux.HandleFunc("GET /projects/{id}/workspace", h.getProjectWorkspace)
	mux.HandleFunc("GET /projects/{id}/workspace/file", h.getProjectWorkspaceFile)
	// Legacy aliases: `domain` is the backend's historical name for project.
	// New callers use /projects; these keep older docs/clients working.
	mux.HandleFunc("GET /domains/{id}/workspace", h.getProjectWorkspace)
	mux.HandleFunc("GET /domains/{id}/workspace/file", h.getProjectWorkspaceFile)
	// Declared node outputs: immutable snapshots per run/attempt. Metadata by
	// goal/run; raw content by artifact id (ETag = sha256).
	mux.HandleFunc("GET /goals/{id}/artifacts", h.listGoalArtifacts)
	mux.HandleFunc("GET /projects/{id}/artifacts", h.listProjectArtifacts)
	mux.HandleFunc("POST /projects/{id}/assets/promote", h.promoteProjectAsset)
	mux.HandleFunc("GET /projects/{id}/assets/versions", h.listProjectAssetVersions)
	mux.HandleFunc("GET /domains/{id}/artifacts", h.listProjectArtifacts)
	mux.HandleFunc("POST /domains/{id}/assets/promote", h.promoteProjectAsset)
	mux.HandleFunc("GET /domains/{id}/assets/versions", h.listProjectAssetVersions)
	mux.HandleFunc("GET /runs/{id}/artifacts", h.listRunArtifacts)
	mux.HandleFunc("GET /artifacts/{id}", h.getArtifact)
	mux.HandleFunc("POST /goals/{id}/blueprint-gates/{nodeKey}", h.resolveBlueprintGate)
	mux.HandleFunc("GET /goals/{id}/runs", h.listRuns)
	// Loop 工作台 cost page: per-task cost + context rollup (run usage rows).
	mux.HandleFunc("GET /usage/tasks", h.taskUsage)
	mux.HandleFunc("GET /goals/{id}/runs/{runId}/messages", h.listRunMessages)
	mux.HandleFunc("GET /runs/{runId}/messages", h.listRunMessagesByID)
	mux.HandleFunc("GET /goals/{id}/timeline", h.goalTimeline)
	mux.HandleFunc("GET /goals/{id}/sub-goals", h.listSubGoals)
	mux.HandleFunc("POST /goals/{id}/sub-goals", h.createSubGoal)
	mux.HandleFunc("GET /goals/{id}/sub-goals/{subGoalId}/verifications", h.listSubGoalVerifications)
	mux.HandleFunc("GET /goals/{id}/changes", h.listGoalChanges)
	mux.HandleFunc("GET /goals/{id}/comments", h.listComments)
	mux.HandleFunc("POST /goals/{id}/comments", h.createComment)

	// Phase E (evaluation sets): suites/cases/constraints/runs + the two
	// execution endpoints (validate, run round). Execution answers 409 until
	// an executor + judge are configured.
	mux.HandleFunc("GET /eval/suites", h.listEvalSuites)
	mux.HandleFunc("POST /eval/suites", h.createEvalSuite)
	mux.HandleFunc("GET /eval/suites/{id}", h.getEvalSuite)
	mux.HandleFunc("POST /eval/suites/{id}/cases", h.addEvalCase)
	mux.HandleFunc("POST /eval/suites/{id}/jobs", h.submitEvalJobEndpoint)
	mux.HandleFunc("GET /eval/suites/{id}/jobs", h.listEvalJobs)
	mux.HandleFunc("GET /eval/jobs/{id}", h.getEvalJob)
	mux.HandleFunc("POST /eval/suites/{id}/generate-cases", h.generateEvalCases)
	mux.HandleFunc("POST /eval/suites/{id}/freeze", h.freezeEvalSuite)
	mux.HandleFunc("GET /eval/suites/{id}/runs", h.listEvalRuns)
	mux.HandleFunc("POST /eval/suites/{id}/rounds", h.runEvalRound)
	mux.HandleFunc("POST /eval/suites/{id}/rejudge", h.rejudgeEvalSuite)
	mux.HandleFunc("POST /eval/suites/{id}/propose", h.proposeEvalPatch)
	mux.HandleFunc("GET /eval/constraints", h.listEvalConstraints)
	mux.HandleFunc("POST /eval/constraints", h.addEvalConstraint)
	mux.HandleFunc("POST /eval/cases/{id}/validate", h.validateEvalCase)
	mux.HandleFunc("GET /eval/training", h.trainingStatus)
	mux.HandleFunc("PUT /eval/training", h.saveTrainingConfig)

	// RSI (训练分析): sessions, findings, overview.
	// Loop 工作台 training tab: the six-stage training lifecycle per task.
	mux.HandleFunc("GET /training/lifecycle", h.trainingLifecycle)
	mux.HandleFunc("GET /rsi/sessions", h.listRsiSessions)
	mux.HandleFunc("GET /rsi/sessions/{id}", h.getRsiSession)
	mux.HandleFunc("GET /rsi/sessions/{id}/rounds", h.listRsiRounds)
	mux.HandleFunc("GET /rsi/overview", h.rsiOverview)
	mux.HandleFunc("PATCH /rsi/findings/{id}", h.patchRsiFinding)
	// Phase C: turn one finding into a pending proposal on the pinned workflow.
	mux.HandleFunc("POST /rsi/findings/{id}/proposal", h.draftProposalFromFinding)
	mux.HandleFunc("POST /rsi/sessions/{id}/retry", h.retryRsiSession)

	// W-RSI 编排图: live workflow graph for a goal / compact summaries for a
	// squad's recent goals (orchestration visibility, read-only).
	mux.HandleFunc("GET /workflows/goals/{goalId}", h.goalWorkflow)
	mux.HandleFunc("GET /workflows/squads/{squadId}", h.squadWorkflows)
	// Spec graph (Phase A): a blueprint version's normative graph, rendered
	// in the same shape as the execution graph (workflow-graph component
	// reuse, proposal §4.12).
	mux.HandleFunc("GET /workflows/blueprints/{versionId}", h.blueprintVersionGraph)

	// Blueprint CRUD (Phase A): the serialized orchestration authority.
	mux.HandleFunc("GET /blueprints", h.listBlueprints)
	mux.HandleFunc("POST /blueprints", h.createBlueprint)
	mux.HandleFunc("GET /blueprints/{id}", h.getBlueprint)
	mux.HandleFunc("DELETE /blueprints/{id}", h.deleteBlueprint)
	mux.HandleFunc("GET /blueprints/{id}/versions", h.listBlueprintVersions)
	mux.HandleFunc("POST /blueprints/{id}/versions", h.newBlueprintDraft)
	mux.HandleFunc("PUT /blueprint-versions/{versionId}", h.updateBlueprintDraft)
	mux.HandleFunc("DELETE /blueprint-versions/{versionId}", h.deleteBlueprintVersion)
	mux.HandleFunc("POST /blueprint-versions/{versionId}/publish", h.publishBlueprintVersion)
	mux.HandleFunc("GET /blueprint-versions/{versionId}/graph", h.blueprintVersionGraph)
	// P1 (issue #31): version-to-version structured diff so field-level
	// changes (assignee/brief) between versions are reviewable instead of
	// eyeballing two topology canvases side by side.
	mux.HandleFunc("GET /blueprint-versions/{versionId}/diff/{targetVersionId}", h.blueprintVersionDiff)
	// Phase C (proposal §12): patch proposals + diff + same-issue A/B.
	mux.HandleFunc("GET /blueprints/{id}/proposals", h.listBlueprintProposals)
	mux.HandleFunc("POST /blueprints/{id}/proposals", h.createBlueprintProposal)
	mux.HandleFunc("GET /blueprint-proposals/{proposalId}", h.getBlueprintProposal)
	mux.HandleFunc("GET /blueprint-proposals/{proposalId}/diff", h.blueprintProposalDiff)
	mux.HandleFunc("POST /blueprint-proposals/{proposalId}/approve", h.approveBlueprintProposal)
	mux.HandleFunc("POST /blueprint-proposals/{proposalId}/reject", h.rejectBlueprintProposal)
	mux.HandleFunc("POST /blueprint-proposals/{proposalId}/next-round", h.nextRoundFromProposal)
	mux.HandleFunc("GET /workflows/blueprints/{id}/ab", h.blueprintABCompare)

	mux.HandleFunc("GET /squads", h.listSquads)
	mux.HandleFunc("POST /squads", h.createSquad)
	mux.HandleFunc("POST /squads/{id}/default-workflow", h.ensureSquadDefaultWorkflow)
	mux.HandleFunc("GET /squads/{id}", h.getSquad)
	mux.HandleFunc("PUT /squads/{id}", h.updateSquad)
	mux.HandleFunc("DELETE /squads/{id}", h.deleteSquad)
	mux.HandleFunc("POST /squads/{id}/members", h.addSquadMember)
	mux.HandleFunc("GET /squads/{id}/members", h.listSquadMembers)
	mux.HandleFunc("DELETE /squads/{id}/members/{memberId}", h.removeSquadMember)
	// Role vocabulary registry (proposal §11.8): per-squad words + the
	// cross-squad listing the blueprint author reads for alignment.
	mux.HandleFunc("GET /squads/{id}/roles", h.listSquadRoles)
	mux.HandleFunc("POST /squads/{id}/roles", h.registerSquadRole)
	mux.HandleFunc("DELETE /squads/{id}/roles/{name}", h.removeSquadRole)
	mux.HandleFunc("GET /squads/{id}/projects", h.listSquadProjects)
	mux.HandleFunc("GET /squad-roles", h.listAllSquadRoles)

	mux.HandleFunc("GET /schedules", h.listSchedules)
	mux.HandleFunc("POST /schedules", h.createSchedule)
	mux.HandleFunc("GET /schedules/{id}", h.getSchedule)
	mux.HandleFunc("GET /schedules/{id}/runs", h.listScheduleRuns)
	mux.HandleFunc("DELETE /schedules/{id}", h.deleteSchedule)
	mux.HandleFunc("PUT /schedules/{id}", h.updateSchedule)
	mux.HandleFunc("PUT /schedules/{id}/enabled", h.setScheduleEnabled)

	mux.HandleFunc("GET /domains", h.listDomains)
	mux.HandleFunc("GET /machines", h.listMachines)
	mux.HandleFunc("GET /skills", h.listSkills)
	mux.HandleFunc("POST /skills", h.createSkill)
	mux.HandleFunc("POST /skills/install-from-repo", h.installSkillFromRepo)
	mux.HandleFunc("DELETE /skills/{id}", h.deleteSkill)
	mux.HandleFunc("PUT /skills/{id}/source", h.setSkillSource)
	mux.HandleFunc("DELETE /skills/{id}/source", h.clearSkillSource)
	mux.HandleFunc("GET /skills/{id}/sync", h.compareSkillSync)
	mux.HandleFunc("GET /skills/{id}/check", h.checkSkillSync)
	mux.HandleFunc("POST /skills/{id}/sync", h.syncSkill)
	mux.HandleFunc("POST /skills/{id}/pull-request", h.pullRequestSkill)

	// Hooks: registry CRUD + bindings + run history (spec §5.1).
	mux.HandleFunc("GET /hooks", h.listHooks)
	mux.HandleFunc("GET /hooks/events", h.listHookEvents)
	mux.HandleFunc("POST /hooks", h.createHook)
	mux.HandleFunc("GET /hooks/{id}", h.getHook)
	mux.HandleFunc("PUT /hooks/{id}", h.updateHook)
	mux.HandleFunc("PUT /hooks/{id}/content", h.updateHookContent)
	mux.HandleFunc("POST /hooks/{id}/test", h.testHook)
	mux.HandleFunc("DELETE /hooks/{id}", h.deleteHook)
	mux.HandleFunc("GET /hooks/{id}/runs", h.listHookRuns)
	mux.HandleFunc("POST /goals/{goalID}/hooks", h.bindGoalHook)
	mux.HandleFunc("GET /goals/{goalID}/hooks", h.listGoalHooks)
	mux.HandleFunc("DELETE /goals/{goalID}/hooks/{bindingID}", h.unbindGoalHook)
	mux.HandleFunc("POST /domains/{projectID}/hooks", h.bindDomainHook)
	mux.HandleFunc("GET /domains/{projectID}/hooks", h.listDomainHooks)
	mux.HandleFunc("DELETE /domains/{projectID}/hooks/{bindingID}", h.unbindDomainHook)
	mux.HandleFunc("POST /teams/import", h.importTeam)
	mux.HandleFunc("GET /teams/import", h.listTeamImports)
	mux.HandleFunc("GET /teams/import/{runId}", h.getTeamImport)
	// Templates: the GitCode YAML template library + its apply paths.
	mux.HandleFunc("GET /templates", h.listTemplates)
	mux.HandleFunc("GET /templates/{kind}/{id}", h.getTemplate)
	mux.HandleFunc("GET /templates/repo", h.getTemplateRepo)
	mux.HandleFunc("PUT /templates/repo", h.putTemplateRepo)
	mux.HandleFunc("POST /templates/refresh", h.refreshTemplates)
	mux.HandleFunc("POST /templates/squads/{id}/apply", h.applySquadTemplate)
	mux.HandleFunc("POST /templates/projects/{id}/apply", h.applyProjectTemplate)
	mux.HandleFunc("POST /templates/agents/{id}/apply", h.applyAgentTemplate)
	mux.HandleFunc("POST /templates/workflows/{id}/apply", h.applyWorkflowTemplate)
	// 解除加入: clear the “已加入” badge without deleting the produced copy.
	// The record + detach tombstone live in app_settings; the handler never
	// touches the entity itself.
	mux.HandleFunc("DELETE /templates/{kind}/{id}/applied", h.clearTemplateApplied)
	mux.HandleFunc("POST /templates/import/preview", h.previewTemplateImport)
	mux.HandleFunc("POST /templates/import", h.importTemplate)
	mux.HandleFunc("POST /intake", h.sendIntake)
	mux.HandleFunc("POST /intake/dispatch", h.intakeCreate)
	mux.HandleFunc("GET /intake/{runId}", h.getIntakeResult)
	mux.HandleFunc("POST /domains", h.createDomain)
	mux.HandleFunc("GET /domains/{id}", h.getDomain)
	mux.HandleFunc("PUT /domains/{id}", h.updateDomain)
	mux.HandleFunc("DELETE /domains/{id}", h.deleteDomain)
	mux.HandleFunc("GET /domains/{id}/squads", h.listProjectSquads)
	mux.HandleFunc("POST /domains/{id}/squads", h.addProjectSquad)
	mux.HandleFunc("DELETE /domains/{id}/squads/{squadID}", h.removeProjectSquad)
	// Repository-level webhook setup panel (contract §2): read the effective
	// secret source + host hook registrations + recent deliveries, register
	// the hook, and rebind the routing assignees straight from the squad page
	// (PATCH skips the git-connectivity gate — see Domain.SetAssignees).
	mux.HandleFunc("GET /domains/{id}/webhook", h.getDomainWebhook)
	mux.HandleFunc("POST /domains/{id}/webhook/register", h.registerDomainWebhook)
	// PUT .../webhook/secret sets or clears the repo-level secret explicitly
	// (an empty string clears it, falling back to platform.webhook_secret).
	mux.HandleFunc("PUT /domains/{id}/webhook/secret", h.setDomainWebhookSecret)
	mux.HandleFunc("PATCH /domains/{id}/assignees", h.patchDomainAssignees)
	// Project-level acceptance mode (验收级别): the explicit set/clear path
	// (PUT's empty acceptance_level means "unchanged").
	mux.HandleFunc("PATCH /domains/{id}/acceptance", h.patchDomainAcceptance)

	// Repository connections (contract §3): every squad↔repo binding has its
	// OWN /webhooks/{provider}/{connectionID} endpoint + secret, so two
	// squads on one repo no longer overwrite each other.
	mux.HandleFunc("GET /connections", h.listConnections)
	mux.HandleFunc("POST /squads/{id}/connections", h.createSquadConnection)
	mux.HandleFunc("PATCH /connections/{id}", h.updateConnection)
	mux.HandleFunc("DELETE /connections/{id}", h.deleteConnection)
	mux.HandleFunc("GET /connections/{id}/webhook", h.getConnectionWebhook)
	mux.HandleFunc("POST /connections/{id}/webhook/register", h.registerConnectionWebhook)
	mux.HandleFunc("POST /webhooks/{provider}/{connectionID}", h.connectionWebhook)

	mux.HandleFunc("GET /gate-decisions/stats", h.gateStats)

	mux.HandleFunc("POST /issue-comments", h.createIssueComment)
	mux.HandleFunc("POST /webhooks/github", h.githubWebhook)
	mux.HandleFunc("POST /webhooks/gitcode", h.gitcodeWebhook)
	mux.HandleFunc("GET /settings/platform", h.getPlatformSettings)
	mux.HandleFunc("PUT /settings/platform", h.putPlatformSettings)
	mux.HandleFunc("GET /im/feishu/status", h.imStatus)
	mux.HandleFunc("POST /im/feishu/connect", h.imConnect)
	mux.HandleFunc("DELETE /im/feishu/connect", h.imDisconnect)
}

// ── runtime ──

func (h *Handlers) createRuntime(w http.ResponseWriter, r *http.Request) {
	var rt service.Runtime
	if err := json.NewDecoder(r.Body).Decode(&rt); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Runtime.Create(r.Context(), rt)
	writeJSON(w, out, err)
}
func (h *Handlers) listRuntimes(w http.ResponseWriter, r *http.Request) {
	out, err := h.Runtime.List(r.Context())
	writeJSON(w, out, err)
}
func (h *Handlers) getRuntime(w http.ResponseWriter, r *http.Request) {
	out, err := h.Runtime.Get(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}
func (h *Handlers) deleteRuntime(w http.ResponseWriter, r *http.Request) {
	if err := h.Runtime.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handlers) getRuntimeModels(w http.ResponseWriter, r *http.Request) {
	out, err := h.Runtime.Models(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// refreshRuntimeModels forces a fresh model detection on the runtime's
// machine (POST /runtimes/{id}/models/refresh), bypassing the machine's
// 30-minute cache, and persists the authoritative result. Status mapping:
// 404 unknown runtime, 409 offline / local runtime, 502 probe failure.
func (h *Handlers) refreshRuntimeModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	cur, err := h.Runtime.Models(ctx, id)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if h.Daemon == nil || cur.MachineID == "" {
		writeErr(w, http.StatusConflict, fmt.Errorf("runtime %q has no machine to probe — models can only be refreshed for a machine-backed runtime", cur.Name))
		return
	}
	res, err := h.Daemon.RefreshRuntimeModels(ctx, cur.MachineID, cur.CLI)
	if err != nil {
		if errors.Is(err, daemon.ErrMachineOffline) {
			writeErr(w, http.StatusConflict, err)
		} else {
			writeErr(w, http.StatusBadGateway, err)
		}
		return
	}
	// The machine clock may differ from the daemon's; the persisted
	// detected_at is the daemon's write time (the same clock GET already
	// exposes), so the UI never sees a future/past skew.
	detectedAt := time.Now().UTC().Format(time.RFC3339)
	out, err := h.Runtime.SetModels(ctx, id, res.Models, detectedAt)
	if err == nil && res.ProbeOK != nil {
		// ProbeOK is nil for machines that cannot run the prompt probe; leave
		// their previous health untouched instead of inventing a failure.
		out, err = h.Runtime.SetProbe(ctx, id, *res.ProbeOK, res.ProbeError, detectedAt)
	}
	writeJSON(w, out, err)
}

// ── agent ──

func (h *Handlers) createAgent(w http.ResponseWriter, r *http.Request) {
	var a service.Agent
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Agent.Create(r.Context(), a)
	if err == nil && h.Daemon != nil {
		go h.Daemon.PushAgentSkills(context.Background(), out.ID)
	}
	writeJSON(w, out, err)
}
func (h *Handlers) listAgents(w http.ResponseWriter, r *http.Request) {
	out, err := h.Agent.List(r.Context())
	if err == nil && scopedRequest(r) {
		for i := range out {
			redactAgentSecrets(&out[i])
		}
	}
	writeJSON(w, out, err)
}
func (h *Handlers) getAgent(w http.ResponseWriter, r *http.Request) {
	out, err := h.Agent.Get(r.Context(), r.PathValue("id"))
	if err == nil && scopedRequest(r) {
		redactAgentSecrets(out)
	}
	writeJSON(w, out, err)
}

// scopedRequest reports whether the request authenticated with a chat-scoped
// token instead of the full worker credential. Scoped tokens are for the
// steward's platform CLI; they must not read agent env/system prompts or
// repository credentials even though the route surface is read-only.
func scopedRequest(r *http.Request) bool {
	_, ok := authscope.ClaimsFromContext(r.Context())
	return ok
}

func redactAgentSecrets(a *service.Agent) {
	if a == nil {
		return
	}
	a.SystemPrompt = ""
	a.Env = map[string]string{}
	a.McpServers = nil
}

func redactDomainSecrets(d *service.Domain) {
	if d == nil {
		return
	}
	d.GitCredentials = ""
	d.WebhookSecret = ""
}

// agentHistory returns the agent's past runs joined to their goals — the
// chat surface's "what have I done" view. Read-only, no token: the agent id
// comes from the path (chat has no run token, so this stays off the /rpc
// resolve path). ?limit=N (default 20), ?status=completed|failed|... filters
// by run.status.
func (h *Handlers) agentHistory(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if s := r.URL.Query().Get("limit"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			limit = n
		}
	}
	status := r.URL.Query().Get("status")
	out, err := h.Run.HistoryByAgent(r.Context(), r.PathValue("id"), limit, status)
	writeJSON(w, out, err)
}
func (h *Handlers) updateAgent(w http.ResponseWriter, r *http.Request) {
	var a service.Agent
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Agent.Update(r.Context(), r.PathValue("id"), a)
	if err == nil && h.Daemon != nil {
		go h.Daemon.PushAgentSkills(context.Background(), out.ID)
	}
	writeJSON(w, out, err)
}
func (h *Handlers) deleteAgent(w http.ResponseWriter, r *http.Request) {
	// Resolve the machine BEFORE the delete — after it, the agent row is
	// gone and the machine's skill dirs would keep the stale union.
	machineID := ""
	if h.Daemon != nil {
		machineID = h.Daemon.AgentMachineID(r.Context(), r.PathValue("id"))
	}
	if err := h.Agent.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err) // maps ErrValidation→400, ErrNotFound→404, else 500
		return
	}
	if h.Daemon != nil && machineID != "" {
		go h.Daemon.PushMachineSkills(context.Background(), machineID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// agentDeleteImpact returns the preflight summary for the delete confirm
// dialog: live-work blockers (queued/running runs, non-terminal goals) plus
// the cascade counts. Unknown agent → 404 via service.ErrNotFound.
func (h *Handlers) agentDeleteImpact(w http.ResponseWriter, r *http.Request) {
	out, err := h.Agent.DeleteImpact(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// ── agent pin ──

// setAgentPin toggles the sidebar-pin state for one agent.
// PUT /agents/{id}/pin  body {"pinned": bool} — mirrors the
// PUT /schedules/{id}/enabled toggle pattern. Idempotent: repeating the same
// state is a no-op. Agent existence is checked in the service (→ 400 if missing).
func (h *Handlers) setAgentPin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pinned bool `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, nil, service.NewValidationError("invalid body: "+err.Error()))
		return
	}
	if err := h.AgentPin.SetPinned(r.Context(), r.PathValue("id"), body.Pinned); err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"agent_id": r.PathValue("id"), "pinned": body.Pinned}, nil)
}

// listPinnedAgents returns the IDs of agents pinned to the sidebar.
// GET /agents/pinned → ["id1", ...] ([] when none pinned). The frontend pairs
// this with GET /agents to mark each agent's pin button state.
func (h *Handlers) listPinnedAgents(w http.ResponseWriter, r *http.Request) {
	ids, err := h.AgentPin.ListPinned(r.Context())
	writeJSON(w, ids, err)
}

// ── goal ──

func (h *Handlers) createGoal(w http.ResponseWriter, r *http.Request) {
	var g service.Goal
	if err := json.NewDecoder(r.Body).Decode(&g); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Goal.Create(r.Context(), g)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	// P0-2 (决策 6-15②): an active agent/squad goal's first run is born IN
	// Create's transaction — no caller-side enqueue here anymore.
	writeJSON(w, out, nil)
}

// listGoals returns all goals, or the N most recent when ?limit=N is given.
// limit must be a positive integer if present (0/absent means all).
func (h *Handlers) listGoals(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("limit must be a positive integer, got %q", raw))
			return
		}
		limit = n
	}
	out, err := h.Goal.List(r.Context())
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	writeJSON(w, out, nil)
}
func (h *Handlers) getGoal(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.Get(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}
func (h *Handlers) deleteGoal(w http.ResponseWriter, r *http.Request) {
	if err := h.Goal.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handlers) assignGoal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AssigneeType string `json:"assignee_type"`
		AssigneeID   string `json:"assignee_id"`
		HandoffNote  string `json:"handoff_note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// HTTP assign = the human's action (决策 5-6: the HTTP surface carries no
	// agent identity; agent handoffs go through the MCP handoff_goal tool).
	out, err := h.Goal.Assign(r.Context(), r.PathValue("id"), body.AssigneeType, body.AssigneeID, body.HandoffNote, "", "")
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	// P0-2 (决策 6-15②): the new owner's run and the handoff_event back-fill
	// happen inside Assign's transaction — one handoff semantic, no
	// caller-side enqueue (or CompleteHandoff) here anymore.
	writeJSON(w, out, nil)
}
func (h *Handlers) cancelGoal(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.Cancel(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

func (h *Handlers) resolveGoalReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Goal.ResolveReview(r.Context(), r.PathValue("id"), "", body.Decision, body.Reason, "human")
	writeJSON(w, out, err)
}

// resolveBlueprintGate records the human decision on a held blueprint gate
// (Phase B-3, §4.2): settle the holder verified, prune the unchosen
// branches, release the chosen one. The action must be one the gate
// declares (ValidationErrors → 400); re-deciding a settled gate is a
// conflict (409).
func (h *Handlers) resolveBlueprintGate(w http.ResponseWriter, r *http.Request) {
	if h.Goal == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("goal service not configured"))
		return
	}
	var body struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.Goal.ResolveBlueprintGate(r.Context(), r.PathValue("id"), r.PathValue("nodeKey"), body.Action, body.Reason, "human"); err != nil {
		writeJSON(w, nil, err) // errors.Is classifies: validation→400, conflict→409, not found→404
		return
	}
	writeJSON(w, map[string]any{"resolved": true, "node_key": r.PathValue("nodeKey"), "action": body.Action}, nil)
}

// getPlanAlignment returns the plan-vs-actual join: compiled spec nodes,
// their sub_goal/run attachments, unplanned work and consult dispatches.
func (h *Handlers) getPlanAlignment(w http.ResponseWriter, r *http.Request) {
	if h.Goal == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("goal service not configured"))
		return
	}
	out, err := h.Goal.PlanAlignment(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, out, nil)
}

// listEnvChanges returns the scratch environment-change ledger: what each
// executor actually did to an environment (versions before/after, snapshot,
// manifest hash), so an outcome can be attributed and audited after the fact.
func (h *Handlers) listEnvChanges(w http.ResponseWriter, r *http.Request) {
	if h.Goal == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("goal service not configured"))
		return
	}
	out, err := h.Goal.ListEnvChanges(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, out, nil)
}

// listPendingGates returns every OPEN blueprint gate across all goals — the
// workbench feed and nav badge. It is read-only; deciding a gate still goes
// through POST /goals/{id}/blueprint-gates/{nodeKey} (the transactional path).
func (h *Handlers) listPendingGates(w http.ResponseWriter, r *http.Request) {
	if h.Goal == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("goal service not configured"))
		return
	}
	out, err := h.Goal.ListPendingGates(r.Context())
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"gates": out}, nil)
}

// listBlueprintGates returns the goal's open human decision cards (held
// gates only — pending gates have no decision to make yet, settled ones
// are history).
func (h *Handlers) listBlueprintGates(w http.ResponseWriter, r *http.Request) {
	if h.Goal == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("goal service not configured"))
		return
	}
	out, err := h.Goal.ListHeldGates(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"gates": out}, nil)
}

// submitGoalReview moves an ACTIVE goal into review at the owner's explicit
// request (task 8.2) — the positive counterpart of the gate park. Returns the
// updated goal wrapped in {"goal": ...}; an empty body is accepted (default
// review request), malformed JSON and service ValidationErrors are 400.
func (h *Handlers) submitGoalReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Goal.SubmitForReview(r.Context(), r.PathValue("id"), body.Reason)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"goal": out}, nil)
}

// reopenGoal restarts a failed/cancelled goal (the human take-over path).

func (h *Handlers) reopenGoal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	out, err := h.Goal.Reopen(r.Context(), r.PathValue("id"), body.Reason, "")
	writeJSON(w, out, err)
}

// activateGoal moves a backlog goal into execution (决策 6-14: the missing
// backlog → active edge — a goal created without an assignee had no path
// back into the pipeline).
func (h *Handlers) activateGoal(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.Activate(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

func (h *Handlers) listRuns(w http.ResponseWriter, r *http.Request) {
	out, err := h.Run.List(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// goalTimeline returns the goal's execution flow — runs, human/system
// actions, and gate decisions merged in time order (see GoalService.Timeline).
func (h *Handlers) goalTimeline(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.Timeline(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listRunMessages returns the run's live interaction stream — the Web run
// detail's "what is the agent doing right now" view.
func (h *Handlers) listRunMessages(w http.ResponseWriter, r *http.Request) {
	out, err := h.Run.ListMessages(r.Context(), r.PathValue("runId"))
	writeJSON(w, out, err)
}

// listRunMessagesByID is the goal-less variant for processor runs (intake) —
// they have no goal to scope under.
func (h *Handlers) listRunMessagesByID(w http.ResponseWriter, r *http.Request) {
	out, err := h.Run.ListMessages(r.Context(), r.PathValue("runId"))
	writeJSON(w, out, err)
}

// ── comment ──

func (h *Handlers) createComment(w http.ResponseWriter, r *http.Request) {
	var c service.Comment
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	c.GoalID = r.PathValue("id")
	out, err := h.Comment.Create(r.Context(), c)
	writeJSON(w, out, err)
}
func (h *Handlers) listComments(w http.ResponseWriter, r *http.Request) {
	out, err := h.Comment.List(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// ── squad ──

func (h *Handlers) createSquad(w http.ResponseWriter, r *http.Request) {
	var sq service.Squad
	if err := json.NewDecoder(r.Body).Decode(&sq); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Squad.Create(r.Context(), sq)
	if err == nil && out != nil && h.Blueprint != nil {
		// Every newly created squad gets a default workflow: the task form
		// resolves it, and without one a squad task can only auto-decompose
		// (never iterate). A failure here must not undo the squad — report
		// the squad and leave the workflow for the explicit repair endpoint.
		if _, _, _, werr := h.Blueprint.EnsureDefaultWorkflow(r.Context(), out.ID); werr != nil {
			logging.Warnf("squad %s: generate default workflow: %v", out.ID, werr)
		} else if fresh, ferr := h.Squad.Get(r.Context(), out.ID); ferr == nil {
			out = fresh
		}
	}
	writeJSON(w, out, err)
}
func (h *Handlers) ensureSquadDefaultWorkflow(w http.ResponseWriter, r *http.Request) {
	if h.Blueprint == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("workflow service not configured"))
		return
	}
	id := r.PathValue("id")
	if _, err := h.Squad.Get(r.Context(), id); err != nil {
		writeJSON(w, nil, err)
		return
	}
	bp, version, created, err := h.Blueprint.EnsureDefaultWorkflow(r.Context(), id)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	out, _ := h.Squad.Get(r.Context(), id)
	writeJSON(w, map[string]any{
		"squad": out, "blueprint": bp, "version": version, "created": created,
	}, nil)
}
func (h *Handlers) listSquads(w http.ResponseWriter, r *http.Request) {
	out, err := h.Squad.List(r.Context())
	writeJSON(w, out, err)
}
func (h *Handlers) getSquad(w http.ResponseWriter, r *http.Request) {
	out, err := h.Squad.Get(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}
func (h *Handlers) updateSquad(w http.ResponseWriter, r *http.Request) {
	var sq service.Squad
	if err := json.NewDecoder(r.Body).Decode(&sq); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Squad.Update(r.Context(), r.PathValue("id"), sq)
	writeJSON(w, out, err)
}
func (h *Handlers) deleteSquad(w http.ResponseWriter, r *http.Request) {
	if err := h.Squad.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handlers) removeSquadMember(w http.ResponseWriter, r *http.Request) {
	if err := h.Squad.RemoveMember(r.Context(), r.PathValue("id"), r.PathValue("memberId")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handlers) addSquadMember(w http.ResponseWriter, r *http.Request) {
	var m service.SquadMember
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Squad.AddMember(r.Context(), r.PathValue("id"), m.MemberType, m.MemberID, m.Role)
	writeJSON(w, out, err)
}
func (h *Handlers) listSquadMembers(w http.ResponseWriter, r *http.Request) {
	out, err := h.Squad.ListMembers(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// ── squad role vocabulary registry (proposal §11.8) ──

func (h *Handlers) listSquadRoles(w http.ResponseWriter, r *http.Request) {
	out, err := h.Squad.ListRoles(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

func (h *Handlers) registerSquadRole(w http.ResponseWriter, r *http.Request) {
	var role service.SquadRole
	if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Squad.RegisterRole(r.Context(), r.PathValue("id"), role.Name, role.Description)
	writeJSON(w, out, err)
}

func (h *Handlers) removeSquadRole(w http.ResponseWriter, r *http.Request) {
	if err := h.Squad.RemoveRole(r.Context(), r.PathValue("id"), r.PathValue("name")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) listAllSquadRoles(w http.ResponseWriter, r *http.Request) {
	out, err := h.Squad.ListAllRoles(r.Context())
	writeJSON(w, out, err)
}

// ── schedule ──

func (h *Handlers) createSchedule(w http.ResponseWriter, r *http.Request) {
	var sch service.Schedule
	if err := json.NewDecoder(r.Body).Decode(&sch); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Schedule.Create(r.Context(), sch)
	writeJSON(w, out, err)
}
func (h *Handlers) updateSchedule(w http.ResponseWriter, r *http.Request) {
	var sch service.Schedule
	if err := json.NewDecoder(r.Body).Decode(&sch); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Schedule.Update(r.Context(), r.PathValue("id"), sch)
	writeJSON(w, out, err)
}
func (h *Handlers) listSchedules(w http.ResponseWriter, r *http.Request) {
	out, err := h.Schedule.List(r.Context())
	writeJSON(w, out, err)
}
func (h *Handlers) getSchedule(w http.ResponseWriter, r *http.Request) {
	out, err := h.Schedule.Get(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listScheduleRuns returns a schedule's firing history — each firing's
// planned time, the goal it produced and that goal's current status (the
// web schedule detail's history view).
func (h *Handlers) listScheduleRuns(w http.ResponseWriter, r *http.Request) {
	out, err := h.Schedule.ListRuns(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}
func (h *Handlers) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	if err := h.Schedule.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err) // maps ErrValidation→400, ErrNotFound→404, else 500
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setScheduleEnabled toggles a schedule without deleting it (the IM intake
// "停掉定时任务" flow and the Web toggle share this).
func (h *Handlers) setScheduleEnabled(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, nil, service.NewValidationError("invalid body: "+err.Error()))
		return
	}
	out, err := h.Schedule.SetEnabled(r.Context(), r.PathValue("id"), body.Enabled)
	if err != nil {
		// writeJSON (not a hardcoded 500): validation errors (coded, e.g. the
		// built-in guard if it ever lands here) map to 400, ErrNotFound to 404.
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, out, nil)
}

// ── domain ──

func (h *Handlers) createDomain(w http.ResponseWriter, r *http.Request) {
	var d service.Domain
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// 决策 6-24 延伸：repo 域必须通过 git 连接测试才能创建——仓库/分支/token
	// 在配置期验证，而不是留给第一次 run 的 clone/fetch 失败。scratch 无
	// git_url 跳过；URL 留空交给 Create 自己的校验（报错更准确）。
	if d.Type != "scratch" {
		if _, ok := h.testGitAndRespond(w, r, d.GitURL, d.GitCredentials, &d.DefaultBranch); !ok {
			return
		}
	}
	out, err := h.Domain.Create(r.Context(), d)
	writeJSON(w, out, err)
}
func (h *Handlers) listDomains(w http.ResponseWriter, r *http.Request) {
	out, err := h.Domain.List(r.Context())
	if err == nil && scopedRequest(r) {
		for i := range out {
			redactDomainSecrets(&out[i])
		}
	}
	writeJSON(w, out, err)
}

// listMachines returns the registered remote machines (CLI 分支 Phase 1):
// connection status + the agent CLIs each machine probed.
func (h *Handlers) listMachines(w http.ResponseWriter, r *http.Request) {
	if h.Machines == nil {
		writeJSON(w, []service.Machine{}, nil)
		return
	}
	out, err := h.Machines.List(r.Context())
	writeJSON(w, out, err)
}

// ── skills (CLI 分支 Phase 4) ──

func (h *Handlers) listSkills(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeJSON(w, []service.Skill{}, nil)
		return
	}
	out, err := h.Skills.List(r.Context())
	writeJSON(w, out, err)
}

func (h *Handlers) createSkill(w http.ResponseWriter, r *http.Request) {
	// Two upload modes: a multipart form carrying the skill as a ZIP
	// archive (scripts + binary assets — the way the web UI uploads), or
	// the legacy JSON body of text files (=== blocks) which the service
	// archives the same way. The skill's name/description are PARSED from
	// the archive's SKILL.md by the service — the caller does not supply
	// them. A zip without a valid SKILL.md is rejected as "not a skill".
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("file is required: %w", err))
			return
		}
		defer file.Close()
		zipData, err := io.ReadAll(file)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		out, err := h.Skills.CreateFromZip(r.Context(), zipData)
		writeJSON(w, out, err)
		return
	}
	var body struct {
		Files map[string]string `json:"files"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Skills.Create(r.Context(), body.Files)
	writeJSON(w, out, err)
}

func (h *Handlers) deleteSkill(w http.ResponseWriter, r *http.Request) {
	skillID := r.PathValue("id")
	// Collect the users BEFORE the delete; after it, each affected agent's
	// machine gets a config.push whose expected set no longer contains the
	// skill — the machine removes the directory.
	agents := []string{}
	if h.Daemon != nil {
		agents = h.Daemon.SkillAgents(r.Context(), skillID)
	}
	if err := h.Skills.Delete(r.Context(), skillID); err != nil {
		writeJSON(w, nil, err)
		return
	}
	if h.Daemon != nil {
		for _, id := range agents {
			go h.Daemon.PushAgentSkills(context.Background(), id)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── skills: remote source / sync / pull request (feature: remote skill source) ──

// setSkillSource binds or updates the skill's remote git repository.
func (h *Handlers) setSkillSource(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	var in service.SkillSourceInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Skills.SetSource(r.Context(), r.PathValue("id"), in)
	writeJSON(w, out, err)
}

// clearSkillSource removes the remote binding (token included).
func (h *Handlers) clearSkillSource(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	out, err := h.Skills.ClearSource(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// compareSkillSync diffs local files vs the remote source (read-only).
func (h *Handlers) compareSkillSync(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	out, err := h.Skills.Compare(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// checkSkillSync is the lightweight update probe: `git ls-remote` for the
// branch head vs the last-sync SHA. One round trip, no clone, no diff.
func (h *Handlers) checkSkillSync(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	out, err := h.Skills.Check(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// installSkillFromRepo installs a NEW skill by pulling it from a remote
// repository: clone, create, bind the source, stamp the install baseline.
func (h *Handlers) installSkillFromRepo(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	var in service.SkillSourceInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Skills.InstallFromRepo(r.Context(), in)
	writeJSON(w, out, err)
}

// syncSkill pulls the skill from its remote source (replace local files).
func (h *Handlers) syncSkill(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	skillID := r.PathValue("id")
	var body struct {
		Direction string `json:"direction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Collect the users BEFORE a pull rewrites the package: after it, each
	// affected agent's machine gets the refreshed config.push (mirrors
	// deleteSkill's pattern).
	agents := []string{}
	if h.Daemon != nil {
		agents = h.Daemon.SkillAgents(r.Context(), skillID)
	}
	out, err := h.Skills.Sync(r.Context(), skillID, body.Direction)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if out.Action == "pulled" && h.Daemon != nil {
		for _, id := range agents {
			go h.Daemon.PushAgentSkills(context.Background(), id)
		}
	}
	writeJSON(w, out, nil)
}

// pullRequestSkill submits the local skill changes as a PR on the remote.
func (h *Handlers) pullRequestSkill(w http.ResponseWriter, r *http.Request) {
	if h.Skills == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("skills library not configured"))
		return
	}
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	// The body is optional: an empty request is a valid "use defaults" call.
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	out, err := h.Skills.PullRequest(r.Context(), r.PathValue("id"), body.Title, body.Body)
	writeJSON(w, out, err)
}

// ── team import (processor-run-driven) ──

func (h *Handlers) importTeam(w http.ResponseWriter, r *http.Request) {
	var req service.ImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.TeamImport == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("team import service not configured"))
		return
	}
	if _, ok := h.testGitAndRespond(w, r, req.GitURL, req.GitCredentials, &req.DefaultBranch); !ok {
		return
	}
	ti, run, err := h.TeamImport.ImportTeam(r.Context(), req)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"team_import": ti, "run": run}, nil)
}

func (h *Handlers) getTeamImport(w http.ResponseWriter, r *http.Request) {
	if h.TeamImport == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("team import service not configured"))
		return
	}
	out, err := h.TeamImport.GetByRun(r.Context(), r.PathValue("runId"))
	writeJSON(w, out, err)
}

func (h *Handlers) listTeamImports(w http.ResponseWriter, r *http.Request) {
	if h.TeamImport == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("team import service not configured"))
		return
	}
	out, err := h.TeamImport.ListActive(r.Context())
	writeJSON(w, out, err)
}

func (h *Handlers) sendIntake(w http.ResponseWriter, r *http.Request) {
	if h.Intake == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("intake service not configured"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid body"))
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("empty text"))
		return
	}
	run, err := h.Intake.EnqueueWeb(r.Context(), body.Text)
	writeJSON(w, map[string]string{"run_id": run.ID}, err)
}

// intakeCreate is the chat-as-tool entry point (决策7-5): the steward agent
// calls `workloop create goal` etc., which hits this endpoint. It delegates
// to Daemon.DispatchIntake — a thin pass-through to intakeReg.dispatch. The
// body is a full intakeAction JSON (intent + sub-struct), constructed by the
// CLI from the agent's flags.
func (h *Handlers) intakeCreate(w http.ResponseWriter, r *http.Request) {
	if h.Daemon == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("daemon not configured"))
		return
	}
	var body json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid body"))
		return
	}
	result, err := h.Daemon.DispatchIntake(r.Context(), body)
	if err != nil {
		writeJSON(w, result, err)
		return
	}
	writeJSON(w, result, nil)
}

func (h *Handlers) getIntakeResult(w http.ResponseWriter, r *http.Request) {
	status, summary, err := h.Run.Status(r.Context(), r.PathValue("runId"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("run not found"))
		return
	}
	writeJSON(w, map[string]string{"status": status, "result_summary": summary}, nil)
}

func (h *Handlers) getDomain(w http.ResponseWriter, r *http.Request) {
	out, err := h.Domain.Get(r.Context(), r.PathValue("id"))
	if err == nil && scopedRequest(r) {
		redactDomainSecrets(out)
	}
	writeJSON(w, out, err)
}
func (h *Handlers) deleteDomain(w http.ResponseWriter, r *http.Request) {
	if err := h.Domain.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// updateDomain edits a domain's mutable configuration (issue handler etc.).
func (h *Handlers) updateDomain(w http.ResponseWriter, r *http.Request) {
	var d service.Domain
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// 决策 6-24 延伸：创建门槛不能被编辑绕过——git 配置（URL/分支/token）
	// 有变化时用同一个探针验证新值；没动 git 配置则跳过（仓库已失效时
	// 仍允许改 issue 处理方这类无关字段）。
	if h.Daemon != nil {
		if old, err := h.Domain.Get(r.Context(), r.PathValue("id")); err == nil {
			gitChanged := old.GitURL != d.GitURL ||
				old.DefaultBranch != d.DefaultBranch ||
				old.GitCredentials != d.GitCredentials
			if gitChanged {
				if _, ok := h.testGitAndRespond(w, r, d.GitURL, d.GitCredentials, &d.DefaultBranch); !ok {
					return
				}
			}
		}
	}
	out, err := h.Domain.Update(r.Context(), r.PathValue("id"), d)
	writeJSON(w, out, err)
}

// ── domain webhook (repository-level secret + host hook registration) ──

const (
	webhookNoRepoError   = "没有配置跟踪仓库（issue_repo）"
	webhookNoTokenError  = "domain 没有配置平台令牌（git_credentials），无法查询宿主 webhook"
	webhookGitCodeError  = "GitCode 暂不支持自动管理 webhook，请在其仓库设置里手动添加"
	webhookNoSecretError = "没有可用的 webhook secret，请先在设置页或仓库配置里填写"
)

// domainWebhookHooks is the host-side registration block: supported=false for
// providers without a hook API (GitCode), ok=false + error for a failed read.
type domainWebhookHooks struct {
	Supported bool            `json:"supported"`
	OK        bool            `json:"ok"`
	Error     string          `json:"error"`
	Items     []issue.Webhook `json:"items"`
}

// domainWebhookDelivery mirrors one webhook_delivery row (the panel's
// ground-truth "did the host actually deliver?" list).
type domainWebhookDelivery struct {
	Event      string `json:"event"`
	Action     string `json:"action"`
	Repo       string `json:"repo"`
	OK         bool   `json:"ok"`
	Error      string `json:"error"`
	ReceivedAt string `json:"received_at"`
}

type domainWebhookResponse struct {
	ProjectID      string                  `json:"project_id"`
	Provider       string                  `json:"provider"`
	Repo           string                  `json:"repo"`
	Path           string                  `json:"path"`
	SecretSource   string                  `json:"secret_source"`
	SecretSet      bool                    `json:"secret_set"`
	EventsRequired []string                `json:"events_required"`
	Hooks          domainWebhookHooks      `json:"hooks"`
	Deliveries     []domainWebhookDelivery `json:"deliveries"`
}

// domainWebhookProvider defaults the provider to github: reading a domain
// only needs the endpoint path, and github is the platform default.
func domainWebhookProvider(d *service.Domain) string {
	if d.IssueProvider != "" {
		return d.IssueProvider
	}
	return "github"
}

// domainHookManager returns the host-hook manager for the domain, if its
// provider implements the optional capability (only GitHub does today).
func domainHookManager(d *service.Domain) (issue.HookManager, bool) {
	if domainWebhookProvider(d) != "github" || d.GitCredentials == "" {
		return nil, false
	}
	p, err := issue.NewProvider("github", d.GitCredentials)
	if err != nil {
		return nil, false
	}
	hm, ok := p.(issue.HookManager)
	return hm, ok
}

// effectiveWebhookSecret is the precedence used by the delivery verifier:
// the repo's own webhook_secret, else the platform-wide setting.
func (h *Handlers) effectiveWebhookSecret(ctx context.Context, d *service.Domain) (secret, source string) {
	if d.WebhookSecret != "" {
		return d.WebhookSecret, "repo"
	}
	if h.Settings != nil {
		if v, err := h.Settings.Get(ctx, webhookSecretKey); err == nil && v != "" {
			return v, "platform"
		}
	}
	return "", ""
}

func (h *Handlers) getDomainWebhook(w http.ResponseWriter, r *http.Request) {
	d, err := h.Domain.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	provider := domainWebhookProvider(d)
	secret, source := h.effectiveWebhookSecret(r.Context(), d)
	out := domainWebhookResponse{
		ProjectID:      d.ID,
		Provider:       provider,
		Repo:           d.IssueRepo,
		Path:           "/webhooks/" + provider,
		SecretSource:   source,
		SecretSet:      secret != "",
		EventsRequired: []string{"issues", "pull_request"},
		Hooks:          domainWebhookHooks{Items: []issue.Webhook{}},
		Deliveries:     []domainWebhookDelivery{},
	}
	if d.IssueRepo == "" {
		// No repo = nothing to manage; still a well-formed panel state rather
		// than an error (the frontend just shows the hint).
		out.Hooks.Supported = true
		out.Hooks.Error = webhookNoRepoError
		writeJSON(w, out, nil)
		return
	}
	// Delivery log first — it is useful even when the host API is unavailable.
	if rows, err := h.Domain.ListWebhookDeliveries(r.Context(), d.ID, 20); err == nil {
		for _, row := range rows {
			out.Deliveries = append(out.Deliveries, domainWebhookDelivery{
				Event: row.Event, Action: row.Action, Repo: row.Repo,
				OK: row.OK, Error: row.Error, ReceivedAt: row.ReceivedAt,
			})
		}
	}
	switch {
	case provider == "gitcode":
		out.Hooks.Supported = false
		out.Hooks.Error = webhookGitCodeError
	case d.GitCredentials == "":
		out.Hooks.Supported = true
		out.Hooks.Error = webhookNoTokenError
	default:
		hm, ok := domainHookManager(d)
		if !ok {
			out.Hooks.Supported = false
			out.Hooks.Error = webhookGitCodeError
			break
		}
		out.Hooks.Supported = true
		hooks, err := hm.ListHooks(r.Context(), d.IssueRepo)
		if err != nil {
			// 403/404 and other host failures surface verbatim (contract §2).
			out.Hooks.Error = err.Error()
			break
		}
		out.Hooks.OK = true
		out.Hooks.Items = hooks
	}
	writeJSON(w, out, nil)
}

// registerDomainWebhook creates or updates the host hook pointing at this
// platform's /webhooks/{provider} endpoint.
func (h *Handlers) registerDomainWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL    string   `json:"url"`
		Secret string   `json:"secret"`
		Events []string `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if body.URL == "" {
		writeErr(w, http.StatusBadRequest, service.NewFieldRequiredError("url"))
		return
	}
	d, err := h.Domain.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if d.IssueRepo == "" {
		writeJSON(w, nil, service.NewValidationError(webhookNoRepoError))
		return
	}
	if domainWebhookProvider(d) != "github" {
		writeJSON(w, nil, service.NewValidationError(webhookGitCodeError))
		return
	}
	if d.GitCredentials == "" {
		writeJSON(w, nil, service.NewValidationError(webhookNoTokenError))
		return
	}
	secret := body.Secret
	if secret == "" {
		secret, _ = h.effectiveWebhookSecret(r.Context(), d)
	}
	if secret == "" {
		writeJSON(w, nil, service.NewValidationError(webhookNoSecretError))
		return
	}
	events := body.Events
	if len(events) == 0 {
		events = []string{"issues", "pull_request"}
	}
	hm, ok := domainHookManager(d)
	if !ok {
		writeJSON(w, nil, service.NewValidationError(webhookGitCodeError))
		return
	}
	hooks, err := hm.ListHooks(r.Context(), d.IssueRepo)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	spec := issue.HookSpec{URL: body.URL, Secret: secret, Events: events}
	var existing *issue.Webhook
	for i := range hooks {
		if hooks[i].URL == body.URL {
			existing = &hooks[i]
			break
		}
	}
	if existing != nil {
		hook, err := hm.UpdateHook(r.Context(), d.IssueRepo, existing.ID, spec)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, struct {
			Created bool          `json:"created"`
			Hook    issue.Webhook `json:"hook"`
		}{false, hook}, nil)
		return
	}
	hook, err := hm.CreateHook(r.Context(), d.IssueRepo, spec)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, struct {
		Created bool          `json:"created"`
		Hook    issue.Webhook `json:"hook"`
	}{true, hook}, nil)
}

// setDomainWebhookSecret writes (or clears, when empty) the repo-level webhook
// secret. This is the explicit escape hatch that PUT /domains/{id} lacks: its
// empty webhook_secret means "keep the stored value", so clearing requires
// this endpoint. Returns the full domain so the caller can re-render.
func (h *Handlers) setDomainWebhookSecret(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body.Secret) > 256 {
		writeJSON(w, nil, service.NewValidationError("webhook secret 过长（最多 256 字符）"))
		return
	}
	out, err := h.Domain.SetWebhookSecret(r.Context(), r.PathValue("id"), body.Secret)
	writeJSON(w, out, err)
}

// patchDomainAssignees rebinds the four routing fields in place (the squad
// page's "tie repo to squad" action). It goes through SetAssignees — NOT
// updateDomain — so a temporarily unreachable repo never blocks the rebind.
func (h *Handlers) patchDomainAssignees(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IssueAssignee     string `json:"issue_assignee"`
		IssueAssigneeType string `json:"issue_assignee_type"`
		PullAssignee      string `json:"pull_assignee"`
		PullAssigneeType  string `json:"pull_assignee_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Domain.SetAssignees(r.Context(), r.PathValue("id"),
		body.IssueAssignee, body.IssueAssigneeType, body.PullAssignee, body.PullAssigneeType)
	writeJSON(w, out, err)
}

// patchDomainAcceptance sets or clears the project-level acceptance mode
// (验收级别): {"level":"hitl"|"hootl"|""}. It goes through
// SetAcceptanceLevel — NOT updateDomain — because PUT's empty
// acceptance_level means "keep the stored value": clearing back to 待定 needs
// this explicit escape hatch. Returns the full domain so the caller can
// re-render.
func (h *Handlers) patchDomainAcceptance(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Level string `json:"level"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out, err := h.Domain.SetAcceptanceLevel(r.Context(), r.PathValue("id"), body.Level)
	writeJSON(w, out, err)
}

// ── gate health (M2) ──

func (h *Handlers) gateStats(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.GateStats(r.Context())
	writeJSON(w, out, err)
}

// ── IM (Feishu connect flow — the Web-driven QR connect) ──

// ── issue comments (M4-B) ──

// createIssueComment posts a comment on the issue/PR behind a goal: the
// goal's source_ref names the repo+number, the domain's git_credentials is
// the platform token — the agent never touches either (the platform executes
// the structured side effect). The ref's kind routes the endpoint: a PR's
// dialogue lives on a dedicated API surface (GitCode: /pulls/:n/comments;
// GitHub: the issues endpoint).
func (h *Handlers) createIssueComment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GoalID string `json:"goal_id"`
		Text   string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, nil, service.NewValidationError("invalid body: "+err.Error()))
		return
	}
	if body.GoalID == "" || strings.TrimSpace(body.Text) == "" {
		writeJSON(w, nil, service.NewValidationError("goal_id and text are required"))
		return
	}
	ref, token, isIssue, err := h.Goal.IssueSource(r.Context(), body.GoalID)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if !isIssue {
		writeJSON(w, nil, service.NewValidationError("goal has no issue source"))
		return
	}
	provider, repo, number, kind, ok := issue.ParseSourceRef(ref)
	if !ok {
		writeJSON(w, nil, service.NewValidationError("goal source is not an issue ref"))
		return
	}
	if token == "" {
		writeJSON(w, nil, service.NewValidationError("domain has no git_credentials (the platform token)"))
		return
	}
	client, err := issue.NewProvider(provider, token)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if kind == issue.RefPull {
		err = client.CreatePullComment(r.Context(), repo, number, body.Text)
	} else {
		err = client.CreateComment(r.Context(), repo, number, body.Text)
	}
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// githubWebhook / gitcodeWebhook are the real-time issue triggers (M4-B):
// the hosting platform pushes `issues` events; the handler verifies the
// provider-specific signature and creates the goal immediately (the poller
// stays as the safety net). Comment events are ignored — the run-start
// comment fetch covers the dialogue.
func (h *Handlers) githubWebhook(w http.ResponseWriter, r *http.Request) {
	h.handleWebhook(w, r, "github", "X-Hub-Signature-256")
}

func (h *Handlers) gitcodeWebhook(w http.ResponseWriter, r *http.Request) {
	h.handleWebhook(w, r, "gitcode", "X-GitCode-Signature-256")
}

func (h *Handlers) handleWebhook(w http.ResponseWriter, r *http.Request, provider, sigHeader string) {
	wh := h.IssueWebhooks[provider]
	if wh == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("webhook %s not configured", provider))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := wh.Handle(r.Context(), body, r.Header.Get(sigHeader), r.Header.Get("X-GitCode-Token")); err != nil {
		writeErr(w, http.StatusUnauthorized, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── platform settings (M3: intake agent + digest time) ──

// platformSettingsKey is the JSON blob under which the platform-wide M3
// settings live (the global inbound parser agent, the daily digest time).
const platformSettingsKey = "platform.m3"

// webhookSecretKey is the standalone key for the platform webhook secret —
// shared across providers (github/gitcode endpoints verify with the same
// secret on a single-user platform). Kept apart from the m3 blob: it is a
// credential, not a toggle.
const webhookSecretKey = "platform.webhook_secret"

type platformSettings struct {
	IntakeAgent string `json:"intake_agent"` // agent id: IM inbound parser ('' = unset)
	DigestTime  string `json:"digest_time"`  // HH:MM local, '' = default 09:00
	// WebhookSecret verifies GitHub's X-Hub-Signature-256 ('' = webhook
	// disabled; polling still covers issue intake).
	WebhookSecret string `json:"webhook_secret"`
	// AllowedOrigins is the CSRF allowlist for state-changing requests that
	// arrive through a reverse proxy (a bare "https://*.workspace…" pattern
	// allows every DevSpace workspace subdomain). Kept on its own key so the
	// middleware can read it without parsing this blob.
	AllowedOrigins string `json:"allowed_origins"`
}

func (h *Handlers) getPlatformSettings(w http.ResponseWriter, r *http.Request) {
	var out platformSettings
	if raw, err := h.Settings.Get(r.Context(), platformSettingsKey); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if v, _ := h.Settings.Get(r.Context(), webhookSecretKey); v != "" {
		out.WebhookSecret = v
	}
	// Single source of truth: the standalone key, never the blob (the blob
	// value is cleared before writing, see putPlatformSettings).
	out.AllowedOrigins, _ = h.Settings.Get(r.Context(), allowedOriginsKey)
	writeJSON(w, out, nil)
}

func (h *Handlers) putPlatformSettings(w http.ResponseWriter, r *http.Request) {
	var body platformSettings
	// Merge-write: preload the existing blob, then overlay the request body.
	// Go's json.Decode leaves absent fields untouched and only overwrites on
	// an explicit "". This stops a partial PUT (e.g. just digest_time) from
	// wiping a configured intake_agent back to "".
	if raw, err := h.Settings.Get(r.Context(), platformSettingsKey); err == nil && raw != "" {
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			logging.Warnf("settings: platform settings blob corrupt, merge-write starts fresh: %v", err)
		}
	}
	if v, _ := h.Settings.Get(r.Context(), webhookSecretKey); v != "" {
		body.WebhookSecret = v
	}
	if v, _ := h.Settings.Get(r.Context(), allowedOriginsKey); v != "" {
		body.AllowedOrigins = v
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, nil, service.NewValidationError("invalid body: "+err.Error()))
		return
	}
	if body.IntakeAgent != "" {
		if _, err := h.Agent.Get(r.Context(), body.IntakeAgent); err != nil {
			writeJSON(w, nil, service.NewValidationError("intake agent does not exist"))
			return
		}
	}
	if body.DigestTime != "" {
		if _, err := time.Parse("15:04", body.DigestTime); err != nil {
			writeJSON(w, nil, service.NewValidationError("digest_time must be HH:MM"))
			return
		}
	}
	origins, err := normalizeAllowedOrigins(body.AllowedOrigins)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	// The webhook secret and the CSRF allowlist live on their own keys; the
	// rest stays in the m3 blob.
	if err := h.Settings.Set(r.Context(), webhookSecretKey, body.WebhookSecret); err != nil {
		writeJSON(w, nil, err)
		return
	}
	if err := h.Settings.Set(r.Context(), allowedOriginsKey, origins); err != nil {
		writeJSON(w, nil, err)
		return
	}
	// Keep the blob free of both standalone keys (a stale copy there would be
	// resurrected by the merge-write on the next partial PUT).
	blob := body
	blob.WebhookSecret = ""
	blob.AllowedOrigins = ""
	raw, _ := json.Marshal(blob)
	if err := h.Settings.Set(r.Context(), platformSettingsKey, string(raw)); err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, body, nil)
}

func (h *Handlers) imStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, h.IM.Status(), nil)
}

func (h *Handlers) imConnect(w http.ResponseWriter, r *http.Request) {
	// The registration runs for up to 10 minutes — it MUST outlive this HTTP
	// request, so it gets its own context, not r.Context() (which is cancelled
	// when the response returns).
	_, qr, err := h.IM.StartRegistration(context.Background())
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"qr": qr, "status": h.IM.Status()["status"]}, nil)
}

func (h *Handlers) imDisconnect(w http.ResponseWriter, r *http.Request) {
	if err := h.IM.Disconnect(r.Context()); err != nil {
		writeJSON(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── helpers ──

// testGitAndRespond runs the config-time git probe (决策 6-24) and writes an
// error response on failure. Returns the resolved branch and true on success,
// "" and false on failure (the error response is already written). When the
// caller's branch field is empty, it is back-filled with the remote's HEAD.
func (h *Handlers) testGitAndRespond(w http.ResponseWriter, r *http.Request, gitURL, gitCredentials string, branch *string) (string, bool) {
	if gitURL == "" || h.Daemon == nil {
		return "", true
	}
	res := h.Daemon.TestDomainGit(r.Context(), gitURL, *branch, gitCredentials)
	if !res.OK {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("git connection test failed: %s", res.Error))
		return "", false
	}
	if !res.BranchExists {
		if len(res.Refs) == 0 {
			writeErr(w, http.StatusBadRequest, errors.New("repository is empty (no branches) — cannot be used as a project repo"))
		} else {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("branch %q does not exist on the repository (remote branches: %s)", res.ResolvedBranch, strings.Join(res.Refs, ", ")))
		}
		return "", false
	}
	if *branch == "" {
		*branch = res.ResolvedBranch
	}
	return res.ResolvedBranch, true
}

// writeJSON writes v as JSON, or an error response if err is non-nil. err is
// mapped: ErrNotFound→404, ErrValidation→400, ErrForbidden→403, ErrConflict→409,
// else 500.
func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, service.ErrNotFound) {
			code = http.StatusNotFound
		} else if errors.Is(err, service.ErrValidation) {
			code = http.StatusBadRequest
		} else if errors.Is(err, service.ErrForbidden) {
			code = http.StatusForbidden
		} else if errors.Is(err, service.ErrConflict) {
			code = http.StatusConflict
		}
		writeErr(w, code, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body := map[string]any{"error": err.Error()}
	// Surface a machine-readable code so the frontend can branch on error
	// type instead of string-matching. CodedError (validationError) carries
	// its own; bare ErrNotFound has no Code() method so we map it to
	// CodeNotFound here — one place, no service-layer churn. A plain
	// validation error (NewValidationError, no code) gets CodeValidation so
	// the frontend always sees a code on 4xx validation responses.
	var ce service.CodedError
	if errors.As(err, &ce) && ce.Code() != "" {
		body["code"] = ce.Code()
	} else if errors.Is(err, service.ErrNotFound) {
		body["code"] = service.CodeNotFound
	} else if errors.Is(err, service.ErrValidation) {
		body["code"] = service.CodeValidation
	} else if errors.Is(err, service.ErrConflict) {
		body["code"] = service.CodeValidation
	}
	// Surface structured detail parameters so the frontend can interpolate
	// them into the localized message template from the remote term.json
	// (e.g. {"name":"xxx","count":3} -> "project xxx has 3 goals...").
	var de service.DetailedError
	if errors.As(err, &de) && de.Detail() != nil {
		body["detail"] = de.Detail()
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (h *Handlers) listSubGoals(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.ListSubGoals(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listGoalChanges returns the goal's changes with their revision history —
// the Web change panel (the owner's integration view, v2 决策 6-3).
func (h *Handlers) listGoalChanges(w http.ResponseWriter, r *http.Request) {
	out, err := h.Goal.ListChangeDetails(r.Context(), r.PathValue("id"))
	writeJSON(w, out, err)
}

// listSubGoalVerifications returns a sub-goal's verification rounds — the
// Web sub-goal panel's audit trail (v2 决策 6-5).
func (h *Handlers) listSubGoalVerifications(w http.ResponseWriter, r *http.Request) {
	goalID := r.PathValue("id")
	subGoalID := r.PathValue("subGoalId")
	sg, err := h.Goal.GetSubGoal(r.Context(), subGoalID)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if sg.GoalID != goalID {
		writeJSON(w, nil, service.ErrNotFound)
		return
	}
	out, err := h.Goal.ListVerificationResults(r.Context(), subGoalID)
	writeJSON(w, out, err)
}

func (h *Handlers) createSubGoal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title       string   `json:"title"`
		Description string   `json:"description"`
		AssigneeID  string   `json:"assignee_id"`
		VerifierID  string   `json:"verifier_id"`
		DependsOn   []string `json:"depends_on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// HTTP = the human's surface (决策 6-1: human can split work).
	out, err := h.Goal.CreateSubGoal(r.Context(), r.PathValue("id"), body.Title, body.Description, body.AssigneeID, body.VerifierID, body.DependsOn, "human", "")
	writeJSON(w, out, err)
}
