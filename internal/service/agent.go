package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Sinkear/workloop/internal/acp"
	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/store"
)

// StewardSystemPrompt is the platform-fixed persona for the steward. It is
// composed into the chat AGENTS.md prefix instead of being written to the DB,
// so binary upgrades replace the platform identity while a user's DB
// system_prompt remains an additive note.
const StewardSystemPrompt = `你是 WorkLoop 平台的总管家（steward），服务整个平台，而不只是某一条执行流水线。
职责：理解用户目标；先查控制面事实（项目、小队、智能体、任务、工作流、实践模板、RSI 指标）；回答平台问题或执行平台管理操作；需要执行时派发给合适的项目、小队或工作流；跟进并如实汇报。
工作原则：平台自身状态优先用 ` + "`workloop`" + ` CLI 的查询命令取证；不确定时一次问清；不要为平台问题去克隆无关仓库、猜数据库或硬编码端口；删除、解除加入、发布、取消等有后果的操作先向用户确认；不泄露令牌或凭据。
专业流程（例如自动升级流水线的 Checker/Upgrader/Verifier/Packager 分工）属于对应工作流和小队说明，不写入全局身份；用户谈到某条流水线时，先查它的工作流与绑定小队。`

// legacyStewardSystemPrompt is the old seed value. Existing DB rows that are
// byte-identical are migrated to empty; a user-modified addendum is never
// touched.
const legacyStewardSystemPrompt = "你是一位严谨周到的管家。职责：接收主人指令、拆解并委派给合适的执行者、跟进直到闭环、如实汇报结果。不确定时先问清需求，绝不擅自假设。回复简明扼要。"

// StewardSeedCLIName is the probed CLI name that triggers auto-seeding of
// the steward agent and the only CLI the steward will bind to. The steward
// waits for this CLI to (re)appear rather than falling back to any other.
const StewardSeedCLIName = "hwcloud"

// The four global singleton agents seeded at daemon startup. builtin_role is
// the stable identity (agent.name is user-editable and globally unique, so a
// name collision must not steal a user's agent).
const (
	BuiltinRoleSteward  = "steward"
	BuiltinRoleExecutor = "executor"
	BuiltinRoleJudge    = "judge"
	BuiltinRoleProposer = "proposer"
)

// stewardDescription is the human-facing one-liner shown in the web agent
// list — what the steward does at a glance.
const stewardDescription = "WorkLoop 平台管家：查平台状态、创建实体、派发任务并跟进"

const (
	executorDescription = "WorkLoop 内置执行器：在评测集所属小队名下真跑用例；运行时待配置"
	judgeDescription    = "WorkLoop 内置判读者：只读任务、产物与评分点，逐点判定"
	proposerDescription = "WorkLoop 内置提案者/用例作者：读失败用例与本轮方向，产出补丁与用例草稿"
)

// legacyStewardDescription is the old human-facing label. It is migrated to
// stewardDescription only when the row still carries the untouched platform
// value, so a user-written description is preserved.
const legacyStewardDescription = "系统内部解析 agent：team-import / intake 处理器"

// Agent is a runtime + a persona. Under the per-task connection model, creating
// an agent does NOT launch a process: a fresh connection is opened per run.
// status/pid columns are deliberately gone — they belong to the future
// long-lived-session model and would be dead columns today.
type Agent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Type: standard (user-created, the default) | steward (system-internal
	// parser agent for team-import / intake; auto-seeded at daemon startup).
	Type string `json:"type"`
	// BuiltinRole marks the four global singleton agents seeded at daemon
	// startup: steward | executor | judge | proposer. Ordinary user agents
	// keep "". The field is set only by the seed path; Create/Update preserve
	// or clear it so the API cannot repurpose a builtin identity.
	BuiltinRole string `json:"builtin_role"`
	// Description is a human-facing one-liner shown in the web list — what
	// this agent does in a glance. Distinct from SystemPrompt (the persona
	// shipped to the model): description is for the operator browsing agents,
	// not the agent itself.
	Description  string            `json:"description"`
	RuntimeID    string            `json:"runtime_id"`
	SystemPrompt string            `json:"system_prompt"`
	Model        string            `json:"model"`
	Env          map[string]string `json:"env"`
	// McpServers are EXTRA MCP servers advertised at session/new alongside
	// the platform's workspace server — the agent's own tools (browser,
	// database, an external ACP agent via an MCP bridge, ...). Type speaks
	// acp.McpServer (type stdio|http|sse, name, url or command/args).
	McpServers []acp.McpServer `json:"mcp_servers"`
	// Skills are the platform-managed skill ids selected for this agent
	// (CLI 分支 Phase 4) — pushed to the agent's machine via config.push.
	Skills        []string `json:"skills"`
	MaxConcurrent int      `json:"max_concurrent"`
	CreatedAt     string   `json:"created_at"`
}

type AgentService struct {
	st  *store.Store
	bus *events.Bus
}

func NewAgentService(st *store.Store, bus *events.Bus) *AgentService {
	return &AgentService{st: st, bus: bus}
}

