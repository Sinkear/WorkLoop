// Package link is the JSON-RPC 2.0 link between workloop (the remote
// CLI/sidecar) and workloop-daemon (the control plane). One WebSocket
// text frame per message; EITHER side may send requests and
// notifications — the CLI registers and uploads, the daemon dispatches
// runs and pushes config (Phase 2+).
//
// Wire shapes follow the existing ACP client conventions (jsonrpc/id/
// method/params, notifications without id, string request ids).
package link

import (
	"encoding/json"

	"github.com/Sinkear/workloop/internal/acp"
)

// Methods. Two surfaces share the JSON-RPC wire:
//
//   - the MACHINE link (/connect, persistent): registration, heartbeat,
//     probe reports, run dispatch, event upload (Phase 2);
//   - the AGENT rpc (/rpc, one-shot per CLI command): the agent's
//     collaboration commands, carrying the per-run token.
const (
	MethodMachineRegister    = "machine.register"
	MethodMachineHeartbeat   = "machine.heartbeat"
	MethodMachineProbeUpdate = "machine.probe_update"
	MethodMachineOffline     = "machine.offline" // notification: CLI graceful shutdown — mark machine offline now, skip the 90s stale sweep

	// machine → daemon (Phase 2, PULL model — multica-style): the machine
	// POLLS for work; the daemon never pushes to the machine's link. The
	// push direction (run.dispatch) kept dying in one-way link stalls
	// (live: three instant write timeouts, goals failed) — the
	// machine→daemon direction has never failed.
	MethodRunPoll = "run.poll" // request — response carries the next dispatch + cancels

	// chat (ACP relay, Phase 6): the daemon exposes GET /agents/{id}/chat
	// (WebSocket upgrade) to web ACP clients; the channel is a pure
	// TRANSPORT relay — ACP frames pass through unparsed, the session
	// lifecycle (new/list/load/prompt/events/permission) is the protocol's
	// own business.
	MethodChatOpen   = "chat.open"   // daemon → machine (request): spawn the agent CLI + ACP connection
	MethodChatFrame  = "chat.frame"  // daemon → machine (request): one ACP frame to the CLI's stdin
	MethodChatClose  = "chat.close"  // daemon → machine (notification): kill the chat process
	MethodChatClosed = "chat.closed" // machine → daemon (notification): the CLI exited

	// machine → daemon (Phase 2)
	MethodRunClaimed    = "run.claimed"     // request, ack
	MethodRunEventBatch = "run.event_batch" // notification (batched stream events)
	MethodRunFinished   = "run.finished"    // request, ack (daemon runs Finish+reconcile)

	// agent → daemon (/rpc, one-shot; every method carries the per-run
	// token in params)
	MethodGoalComment           = "goal.comment"
	MethodGoalComments          = "goal.comments"
	MethodGoalList              = "goal.list"
	MethodGoalAssign            = "goal.assign"    // agent handoff — actor resolved from the run token (the HTTP surface carries no agent identity)
	MethodGoalAuthorize         = "goal.authorize" // agent parks the goal at a human-authorization gate — approve = continue (F1)
	MethodAgentList             = "agent.list"
	MethodSquadList             = "squad.list"
	MethodSubGoalList           = "subgoal.list"
	MethodSubGoalCreate         = "subgoal.create"
	MethodSubGoalCancel         = "subgoal.cancel"
	MethodSubGoalRetry          = "subgoal.retry"
	MethodSubGoalVerify         = "subgoal.verify"
	MethodSubGoalGet            = "subgoal.get"
	MethodSubGoalVerifications  = "subgoal.verifications"
	MethodChangeList            = "change.list"
	MethodEnvChangeRecord       = "env_change.record"
	MethodEnvChangeList         = "env_change.list"
	MethodChangeIntegrateBegin  = "change.integrate_begin"
	MethodChangeIntegrateFinish = "change.integrate_finish"
	MethodGoalWait              = "goal.wait"
	MethodGoalStats             = "goal.stats"

	// daemon → machine (Phase 4)
	MethodConfigPush = "config.push" // request, ack

	// daemon → machine: force a fresh model detection for one CLI,
	// bypassing the machine's in-memory models cache (the runtimes page's
	// manual refresh). The machine re-runs the same probe used at
	// registration and returns the authoritative list; an empty list means
	// the CLI genuinely advertised none, and the daemon overwrites the
	// persisted list rather than keeping stale ids.
	MethodModelsRefresh = "machine.models_refresh" // request, ack
)

// Error codes — the standard JSON-RPC set plus link-specific codes.
const (
	CodeParseError    = -32700
	CodeInvalidReq    = -32600
	CodeMethodNotFnd  = -32601
	CodeInvalidParams = -32602
	CodeInternal      = -32603
	// CodeAuthDenied: the register was rejected (bad/missing token).
	CodeAuthDenied = -32001
	// CodeForbidden: the caller is authenticated as the WRONG party — a
	// machine reporting on a run that was dispatched to a different machine.
	CodeForbidden = -32002
)

// RPCError is the JSON-RPC error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return e.Message }

// ModelInfo is one model a CLI advertises (probe-time detection): the
// stable identifier used to select it (agent.model), plus optional
// human-facing name/description. Shared by the probe report, the runtime
// row's persisted models JSON, and the /runtimes/{id}/models response.
type ModelInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// ProbeCLI is one agent CLI found on the machine during probing. The
// daemon turns these into runtime rows (Phase 2); until then they are
// displayed in the machines list.
type ProbeCLI struct {
	Name      string   `json:"name"`                 // claude | opencode | openagent
	Version   string   `json:"version"`              // from the probe command
	ACPSpawn  []string `json:"acp_spawn"`            // how to start it as an ACP stdio server
	SkillsDir string   `json:"skills_dir,omitempty"` // where its GLOBAL skills live (~/.claude/skills)
	// ProjectSkillsDir is the relative directory inside a run workdir where
	// this CLI loads PROJECT-level skills (.claude/skills, .opencode/skill,
	// .agents/skills) — the executor stages the agent's skills there, and
	// the commit excludes every probed dir. '' = the executor's fallback.
	ProjectSkillsDir string   `json:"project_skills_dir,omitempty"`
	ProfileFiles     []string `json:"profile_files,omitempty"` // CLAUDE.md / AGENTS.md / SOUL.md …
	// Models is the CLI's detected model list (best effort: models_cmd
	// output, else ACP session/new introspection). Empty = detection was
	// unavailable; the daemon keeps the previously persisted list.
	Models []ModelInfo `json:"models,omitempty"`
}

// RegisterParams is the machine.register request payload.
type RegisterParams struct {
	MachineID string     `json:"machine_id"`
	Name      string     `json:"name"`
	Hostname  string     `json:"hostname"`
	Version   string     `json:"version"`
	CLIs      []ProbeCLI `json:"clis"`
}

// RegisterResult is the machine.register response payload.
type RegisterResult struct {
	OK bool `json:"ok"`
	// ServerVersion is the daemon's own version — the CLI warns on a
	// mismatch (protocol drift between an old binary and a new daemon).
	ServerVersion string `json:"server_version,omitempty"`
}

// HeartbeatParams is the machine.heartbeat notification payload.
type HeartbeatParams struct {
	MachineID string `json:"machine_id"`
}

// ProbeUpdateParams is the machine.probe_update request payload (the CLI
// re-probed its environment and reports a fresh CLI list).
type ProbeUpdateParams struct {
	MachineID string     `json:"machine_id"`
	CLIs      []ProbeCLI `json:"clis"`
}

// ── /rpc (agent collaboration, per-run token) ──

// RPCToken identifies the caller: the per-run credential issued at claim.
// Every /rpc method's params embed it; the daemon resolves it to the run's
// (goal, agent, role) identity and NEVER trusts self-reported ids.
type RPCToken struct {
	Token string `json:"token"`
}

// GoalCommentParams posts a comment on the run's goal as the run's agent.
type GoalCommentParams struct {
	RPCToken
	Text     string `json:"text"`
	ParentID string `json:"parent_id,omitempty"`
	// AskHuman (决策 7-3): true = this comment is a question to the goal
	// creator. The platform notifies them (Feishu card) and their reply
	// wakes this owner run (not a consult). See Collaboration.v2.md §7.2.
	AskHuman bool `json:"ask_human,omitempty"`
}