func (s *AgentService) Create(ctx context.Context, a Agent) (*Agent, error) {
	if a.Name == "" {
		return nil, NewFieldRequiredError("name")
	}
	// runtime_id is optional: '' means "not configured yet" and the agent is
	// seeded/created but not dispatchable until a runtime is bound. Only a
	// non-empty id is checked against the runtime table.
	if a.RuntimeID != "" {
		var rtID string
		err := s.st.DB().QueryRowContext(ctx, `SELECT id FROM runtime WHERE id=?`, a.RuntimeID).Scan(&rtID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	if a.Type == "" {
		a.Type = "standard"
	}
	// Builtin identities are created by the seed; an API create cannot mint a
	// second steward. When no steward exists yet (legacy/manual setup path),
	// the request adopts the builtin identity so GetSteward stays a singleton.
	a.BuiltinRole = ""
	if a.Type == "steward" {
		if _, err := s.GetSteward(ctx); err == nil {
			return nil, NewValidationError("a steward agent already exists — edit it instead of creating another")
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		a.BuiltinRole = BuiltinRoleSteward
	}
	if a.Env == nil {
		a.Env = map[string]string{}
	}
	if a.MaxConcurrent < 1 {
		a.MaxConcurrent = 3
	}
	if a.McpServers == nil {
		a.McpServers = []acp.McpServer{}
	}
	if a.Skills == nil {
		a.Skills = []string{}
	}
	a.ID = newID()
	a.CreatedAt = now()
	envJSON, _ := json.Marshal(a.Env)
	mcpJSON, _ := json.Marshal(a.McpServers)
	skillsJSON, _ := json.Marshal(a.Skills)
	_, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.Name, a.Type, a.BuiltinRole, a.Description, a.RuntimeID, a.SystemPrompt, a.Model, string(envJSON), string(mcpJSON), skillsJSON, a.MaxConcurrent, a.CreatedAt)
	if err != nil {
		if ve := dupNameCodedError(err, CodeAgentNameExists, "agent", a.Name); ve != nil {
			return nil, ve
		}
		return nil, fmt.Errorf("insert agent: %w", err)
	}
	// Notify the daemon that an agent exists (it rebuilds per-agent workers on
	// startup; this is the live-create path). Under the per-task model no
	// process is launched here.
	s.bus.Publish(ctx, events.Event{Topic: "agent:created", Payload: a})
	return &a, nil
}

// Update edits an agent's mutable fields: name, description, runtime_id,
// system_prompt, model, max_concurrent, env, mcp_servers, skills. A changed
// system_prompt/runtime_id/model takes effect on the agent's NEXT run —
// in-flight runs keep their snapshot.
func (s *AgentService) Update(ctx context.Context, id string, a Agent) (*Agent, error) {
	if a.Name == "" {
		return nil, NewFieldRequiredError("name")
	}
	var existingType, existingBuiltinRole string
	if err := s.st.DB().QueryRowContext(ctx, `SELECT type, builtin_role FROM agent WHERE id=?`, id).
		Scan(&existingType, &existingBuiltinRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check agent type: %w", err)
	}
	if a.Type == "" {
		a.Type = existingType
	}
	// The API cannot add or change a builtin identity; the UPDATE below does
	// not write builtin_role, so the existing value survives. The type is also
	// fixed for builtin rows: turning the executor into type=steward would
	// break GetSteward's single-instance semantics.
	a.BuiltinRole = existingBuiltinRole
	if existingBuiltinRole != "" {
		a.Type = existingType
	} else if a.Type == "steward" && existingType != "steward" {
		// Only the seeded singleton may carry type=steward. A normal agent
		// cannot be promoted into the steward and create a second row that
		// GetSteward's legacy fallback might pick. (A pre-builtin legacy
		// steward keeps its type until the backfill tags it.)
		return nil, NewValidationError("type cannot be changed to steward; edit the built-in steward instead")
	}
	// Empty runtime is allowed (the agent just stays undispatched). Only a
	// non-empty target is verified against the runtime table.
	if a.RuntimeID != "" {
		var rtID string
		if err := s.st.DB().QueryRowContext(ctx, `SELECT id FROM runtime WHERE id=?`, a.RuntimeID).Scan(&rtID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, fmt.Errorf("check runtime: %w", err)
		}
	}
	if a.MaxConcurrent < 1 {
		a.MaxConcurrent = 3
	}
	if err := mustExist(ctx, s.st, `SELECT COUNT(*) FROM agent WHERE id=?`, id, "agent"); err != nil {
		return nil, err
	}
	envJSON, _ := json.Marshal(a.Env)
	mcpJSON, _ := json.Marshal(a.McpServers)
	skillsJSON, _ := json.Marshal(a.Skills)
	if _, err := s.st.DB().ExecContext(ctx,
		`UPDATE agent SET name=?, type=?, description=?, runtime_id=?, system_prompt=?, model=?, max_concurrent=?, env=?, mcp_servers=?, skills=? WHERE id=?`,
		a.Name, a.Type, a.Description, a.RuntimeID, a.SystemPrompt, a.Model, a.MaxConcurrent, string(envJSON), string(mcpJSON), string(skillsJSON), id); err != nil {
		if ve := dupNameCodedError(err, CodeAgentNameExists, "agent", a.Name); ve != nil {
			return nil, ve
		}
		return nil, fmt.Errorf("update agent: %w", err)
	}
	return s.Get(ctx, id)
}

// UpsertByName creates or updates an agent by name (the team-import path).
// When the agent exists, its description/system_prompt/skills are updated;
// runtime_id is left unchanged (the team repo does not define machines). When
// it does not exist, a new agent is created bound to the supplied runtimeID.
// Returns the agent.
func (s *AgentService) UpsertByName(ctx context.Context, name, description, systemPrompt, runtimeID string, skillIDs []string) (*Agent, error) {
	if name = strings.TrimSpace(name); name == "" {
		return nil, NewValidationError("agent name is required")
	}
	var existingID, existingBuiltinRole string
	_ = s.st.DB().QueryRowContext(ctx, `SELECT id, builtin_role FROM agent WHERE name=?`, name).Scan(&existingID, &existingBuiltinRole)
	if existingID != "" {
		if skillIDs == nil {
			skillIDs = []string{}
		}
		skillsJSON, _ := json.Marshal(skillIDs)
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE agent SET description=?, system_prompt=?, skills=?, builtin_role=? WHERE id=?`,
			description, systemPrompt, string(skillsJSON), existingBuiltinRole, existingID); err != nil {
			return nil, fmt.Errorf("update agent %q: %w", name, err)
		}
		return s.Get(ctx, existingID)
	}
	if runtimeID == "" {
		return nil, NewValidationError(fmt.Sprintf("runtime_id is required for new agent %q", name))
	}
	a := Agent{
		Name:          name,
		Description:   description,
		RuntimeID:     runtimeID,
		SystemPrompt:  systemPrompt,
		Skills:        skillIDs,
		MaxConcurrent: 1,
		BuiltinRole:   "",
	}
	return s.Create(ctx, a)
}

func (s *AgentService) List(ctx context.Context) ([]Agent, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at
		 FROM agent ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		var a Agent
		var envJSON, mcpJSON, skillsJSON string
		if err := rows.Scan(&a.ID, &a.Name, &a.Type, &a.BuiltinRole, &a.Description, &a.RuntimeID, &a.SystemPrompt, &a.Model, &envJSON, &mcpJSON, &skillsJSON, &a.MaxConcurrent, &a.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(envJSON), &a.Env)
		_ = json.Unmarshal([]byte(mcpJSON), &a.McpServers)
		_ = json.Unmarshal([]byte(skillsJSON), &a.Skills)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *AgentService) Get(ctx context.Context, id string) (*Agent, error) {
	var a Agent
	var envJSON, mcpJSON, skillsJSON string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at
		 FROM agent WHERE id=?`, id).
		Scan(&a.ID, &a.Name, &a.Type, &a.BuiltinRole, &a.Description, &a.RuntimeID, &a.SystemPrompt, &a.Model, &envJSON, &mcpJSON, &skillsJSON, &a.MaxConcurrent, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(envJSON), &a.Env)
	_ = json.Unmarshal([]byte(mcpJSON), &a.McpServers)
	_ = json.Unmarshal([]byte(skillsJSON), &a.Skills)
	return &a, nil
}

func (s *AgentService) Delete(ctx context.Context, id string) error {
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Builtin roles are global singletons seeded at daemon startup. Deleting
	// one leaves the eval pre-selection and steward gates broken until the
	// next restart, so refuse up front (edit/rebind the row instead).
	var builtinRole, name string
	if err := tx.QueryRowContext(ctx, `SELECT builtin_role, name FROM agent WHERE id=?`, id).
		Scan(&builtinRole, &name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load agent: %w", err)
	}
	if builtinRole != "" {
		return NewCodedErrorDetail(CodeValidation,
			fmt.Sprintf("agent %q is the built-in %s role and cannot be deleted; edit it instead", name, builtinRole),
			map[string]any{"name": name, "builtin_role": builtinRole})
	}
	// Hard-reject guards: only LIVE work blocks the delete. Terminal goal /
	// schedule / run history is not a reason to keep an agent around — the
	// operator can delete the agent and the history stays queryable (goal
	// rows have no FK on assignee_id, so a terminal goal keeps its dangling
	// assignee id as an audit trail; schedules are cleaned below). Still
	// hard-rejected: an active goal (the agent owns unfinished work), a
	// queued/running run (its worker would be orphaned mid-flight), squad
	// leadership/membership (FK integrity) and domain issue handling
	// (plan §守卫矩阵).
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM goal WHERE assignee_type='agent' AND assignee_id=? AND status NOT IN ('done','failed','cancelled')`, id).Scan(&n); err != nil {
		return fmt.Errorf("check goals: %w", err)
	}
	if n > 0 {
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agent WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeAgentHasGoals,
			fmt.Sprintf("agent %q has %d active goal(s); finish, cancel or reassign them first", name, n),
			map[string]any{"name": name, "count": n})
	}
	// squad.leader_id is RESTRICT — a leaderless squad is invalid.
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM squad WHERE leader_id=?`, id).Scan(&n); err != nil {
		return fmt.Errorf("check leader role: %w", err)
	}
	if n > 0 {
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agent WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeAgentLeadsSquad,
			fmt.Sprintf("agent %q leads %d squad(s); reassign leadership first", name, n),
			map[string]any{"name": name, "count": n})
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM squad_member WHERE member_type='agent' AND member_id=?`, id).Scan(&n); err != nil {
		return fmt.Errorf("check squad membership: %w", err)
	}
	if n > 0 {
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agent WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeAgentInSquads,
			fmt.Sprintf("agent %q is a member of %d squad(s); remove them from squads first", name, n),
			map[string]any{"name": name, "count": n})
	}
	// Only queued/running runs block — completed/failed/cancelled runs are
	// history and are deleted with their chat_message cache below.
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM run WHERE agent_id=? AND status IN ('queued','running')`, id).Scan(&n); err != nil {
		return fmt.Errorf("check active runs: %w", err)
	}
	if n > 0 {
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agent WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeAgentHasRunningRuns,
			fmt.Sprintf("agent %q has %d queued/running run(s); wait for them to finish or cancel them first", name, n),
			map[string]any{"name": name, "count": n})
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM domain WHERE issue_assignee=? AND issue_assignee_type='agent'`, id).Scan(&n); err != nil {
		return fmt.Errorf("check issue assignee: %w", err)
	}
	if n > 0 {
		var name string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agent WHERE id=?`, id).Scan(&name)
		if name == "" {
			name = id
		}
		return NewCodedErrorDetail(CodeAgentHandlesIssues,
			fmt.Sprintf("agent %q handles issues for %d domain(s); reassign issue handling first", name, n),
			map[string]any{"name": name, "count": n})
	}
	// All guards passed. Clean up the FK-constrained history before the agent
	// row can go: run.agent_id is a non-cascading FK, so a run must be
	// dropped (with its chat_message cache) before the agent. squad_members
	// pointing at this agent are already gone (the guard above refused while
	// any existed). Terminal goal history is KEPT: goal.assignee_id has no
	// FK, so the rows survive with a dangling assignee id as an audit trail.
	for _, stmt := range []string{
		`DELETE FROM chat_message WHERE run_id IN (SELECT id FROM run WHERE agent_id=?)`,
		`DELETE FROM run WHERE agent_id=?`,
		// v2 (决策 6-1): sub_goal has no FK on assignee/verifier — a deleted
		// agent must not leave work items that later enqueue a run on a dead
		// agent id (the run's agent FK would reject it and the sub-goal would
		// stall running forever). Cancel the agent's non-terminal sub-goals;
		// terminal history (verified/failed/cancelled) stays, same as
		// CancelSubGoal.
		`UPDATE sub_goal SET status='cancelled' WHERE (assignee_id=?1 OR verifier_id=?1) AND status NOT IN ('verified','cancelled','failed')`,
		// Sidebar pin preference: a user-facing preference, not a guard — drop
		// it silently. Must precede the agent delete: agent_pin.agent_id is a
		// non-cascading FK, so a leftover pin row would reject DELETE FROM agent.
		`DELETE FROM agent_pin WHERE agent_id=?`,
		// Schedules assigned to this agent are deleted with it (disabled ones
		// are no longer a hard guard — only live work is). schedule_run holds
		// non-cascading FKs to schedule(id) and goal(id) and records each
		// firing, so its rows must go before the schedule rows; the goals the
		// firings produced are left untouched.
		`DELETE FROM schedule_run WHERE schedule_id IN (SELECT id FROM schedule WHERE assignee_type='agent' AND assignee_id=?)`,
		`DELETE FROM schedule WHERE assignee_type='agent' AND assignee_id=?`,
		`DELETE FROM agent WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return fmt.Errorf("delete agent dependents: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Tell the daemon to drop this agent's worker.
	s.bus.Publish(ctx, events.Event{Topic: "agent:deleted", Payload: map[string]string{"id": id}})
	return nil
}

// AgentDeleteBlocker is one live-work reason an agent cannot be deleted.
type AgentDeleteBlocker struct {
	Kind    string `json:"kind"` // active_runs | active_goals | builtin_role
	Count   int    `json:"count"`
	Message string `json:"message"`
}

// AgentDeleteImpact is the read-only preflight for DELETE /agents/{id} — what
// the operator would cascade-delete and what currently blocks it. Counts use
// the exact predicates AgentService.Delete enforces for live work:
//   - active_runs: run rows in queued/running (blocking);
//   - active_goals: goals assigned to the agent whose status is not terminal
//     done/failed/cancelled (blocking);
//   - builtin_role: the four global singletons cannot be deleted (blocking);
//   - runs: all run rows that would be deleted (history included);
//   - schedules/enabled_schedules: all assigned schedules (deleted with the
//     agent) and how many are enabled;
//   - terminal_goals: done/failed/cancelled goal history (kept);
//   - sub_goals: non-terminal sub-goals the delete would cancel.
//
// can_delete is true when Blockers is empty. Squad leadership/membership and
// domain issue-handling are separate DELETE guards (FK integrity) and are not
// part of this live-work summary.
type AgentDeleteImpact struct {
	AgentID          string               `json:"agent_id"`
	CanDelete        bool                 `json:"can_delete"`
	ActiveRuns       int                  `json:"active_runs"`
	ActiveGoals      int                  `json:"active_goals"`
	Runs             int                  `json:"runs"`
	Schedules        int                  `json:"schedules"`
	EnabledSchedules int                  `json:"enabled_schedules"`
	TerminalGoals    int                  `json:"terminal_goals"`
	SubGoals         int                  `json:"sub_goals"`
	Blockers         []AgentDeleteBlocker `json:"blockers"`
}

// rowCounter is the QueryRowContext subset shared by *sql.DB and *sql.Tx.
type rowCounter interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func countInt(ctx context.Context, q rowCounter, query string, args ...any) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteImpact computes AgentDeleteImpact for the preflight endpoint. Unknown
// agent → ErrNotFound (handler maps to 404).
func (s *AgentService) DeleteImpact(ctx context.Context, id string) (*AgentDeleteImpact, error) {
	db := s.st.DB()
	var name, builtinRole string
	err := db.QueryRowContext(ctx, `SELECT name, builtin_role FROM agent WHERE id=?`, id).Scan(&name, &builtinRole)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load agent: %w", err)
	}

	imp := &AgentDeleteImpact{AgentID: id, Blockers: []AgentDeleteBlocker{}}
	if builtinRole != "" {
		imp.Blockers = append(imp.Blockers, AgentDeleteBlocker{
			Kind:  "builtin_role",
			Count: 1,
			Message: fmt.Sprintf("agent %q is the built-in %s role and cannot be deleted; edit it instead",
				name, builtinRole),
		})
	}
	if imp.ActiveRuns, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM run WHERE agent_id=? AND status IN ('queued','running')`, id); err != nil {
		return nil, fmt.Errorf("count active runs: %w", err)
	}
	if imp.Runs, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM run WHERE agent_id=?`, id); err != nil {
		return nil, fmt.Errorf("count runs: %w", err)
	}
	if imp.ActiveGoals, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM goal WHERE assignee_type='agent' AND assignee_id=? AND status NOT IN ('done','failed','cancelled')`, id); err != nil {
		return nil, fmt.Errorf("count active goals: %w", err)
	}
	if imp.TerminalGoals, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM goal WHERE assignee_type='agent' AND assignee_id=? AND status IN ('done','failed','cancelled')`, id); err != nil {
		return nil, fmt.Errorf("count terminal goals: %w", err)
	}
	if imp.Schedules, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM schedule WHERE assignee_type='agent' AND assignee_id=?`, id); err != nil {
		return nil, fmt.Errorf("count schedules: %w", err)
	}
	if imp.EnabledSchedules, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM schedule WHERE assignee_type='agent' AND assignee_id=? AND enabled=1`, id); err != nil {
		return nil, fmt.Errorf("count enabled schedules: %w", err)
	}
	if imp.SubGoals, err = countInt(ctx, db,
		`SELECT COUNT(*) FROM sub_goal WHERE (assignee_id=? OR verifier_id=?) AND status NOT IN ('verified','cancelled','failed')`, id, id); err != nil {
		return nil, fmt.Errorf("count sub-goals: %w", err)
	}

	if imp.ActiveRuns > 0 {
		imp.Blockers = append(imp.Blockers, AgentDeleteBlocker{
			Kind:  "active_runs",
			Count: imp.ActiveRuns,
			Message: fmt.Sprintf("agent %q has %d queued/running run(s); wait for them to finish or cancel them first",
				name, imp.ActiveRuns),
		})
	}
	if imp.ActiveGoals > 0 {
		imp.Blockers = append(imp.Blockers, AgentDeleteBlocker{
			Kind:  "active_goals",
			Count: imp.ActiveGoals,
			Message: fmt.Sprintf("agent %q has %d active goal(s); finish, cancel or reassign them first",
				name, imp.ActiveGoals),
		})
	}
	imp.CanDelete = len(imp.Blockers) == 0
	return imp, nil
}

// GetSteward returns the system-internal steward agent. builtin_role is the
// stable identity (a user agent cannot mint it: Create adopts the singleton or
// rejects a second one), while type='steward' is kept as a fallback for rows
// created before builtin_role existed. Returns ErrNotFound if no steward agent
// exists (the daemon seed has not run).
func (s *AgentService) GetSteward(ctx context.Context) (*Agent, error) {
	if a, err := s.getByBuiltinRole(ctx, BuiltinRoleSteward); err == nil {
		return a, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	var id string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT id FROM agent WHERE type='steward' ORDER BY created_at, id LIMIT 1`).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.Get(ctx, id)
}