// GoalCommentsParams pulls the run's goal comment feed (the shared
// context) — After = incremental reads from the last seen id.
type GoalCommentsParams struct {
	RPCToken
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// GoalAssignParams hands the run's goal off to another agent. The actor is
// resolved from the run token — the HTTP /goals/{id}/assign surface carries
// no agent identity, so an agent's `goal assign` via HTTP lost its actor and
// the service-layer owner check was skipped (any agent could grab any goal).
type GoalAssignParams struct {
	RPCToken
	AssigneeType string `json:"assignee_type"` // "agent" | "squad" | "human"
	AssigneeID   string `json:"assignee_id,omitempty"`
	HandoffNote  string `json:"handoff_note,omitempty"`
}

// GoalAuthorizeParams parks the goal at a mid-pipeline human-authorization
// gate (F1/F3): the owner agent states WHAT the human is authorizing and
// what happens next, the platform parks the goal when the run ends, and the
// approval means "continue" — not the acceptance approve (which merges and
// closes).
type GoalAuthorizeParams struct {
	RPCToken
	Statement string `json:"statement"`
}

// GoalListParams lists goals (the agent resolves ids for mentions).
type GoalListParams struct {
	RPCToken
	Limit  int    `json:"limit,omitempty"`
	Status string `json:"status,omitempty"`
}

// SubGoalCreateParams splits work off the run's goal.
type SubGoalCreateParams struct {
	RPCToken
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	AssigneeID  string   `json:"assignee_id"`
	VerifierID  string   `json:"verifier_id,omitempty"`
	DependsOn   []string `json:"depends_on"` // workflow edges: only start after ALL of these verified
}

// SubGoalVerifyParams issues the verifier's verdict.
type SubGoalVerifyParams struct {
	RPCToken
	SubGoalID string `json:"sub_goal_id"`
	Verdict   string `json:"verdict"` // passed|rejected
	Summary   string `json:"summary,omitempty"`
	Evidence  string `json:"evidence,omitempty"`
}

// SubGoalCancelParams cancels a sub-goal.
type SubGoalCancelParams struct {
	RPCToken
	SubGoalID string `json:"sub_goal_id"`
}

// SubGoalRetryParams re-arms a terminal-failed sub-goal.
type SubGoalRetryParams struct {
	RPCToken
	SubGoalID string `json:"sub_goal_id"`
}

// SubGoalGetParams loads one sub-goal (resume-index expansion).
type SubGoalGetParams struct {
	RPCToken
	SubGoalID string `json:"sub_goal_id"`
}

// SubGoalVerificationsParams lists a sub-goal's verification rounds.
type SubGoalVerificationsParams struct {
	RPCToken
	SubGoalID string `json:"sub_goal_id"`
}

// ChangeIntegrateBeginParams starts an integration: the daemon validates
// and marks the change integrating, returning the head ref — the CLI then
// merges it LOCALLY (its cwd is the worktree) and reports back.
type ChangeIntegrateBeginParams struct {
	RPCToken
	ChangeID string `json:"change_id"`
}

// ChangeIntegrateResult is the begin/finish response.
type ChangeIntegrateResult struct {
	OK      bool   `json:"ok"`
	Status  string `json:"status"` // ready|integrating|integrated|conflict
	HeadRef string `json:"head_ref,omitempty"`
	Note    string `json:"note,omitempty"`
	Output  string `json:"output,omitempty"` // the merge's stderr on conflict
}

// ChangeIntegrateFinishParams reports the local merge outcome.
type ChangeIntegrateFinishParams struct {
	RPCToken
	ChangeID string `json:"change_id"`
	OK       bool   `json:"ok"`
	Output   string `json:"output,omitempty"`
}

// EnvChangeRecordParams appends one row to the scratch 环境变更 ledger. The
// goal/run/operator identity are resolved server-side from the run token;
// only the mutation's own fields travel in the request.
type EnvChangeRecordParams struct {
	RPCToken
	EnvID          string `json:"env_id"`
	NodeKey        string `json:"node_key,omitempty"`
	BeforeVersion  string `json:"before_version,omitempty"`
	AfterVersion   string `json:"after_version,omitempty"`
	SnapshotRef    string `json:"snapshot_ref,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	Status         string `json:"status"`
	Operator       string `json:"operator,omitempty"` // '' = the run's agent id
	StartedAt      string `json:"started_at,omitempty"`
	FinishedAt     string `json:"finished_at,omitempty"`
	Error          string `json:"error,omitempty"`
}

// EnvChangeListParams lists the run's goal environment-mutation history.
type EnvChangeListParams struct {
	RPCToken
}

// GoalWaitParams blocks the CLI until the goal's sub-goals settle
// (the owner's wait tool — returns current children states).
type GoalWaitParams struct {
	RPCToken
}

// ── run dispatch (machine link, Phase 2) ──

// RunDispatchParams is the daemon → machine dispatch: EVERYTHING the
// executor needs, a readonly snapshot assembled at dispatch time. The
// machine spawns the runtime (ACPSpawn), opens its local workdir, runs
// the prompt, and uploads events/finish — it never queries the platform.
// RunMaterials is a scratch project's pinned materials source (transport
// shape). Ref is a tag/commit (a branch is allowed but only resolved when the
// goal workspace is first materialized). Path is the subdirectory to
// materialize (” = the whole repo).
type RunMaterials struct {
	GitURL string `json:"git_url"`
	Ref    string `json:"ref,omitempty"`
	Path   string `json:"path,omitempty"`
}

// RunArtifactSpec is one declared node output (a blueprint task's artifact
// contract), shipped with the dispatch so the executor can validate + collect.
type RunArtifactSpec struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	Required  bool   `json:"required,omitempty"`
}

// RunArtifact is one collected output uploaded with run.finished. Content is
// text (encoding "" / "utf8") or base64 ("base64"); Size/SHA256 are computed
// by the machine so the daemon freezes it without re-reading the workspace.
type RunArtifact struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	Required  bool   `json:"required,omitempty"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Encoding  string `json:"encoding,omitempty"`
	Content   string `json:"content"`
}

type RunDispatchParams struct {
	RunID     string `json:"run_id"`
	GoalID    string `json:"goal_id"`
	AgentID   string `json:"agent_id"`
	Role      string `json:"role"` // owner|subgoal|consult|review|verify
	SubGoalID string `json:"sub_goal_id,omitempty"`
	Attempt   int    `json:"attempt"`
	Token     string `json:"token"`  // per-run credential → WORKLOOP_TOKEN env
	Prompt    string `json:"prompt"` // fixed block + wake line, fully assembled

	// Processor runs (goal-less, platform-internal): the machine works in
	// its proc dir and uploads the artifact files with run.finished.
	Proc          bool     `json:"proc,omitempty"`
	ArtifactFiles []string `json:"artifact_files,omitempty"`

	// Worktree spec: scratch domains derive the local directory layout;
	// git (repo) domains carry the clone config — the machine clones the
	// bare repo, checks out the goal branch, commits, and pushes the
	// branch to the remote as workloop/<branch> (中转, Phase 3).
	Scratch        bool   `json:"scratch"`
	DomainName     string `json:"domain_name,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	GitURL         string `json:"git_url,omitempty"`
	GitCredentials string `json:"git_credentials,omitempty"`
	DefaultBranch  string `json:"default_branch,omitempty"`
	GitIdentity    string `json:"git_identity,omitempty"` // "name <email>" for commits
	// Materials is a scratch project's pinned input source. The executor
	// materializes it read-only at <workdir>/materials; it is NEVER pushed.
	// nil = no materials.
	Materials *RunMaterials `json:"materials,omitempty"`
	// ProjectAssetsVersion is the scratch project's current RECORDED asset
	// version (DB max), shipped so the goal pins recorded inputs even if
	// assets/current lagged a crash.
	ProjectAssetsVersion int `json:"project_assets_version,omitempty"`
	// ProjectAssetsPinned distinguishes a real 0 from "old daemon did not send
	// the field": a new CLI must not pin v0 when it cannot know the recorded max.
	ProjectAssetsPinned bool `json:"project_assets_pinned,omitempty"`
	// ExpectedArtifacts is the compiled node's output contract. Empty = the
	// run has no declared artifacts (owner runs, plain tasks, other roles).
	ExpectedArtifacts []RunArtifactSpec `json:"expected_artifacts,omitempty"`

	// Runtime spawn config (from the machine-owned runtime row).
	ACPSpawn []string `json:"acp_spawn"` // argv of the ACP stdio server
	// Model: the model id the executor selects on the ACP session — usually
	// agent.model, or the runtime catalog's provider-qualified id when the
	// configured value was a bare name with a unique qualified sibling. The
	// executor applies it (config option when the agent advertises one,
	// session/set_model otherwise). '' = no selection: the agent CLI's
	// default model.
	Model string `json:"model,omitempty"`
	// ProjectSkillsDir: the run's CLI's project-level skills directory
	// (from the machine's probe report) — the executor stages the agent's
	// skills there. '' = not probed; the executor falls back to its own
	// CLI mapping.
	ProjectSkillsDir string `json:"project_skills_dir,omitempty"`
	// RunProfile: the run's full CONTEXT layer — platform background, the
	// goal (title + description), the team (squad roster + playbook
	// + leader protocol), the agent's role contract, and the tool surface.
	// Persona material: the executor merges it into the workdir's
	// AGENTS.md at spawn. The Prompt is the TASK and nothing else.
	RunProfile string `json:"run_profile,omitempty"`
	// PersonaPrefix is the platform-owned identity prepended before the
	// agent's DB persona (pushed by config.push) and RunProfile. The daemon
	// sets it for stewards so every run — chat, digest, intake — carries the
	// current platform persona even though the DB system_prompt is empty.
	PersonaPrefix string `json:"persona_prefix,omitempty"`
	// PriorSessionID/PriorWorkDir: the (session, workdir) a previous
	// WRITABLE run of the same goal (or sub-goal) recorded — the
	// multica-style resume pointer. The executor resumes the session only
	// when its computed workdir matches PriorWorkDir (agent CLI sessions
	// are keyed by cwd — a mismatched pointer can never resolve); a
	// mismatch drops the resume and says so in the prompt.
	PriorSessionID string            `json:"prior_session_id,omitempty"`
	PriorWorkDir   string            `json:"prior_workdir,omitempty"`
	Env            map[string]string `json:"env,omitempty"` // runtime env + agent env (merged daemon-side)
	// McpServers are the agent's configured EXTRA MCP servers — the
	// agent's own tools (browser, database, an external ACP agent via an
	// MCP bridge, ...). The daemon loads them from agent.mcp_servers and
	// dispatches them here so the machine's executor can advertise them
	// at ACP session/new. Empty = no extra servers (the runtime sees
	// mcpServers: []).
	McpServers []acp.McpServer `json:"mcp_servers,omitempty"`
}

// RunCancelParams is the run.cancel notification (daemon → machine): stop
// the in-flight execution of a run. Delivered in the poll response (the
// PULL model has no daemon→machine push).
type RunCancelParams struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason"`
}

// RunPollParams is the run.poll request (machine → daemon): the machine's
// work poll — the daemon answers with the next dispatch (if any) plus the
// cancels queued for it. The machine calls this on a tick; there is no
// daemon→machine push anymore. The daemon identifies the machine by its
// CONNECTION's registered id, not by anything in this message — the body
// is empty by design.
// ChatOpenParams is the chat.open request (daemon → machine): spawn the
// agent's CLI for a chat session and open its ACP connection. The cwd is
// the agent's STABLE chat directory (~/.workloop/chat/<agentID>/) — the
// CLI keys its session store by cwd, so session/list + session/load work
// across connections.
type ChatOpenParams struct {
	// ChatID is generated by the daemon BEFORE the call. The machine uses it
	// verbatim, so an open timeout can send chat.close for a process the
	// daemon has not otherwise learned about yet (the machine may still be
	// spawning). Empty is accepted for older daemons; the machine then mints
	// its own id, but that legacy path cannot be timed out safely.
	ChatID  string `json:"chat_id,omitempty"`
	AgentID string `json:"agent_id"`
	// ConversationID anchors the server-side turn log (chat_turn). The web
	// chat workbench sends its conversation id in the socket query; the
	// daemon copies it here so the machine-side relay and the turn recorder
	// share one identity. Empty = no conversation anchor: turns are not
	// recorded and continuity injection is skipped (legacy clients keep the
	// pure pass-through behavior).
	ConversationID string            `json:"conversation_id,omitempty"`
	ACPSpawn       []string          `json:"acp_spawn"` // how to start the CLI (acp_spawn)
	Env            map[string]string `json:"env"`
	Cwd            string            `json:"cwd"`
	SkillsDir      string            `json:"skills_dir,omitempty"` // project skills dir inside cwd ('' = the machine's CLI fallback)
	// ChatBrief is the chat-surface platform brief appended to the chat cwd's
	// AGENTS.md alongside the agent's persona. The chat path has no prompt
	// builder (the daemon is an ACP relay, not a prompt assembler like the run
	// path's buildRunProfile), so the brief rides the AGENTS.md file the
	// runtime loads natively. Empty = no brief (persona only).
	ChatBrief string `json:"chat_brief,omitempty"`
	// PersonaPrefix is prepended to the agent's DB persona before the chat
	// brief. The daemon uses it for platform-owned steward identity + the
	// deployment preset, so those survive upgrades without rewriting the DB.
	PersonaPrefix string `json:"persona_prefix,omitempty"`
	// APIToken is a scoped credential for remote chat CLI calls. It is signed
	// from the daemon's worker token and restricted to the CLI's platform
	// routes; empty on a loopback/no-auth deployment.
	APIToken string `json:"api_token,omitempty"`
	// McpServers are the agent's configured EXTRA MCP servers — the SAME
	// source as the run path's RunDispatchParams.McpServers (agent.mcp_servers
	// JSON, read by daemon.extraMcpServers). The run path injects them at ACP
	// session/new via RunDispatchParams; the chat path has no run dispatch, so
	// the machine injects them by rewriting the session/new frame the web
	// client sends (handleChatFrame, symmetric with the daemon's cwd injection
	// in normalizeChatFrame). Empty = no extra servers.
	McpServers []acp.McpServer `json:"mcp_servers,omitempty"`
}

// ChatOpenResult is the chat.open response: the chat id the frames ride,
// plus the RESOLVED absolute chat directory — the daemon injects it into
// session/new (and replaces '~'-poisoned cwd values on session/load): the
// web never invents machine-local paths.
type ChatOpenResult struct {
	ChatID string `json:"chat_id"`
	Cwd    string `json:"cwd"`
}

// ChatFrameParams is one ACP frame in either direction (daemon → machine
// request: write to the CLI's stdin; machine → daemon notification: a
// frame the CLI wrote to stdout). Frame is the raw JSON-RPC message.
//
// Seq orders the machine→daemon direction: the daemon's /connect readLoop
// dispatches every frame on its own goroutine, so a reply flood arrives at
// the web socket SCRAMBLED (live: the agent's answer read like shuffled
// words). The machine stamps each stdout line with a per-chat monotonic
// counter; the daemon's writer pump re-orders by it.
type ChatFrameParams struct {
	ChatID string          `json:"chat_id"`
	Seq    int64           `json:"seq,omitempty"` // machine→daemon only; 0 = unordered (legacy CLI)
	Frame  json.RawMessage `json:"frame"`
}

// ChatCloseParams is the chat.close notification: kill the chat process.
type ChatCloseParams struct {
	ChatID string `json:"chat_id"`
}

// ChatClosedParams is the chat.closed notification: the CLI exited (its
// frames stop; the daemon closes the web socket).
type ChatClosedParams struct {
	ChatID string `json:"chat_id"`
	Reason string `json:"reason,omitempty"`
}

type RunPollParams struct{}

// RunPollResult is the run.poll response: at most one dispatch (the
// daemon re-serves it until run.claimed acknowledges delivery — the
// executor dedupes on an in-flight run id) plus any queued cancels.
type RunPollResult struct {
	Run     *RunDispatchParams `json:"run,omitempty"`
	Cancels []RunCancelParams  `json:"cancels,omitempty"`
}

// RunClaimedParams is the run.claimed ack (machine → daemon): the machine
// started executing the dispatched run.
//
// SessionID/WorkDir were added for issue #42: the exec opens the ACP session
// BEFORE acking, so reporting it on the claim lets the daemon persist the
// resume pointer while the run is still live. Previously the pointer only
// landed at run.finished — a run killed mid-execution left no session id, so
// the next attempt could not resume and the UI could not tell a live run from
// a stuck one. Both fields are optional for old executors (empty = not
// reported; the daemon keeps the finished-report fallback).
type RunClaimedParams struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id,omitempty"`
	WorkDir   string `json:"workdir,omitempty"`
}

// RunEvent is one uploaded execution event. Kind mirrors the proto.Event
// types the daemon already persists; Seq is per-run monotonic — the daemon
// detects gaps and refills from the machine's transcript.
//
// CallID carries the ACP tool-call id for tool_use/tool_result events — the
// daemon aggregates the multiple updates ACP emits per tool call (start,
// input accumulation, completion) into ONE chat_message row keyed by it.
// Empty for non-tool events.
type RunEvent struct {
	Seq    int64  `json:"seq"`
	Kind   string `json:"kind"` // message|thought|tool_use|tool_result|usage|tokens
	Text   string `json:"text,omitempty"`
	Tool   string `json:"tool,omitempty"`
	CallID string `json:"call_id,omitempty"`
	Input  string `json:"input,omitempty"`
	Output string `json:"output,omitempty"`
	// Usage snapshot (kind="usage"): cumulative context fill + spend.
	ContextUsed int     `json:"context_used,omitempty"`
	ContextSize int     `json:"context_size,omitempty"`
	CostUSD     float64 `json:"cost_usd,omitempty"`
	Currency    string  `json:"currency,omitempty"`
	// End-turn token accounting (kind="tokens"): the completed prompt's
	// model-call totals. Absent means the agent did not report tokens.
	TokensIn      int `json:"tokens_in,omitempty"`
	TokensOut     int `json:"tokens_out,omitempty"`
	TokensThought int `json:"tokens_thought,omitempty"`
	TokensCached  int `json:"tokens_cached,omitempty"`
	TokensTotal   int `json:"tokens_total,omitempty"`
}