// EnsureStewardRuntime checks whether the steward agent's runtime is still
// usable: runtime.status='active' AND the owning machine is connected (or
// the runtime has no machine — legacy/local). If usable, the steward is
// left in place regardless of runtime name — a historical steward on a
// non-hwcloud runtime is not migrated while it still works. If not usable,
// the steward is reassigned to the first usable hwcloud runtime. If no
// usable hwcloud runtime exists, the steward stays on its current (dead)
// runtime — the claim gate rejects its runs, making the steward unavailable
// until hwcloud reappears. The availability test mirrors the claim gate
// (run.go: rt.status != 'absent' AND machine online).
func (s *AgentService) EnsureStewardRuntime(ctx context.Context) error {
	st, err := s.GetSteward(ctx)
	if err != nil {
		return err
	}
	// A steward seeded before any runtime existed carries ''. Try to fill it
	// when a usable hwcloud runtime appears; otherwise stay quiet — this is a
	// normal "not configured yet" state, not a dead runtime.
	if st.RuntimeID == "" {
		activeID, err := s.firstHwcloudRuntimeID(ctx)
		if err != nil {
			if errors.Is(err, ErrValidation) {
				return nil
			}
			return err
		}
		if _, err := s.st.DB().ExecContext(ctx, `UPDATE agent SET runtime_id=? WHERE id=?`, activeID, st.ID); err != nil {
			return fmt.Errorf("bind steward runtime: %w", err)
		}
		return nil
	}
	var rtStatus, machineStatus string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT r.status, COALESCE(m.status,'') FROM runtime r LEFT JOIN machine m ON m.id=r.machine_id WHERE r.id=?`,
		st.RuntimeID).Scan(&rtStatus, &machineStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return NewValidationError("steward agent's runtime no longer exists")
		}
		return fmt.Errorf("check steward runtime: %w", err)
	}
	if rtStatus == "active" && (machineStatus == "" || machineStatus == "connected") {
		return nil
	}
	activeID, err := s.firstHwcloudRuntimeID(ctx)
	if err != nil {
		if errors.Is(err, ErrValidation) {
			return nil
		}
		return err
	}
	if _, err := s.st.DB().ExecContext(ctx, `UPDATE agent SET runtime_id=? WHERE id=?`, activeID, st.ID); err != nil {
		return fmt.Errorf("reassign steward runtime: %w", err)
	}
	return nil
}

// firstHwcloudRuntimeID returns the ID of the first usable hwcloud runtime
// by creation order — runtime.status='active' AND the owning machine is
// connected (or the runtime has no machine — legacy/local) AND the runtime
// name starts with the steward seed CLI prefix. This mirrors the claim
// gate's availability test so the steward never migrates to a runtime that
// dispatch would reject. Returns an error if none exist.
func (s *AgentService) firstHwcloudRuntimeID(ctx context.Context) (string, error) {
	var id string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT r.id FROM runtime r LEFT JOIN machine m ON m.id=r.machine_id
		 WHERE r.status='active' AND r.name LIKE ? AND (r.machine_id='' OR m.status='connected')
		 ORDER BY r.created_at LIMIT 1`, StewardSeedCLIName+"@%").Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", NewValidationError("no active hwcloud runtime available — connect a machine with the CLI first")
		}
		return "", fmt.Errorf("find active hwcloud runtime: %w", err)
	}
	return id, nil
}