// RunEventBatchParams is the run.event_batch notification (machine →
// daemon): stream events, batched ~100ms, seq-contiguous.
type RunEventBatchParams struct {
	RunID    string     `json:"run_id"`
	SeqStart int64      `json:"seq_start"`
	Events   []RunEvent `json:"events"`
}

// ── config push (machine link, Phase 4) ──

// SkillFile is one file of a skill package.
// SkillPush is one skill package to install on the machine. The ORIGINAL
// zip archive rides the wire (JSON base64) — skills carry scripts and
// binary assets, not just SKILL.md text; the machine extracts it with the
// same safe extractor the platform used (zipx, both ends).
type SkillPush struct {
	Name    string `json:"name"`
	Archive []byte `json:"archive"` // the skill's ORIGINAL zip (JSON base64)
}

// ConfigPushParams — the daemon pushes an agent's selected skills to its
// machine (config.push). The machine installs them under
// <skills_dir>/workloop-<name>/ — namespaced, never touching the user's
// own skills. Idempotent overwrite: register-time full sync replays
// offline edits safely.
type ConfigPushParams struct {
	AgentID string `json:"agent_id"`
	// SystemPrompt rides as AGENTS.md — the agent-level persona goes through
	// the FILE channel (the runtime's profile resolver loads it natively);
	// the per-run role contract stays in the prompt.
	SystemPrompt string `json:"system_prompt,omitempty"`
	// Skills: the agent's skill packages, landed in the machine's
	// platform-managed staging dir (~/.workloop/skills/<agentID>/...) and
	// copied into each run's workdir at spawn (project-level skills — the
	// user's own global skills are never touched, names stay original).
	Skills []SkillPush `json:"skills"`
}

// ConfigPushResult is the config.push ack.
type ConfigPushResult struct {
	Written []string `json:"written"`
	Errors  []string `json:"errors,omitempty"`
}

// ModelsRefreshParams asks the machine to re-detect one CLI's models. CLI is
// the runtime name's segment before '@' ("hermes" for "hermes@host1").
type ModelsRefreshParams struct {
	CLI string `json:"cli"`
}

// ModelsRefreshResult is the machine's answer: the freshly detected list
// ([] = the CLI currently advertises no models — cached empty results are
// valid), when the machine ran the detection, and the outcome of the model
// connectivity probe (a minimal session/prompt against the CLI's configured
// default model). ProbeOK is nil when the machine could not run the probe
// (legacy machine, or no ACP spawn) — the daemon then keeps the previous
// health instead of recording a false failure.
type ModelsRefreshResult struct {
	Models     []ModelInfo `json:"models"`
	DetectedAt string      `json:"detected_at,omitempty"`
	ProbeOK    *bool       `json:"probe_ok,omitempty"`
	ProbeError string      `json:"probe_error,omitempty"`
}

// RunFinishedParams is the run.finished request (machine → daemon): the
// execution reached a terminal state — the daemon runs Finish + reconcile.
type RunFinishedParams struct {
	RunID   string `json:"run_id"`
	Status  string `json:"status"` // completed|failed|cancelled
	Summary string `json:"summary,omitempty"`
	// Token echoes the dispatch's per-run token — the daemon swallows a
	// report whose token doesn't match the run's CURRENT claim (a stashed
	// report from an exec killed before a daemon restart must not cancel
	// the re-dispatched attempt). Empty = legacy CLI, not verifiable.
	Token string `json:"token,omitempty"`
	// HeadSHA is the transfer-branch tip the machine committed + pushed
	// ('' = nothing committed, a genuine zero-change run). A completed
	// report with a HeadSHA the daemon cannot adopt is HARD-FAILED — a
	// lost push must not masquerade as "no changes to verify".
	HeadSHA  string `json:"head_sha,omitempty"`
	Evidence string `json:"evidence,omitempty"` // JSON bundle (scratch runs: '')
	// SessionID/WorkDir record the run's ACP session + workdir — the
	// resume pointer for the NEXT writable run of this goal/sub-goal.
	SessionID string `json:"session_id,omitempty"`
	WorkDir   string `json:"workdir,omitempty"`
	// WorktreeSnapshot is the handoff forensics bundle (JSON, see
	// WorktreeSnapshot) captured when a writable run is cut/fails before its
	// changes are committed. Separate from Evidence: notify reads evidence
	// for completed review cards, and WIP forensics has different semantics.
	WorktreeSnapshot string `json:"worktree_snapshot,omitempty"`
	// Artifacts: processor runs' FILE results (intake.json), uploaded
	// from the machine — the platform reads structured side effects, never
	// agent stdout (决策 5.3/§9).
	Artifacts map[string]string `json:"artifacts,omitempty"`
	// NodeArtifacts are the collected declared outputs of a blueprint task
	// (one snapshot per run/attempt). The executor validates required ones
	// before reporting completed; the daemon freezes them.
	NodeArtifacts []RunArtifact `json:"node_artifacts,omitempty"`
	// ArtifactsChecked tells the daemon the executor actually ran the artifact
	// contract (a new CLI). false from an older CLI means "don't enforce" —
	// otherwise a rolling upgrade would fail runs that had no contract to
	// follow in the first place.
	ArtifactsChecked bool `json:"artifacts_checked,omitempty"`
}