// ListActiveRuntimeNames returns the names of all active runtimes, for the
// steward agent's import prompt (it decides which runtime each imported agent
// binds to).
func (s *AgentService) ListActiveRuntimeNames(ctx context.Context) ([]string, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT name FROM runtime WHERE status='active' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// ListActiveRuntimeIDs returns the IDs of all active runtimes, for resolving
// runtime names in team.json to runtime IDs during import ingestion.
func (s *AgentService) ListActiveRuntimeIDs(ctx context.Context) ([]string, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT id FROM runtime WHERE status='active' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// builtinAgentSpec describes one global singleton agent seeded by the daemon.
// system_prompt stays empty: the platform prompt is prepended at execution
// time, and these are platform copy the user may later edit.
type builtinAgentSpec struct {
	Role        string
	Name        string
	Type        string
	Description string
}

// builtinAgentSpecs is the fixed order the four global agents are seeded in.
var builtinAgentSpecs = []builtinAgentSpec{
	{BuiltinRoleSteward, "AI SHELL", "steward", stewardDescription},
	{BuiltinRoleExecutor, "执行器", "standard", executorDescription},
	{BuiltinRoleJudge, "判读者", "standard", judgeDescription},
	{BuiltinRoleProposer, "提案者", "standard", proposerDescription},
}

// SeedBuiltinAgents creates/repairs the four global singleton agents: steward,
// executor, judge and proposer. They are created even when no runtime exists
// (an empty runtime_id means "not configured yet"), so the eval UI can
// pre-select them; the user binds a runtime later. Idempotent: an existing
// builtin role is matched by builtin_role and its user-edited name/system_prompt
// are never overwritten — only an empty description and runtime are filled.
func (s *AgentService) SeedBuiltinAgents(ctx context.Context) error {
	runtimeID, err := s.firstHwcloudRuntimeID(ctx)
	if err != nil {
		if !errors.Is(err, ErrValidation) {
			return err
		}
		runtimeID = ""
	}
	// A steward row seeded before builtin_role existed is matched by type for
	// one boot, then carries builtin_role='steward' from here on.
	if err := s.backfillLegacyStewardRole(ctx); err != nil {
		return err
	}
	for _, spec := range builtinAgentSpecs {
		if err := s.seedBuiltinAgent(ctx, spec, runtimeID); err != nil {
			return fmt.Errorf("seed builtin %s agent: %w", spec.Role, err)
		}
	}
	return nil
}

// SeedSteward inserts the system-internal steward if none exists. Kept as the
// steward-only entry point (startup uses SeedBuiltinAgents for all four). With
// no usable hwcloud runtime, the steward is still created with an empty
// runtime_id and binds later; ImportTeam reports the missing runtime then.
func (s *AgentService) SeedSteward(ctx context.Context) error {
	if err := s.backfillLegacyStewardRole(ctx); err != nil {
		return err
	}
	if _, err := s.GetSteward(ctx); err == nil {
		return s.seedBuiltinAgent(ctx, builtinAgentSpecs[0], "")
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	activeID, err := s.firstHwcloudRuntimeID(ctx)
	if err != nil {
		if errors.Is(err, ErrValidation) {
			activeID = ""
		} else {
			return err
		}
	}
	if err := s.insertSteward(ctx, activeID); err != nil {
		return fmt.Errorf("seed steward agent: %w", err)
	}
	return nil
}

// SeedStewardForRuntime seeds the steward agent bound to a specific runtime
// (by runtime name, e.g. "hwcloud@laptop"). Called when a machine registers
// or updates its probe with a hwcloud CLI — the steward is auto-created if
// it doesn't already exist. If a steward already exists, its runtime is
// checked: a steward left on a dead runtime (the machine renamed, the CLI
// uninstalled) is reassigned to an active one. Returns an error only if the
// named runtime doesn't exist or isn't active (seed path), or no active
// runtime is available (self-heal path).
func (s *AgentService) SeedStewardForRuntime(ctx context.Context, runtimeName string) error {
	if err := s.backfillLegacyStewardRole(ctx); err != nil {
		return err
	}
	a, err := s.GetSteward(ctx)
	if err == nil {
		if err := s.clearDefaultStewardDBPrompt(ctx, a.ID); err != nil {
			return err
		}
		if err := s.EnsureStewardRuntime(ctx); err != nil {
			return err
		}
		return s.ensureStewardBuiltinSkills(ctx, a.ID)
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var runtimeID string
	err = s.st.DB().QueryRowContext(ctx,
		`SELECT id FROM runtime WHERE name=? AND status='active'`, runtimeName).Scan(&runtimeID)
	if errors.Is(err, sql.ErrNoRows) {
		return NewValidationError(fmt.Sprintf("runtime %q not found or not active", runtimeName))
	}
	if err != nil {
		return fmt.Errorf("lookup runtime %s: %w", runtimeName, err)
	}
	if err := s.insertSteward(ctx, runtimeID); err != nil {
		return fmt.Errorf("seed steward agent for %s: %w", runtimeName, err)
	}
	return nil
}

// backfillLegacyStewardRole tags the oldest type='steward' row when it predates
// builtin_role. Only one row is tagged: the partial unique index allows a single
// builtin_role='steward' row.
func (s *AgentService) backfillLegacyStewardRole(ctx context.Context) error {
	var n int
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agent WHERE builtin_role=?`, BuiltinRoleSteward).Scan(&n); err != nil {
		return fmt.Errorf("count builtin stewards: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := s.st.DB().ExecContext(ctx,
		`UPDATE agent SET builtin_role=?
		  WHERE id=(SELECT id FROM agent WHERE type='steward' AND builtin_role=''
		              ORDER BY created_at, id LIMIT 1)`, BuiltinRoleSteward); err != nil {
		return fmt.Errorf("backfill steward builtin role: %w", err)
	}
	return nil
}

// getByBuiltinRole loads a builtin agent by its stable role marker.
func (s *AgentService) getByBuiltinRole(ctx context.Context, role string) (*Agent, error) {
	var id string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT id FROM agent WHERE builtin_role=?`, role).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// GetByBuiltinRole exposes the global singleton lookup by stable role marker.
// Eval role resolution uses it to fall back to the four platform agents when no
// explicit quick-setup identity has been saved.
func (s *AgentService) GetByBuiltinRole(ctx context.Context, role string) (*Agent, error) {
	return s.getByBuiltinRole(ctx, role)
}

// seedBuiltinAgent inserts one builtin agent or reconciles the existing row.
func (s *AgentService) seedBuiltinAgent(ctx context.Context, spec builtinAgentSpec, runtimeID string) error {
	existing, err := s.getByBuiltinRole(ctx, spec.Role)
	if err == nil {
		return s.reconcileBuiltinAgent(ctx, existing, spec, runtimeID)
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	// agent.name is globally UNIQUE. A same-named user agent wins: keep it
	// untouched and record the builtin role under a suffixed name instead.
	name, err := s.freeAgentName(ctx, spec.Name)
	if err != nil {
		return err
	}
	skills := []string{}
	if spec.Role == BuiltinRoleSteward {
		skills = stewardBuiltinSkillIDs()
	}
	skillsJSON, _ := json.Marshal(skills)
	id := newID()
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, name, spec.Type, spec.Role, spec.Description, runtimeID, "", "", "{}", "[]", string(skillsJSON), 3, now()); err != nil {
		return err
	}
	a, err := s.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("reload seeded %s agent: %w", spec.Role, err)
	}
	s.bus.Publish(ctx, events.Event{Topic: "agent:created", Payload: *a})
	return nil
}

// reconcileBuiltinAgent repairs the fields the platform owns on an existing
// builtin agent. It never touches name or system_prompt (user-editable), and
// fills description/runtime only when they are still empty.
func (s *AgentService) reconcileBuiltinAgent(ctx context.Context, a *Agent, spec builtinAgentSpec, runtimeID string) error {
	if spec.Role == BuiltinRoleSteward {
		// The platform persona lives in the chat prefix, so migrate an old
		// default DB prompt and (re)attach builtin skills on every boot. This
		// is also where a steward created before any runtime existed gets its
		// runtime filled once one appears.
		if err := s.clearDefaultStewardDBPrompt(ctx, a.ID); err != nil {
			return err
		}
		if err := s.EnsureStewardRuntime(ctx); err != nil {
			return err
		}
		if err := s.ensureStewardBuiltinSkills(ctx, a.ID); err != nil {
			return err
		}
	}
	if a.Description == "" {
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE agent SET description=? WHERE id=?`, spec.Description, a.ID); err != nil {
			return fmt.Errorf("fill %s description: %w", spec.Role, err)
		}
	}
	if a.RuntimeID == "" && runtimeID != "" {
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE agent SET runtime_id=? WHERE id=?`, runtimeID, a.ID); err != nil {
			return fmt.Errorf("bind %s runtime: %w", spec.Role, err)
		}
	}
	return nil
}

// freeAgentName returns preferred when free, otherwise the first free
// "（内置）"/"（内置 N）" suffixed variant.
func (s *AgentService) freeAgentName(ctx context.Context, preferred string) (string, error) {
	candidate := preferred
	for n := 0; n < 100; n++ {
		var id string
		err := s.st.DB().QueryRowContext(ctx,
			`SELECT id FROM agent WHERE name=?`, candidate).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("check agent name %q: %w", candidate, err)
		}
		if n == 0 {
			candidate = preferred + "（内置）"
		} else {
			candidate = fmt.Sprintf("%s（内置 %d）", preferred, n+1)
		}
	}
	return "", fmt.Errorf("no free agent name for %q", preferred)
}

// insertSteward inserts the system-internal steward agent bound to the given
// runtime. Shared by SeedSteward (first active runtime) and SeedStewardForRuntime
// (named runtime). Publishes agent:created so the daemon builds the steward's
// per-agent worker — the seed runs AFTER daemon startup when a machine
// registers (server.go seedStewardIfCLI), so recoverWorkers (which ran once at
// boot, before the steward existed) will not pick it up; without this event the
// steward's runs queue forever (dispatchOnce only claims for agents with a
// worker in d.workers).
func (s *AgentService) insertSteward(ctx context.Context, runtimeID string) error {
	// A user agent may already own the platform name; the steward keeps its
	// builtin_role identity under a suffixed display name instead of failing
	// the seed on the global name unique constraint.
	name, err := s.freeAgentName(ctx, "AI SHELL")
	if err != nil {
		return err
	}
	id := newID()
	skillsJSON, _ := json.Marshal(stewardBuiltinSkillIDs())
	if _, err := s.st.DB().ExecContext(ctx,
		`INSERT INTO agent (id,name,type,builtin_role,description,runtime_id,system_prompt,model,env,mcp_servers,skills,max_concurrent,created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, name, "steward", BuiltinRoleSteward, stewardDescription, runtimeID, "", "", "{}", "[]", string(skillsJSON), 3, now()); err != nil {
		return err
	}
	a, err := s.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("reload seeded steward: %w", err)
	}
	s.bus.Publish(ctx, events.Event{Topic: "agent:created", Payload: *a})
	return nil
}

// clearDefaultStewardDBPrompt migrates the platform-owned steward defaults:
// it removes a system_prompt that only carries an old/current platform default
// (the surfaces now prepend the persona at execution time) and refreshes the
// legacy description. Any user-edited value is preserved.
func (s *AgentService) clearDefaultStewardDBPrompt(ctx context.Context, stewardID string) error {
	var prompt, description string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT system_prompt, description FROM agent WHERE id=? AND type='steward'`, stewardID).
		Scan(&prompt, &description); err != nil {
		return err
	}
	if prompt == legacyStewardSystemPrompt || prompt == StewardSystemPrompt {
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE agent SET system_prompt='' WHERE id=? AND type='steward'`, stewardID); err != nil {
			return fmt.Errorf("clear default steward prompt: %w", err)
		}
	}
	if description == legacyStewardDescription {
		if _, err := s.st.DB().ExecContext(ctx,
			`UPDATE agent SET description=? WHERE id=? AND type='steward'`, stewardDescription, stewardID); err != nil {
			return fmt.Errorf("migrate steward description: %w", err)
		}
	}
	return nil
}

// stewardBuiltinSkillIDs is the platform skill set every steward carries.
// By default EVERY builtin skill is auto-attached to the steward: a new
// builtin ships on the steward without touching this file. To keep one
// off the steward, add its ID to stewardBuiltinSkillExclusions (e.g. a
// skill that requires a goal context the steward chat cannot provide).
// Agent.skills is a JSON array of platform skill ids (pushed to the
// machine's staging dir by the daemon), so these ride the same pipeline
// as user skills.
func stewardBuiltinSkillIDs() []string {
	ids := make([]string, 0, len(builtinSkills))
	for _, b := range builtinSkills {
		if stewardBuiltinSkillExclusions[b.ID] {
			continue
		}
		ids = append(ids, b.ID)
	}
	return ids
}

// stewardBuiltinSkillExclusions lists builtin skills that are NOT
// auto-attached to the steward. Empty today: every builtin is attached, and
// intents that need a goal context (VOD) are handled by the steward brief,
// which routes them to the skill and tells it to hand over a draft in chat.
var stewardBuiltinSkillExclusions = map[string]bool{}

// ensureStewardBuiltinSkills attaches the platform's built-in skills to a
// steward that predates them (a DB seeded before the skill shipped), without
// touching any skill the user added to the steward. Idempotent: a steward that
// already carries them is left untouched (no write, no event), so callers can
// invoke it on every boot and every machine registration.
func (s *AgentService) ensureStewardBuiltinSkills(ctx context.Context, stewardID string) error {
	a, err := s.Get(ctx, stewardID)
	if err != nil {
		return err
	}
	have := make(map[string]bool, len(a.Skills))
	for _, id := range a.Skills {
		have[id] = true
	}
	missing := []string{}
	for _, id := range stewardBuiltinSkillIDs() {
		if !have[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	a.Skills = append(a.Skills, missing...)
	skillsJSON, _ := json.Marshal(a.Skills)
	if _, err := s.st.DB().ExecContext(ctx, `UPDATE agent SET skills=? WHERE id=?`, string(skillsJSON), stewardID); err != nil {
		return fmt.Errorf("attach builtin skills to steward: %w", err)
	}
	fresh, err := s.Get(ctx, stewardID)
	if err != nil {
		return err
	}
	// Publish agent:updated (not agent:created): the agent already exists and
	// must not be mistaken for a new one by UI consumers; the daemon's worker
	// subscription is shared and idempotent, and the Web hub relays the full
	// updated row so an open chat page refetches the steward's skills.
	s.bus.Publish(ctx, events.Event{Topic: "agent:updated", Payload: *fresh})
	return nil
}