// WorktreeSnapshot is the handoff snapshot payload shared by the execution
// machine and the daemon (A-alternative + B, 决策 6-6 延伸 + 决策 4-4
// revised). Paths are repo-RELATIVE — the previous owner's absolute workdir
// stays on that machine and is never prompt material. The bundle records path
// names + diff-stat numbers only; file contents are never read.
type WorktreeSnapshot struct {
	RunID        string                `json:"run_id"`
	AgentID      string                `json:"agent_id"`
	Branch       string                `json:"branch"`
	HeadSHA      string                `json:"head_sha"`
	DirtyFiles   []string              `json:"dirty_files"`
	ChangedFiles []WorktreeChangedFile `json:"changed_files"`
	Truncated    bool                  `json:"truncated"`
	Error        string                `json:"error"`
	CapturedAt   string                `json:"captured_at"`
}

// WorktreeChangedFile is one `git diff --numstat` entry: repo-relative path +
// line counts. Binary files are recorded as 0/0.
type WorktreeChangedFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

// WorktreeSnapshotMaxBytes caps the serialized snapshot (transport + storage),
// so a pathological path list cannot bloat the terminal report or the DB.
const WorktreeSnapshotMaxBytes = 64 << 10

// rpcMarshal marshals params, normalizing empty slices so they reach the
// wire as [] rather than null (JSON-RPC consumers dislike null params).
func rpcMarshal(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}
