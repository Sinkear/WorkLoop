package service

// Training wiring: the probe path needs a runner identity and a per-case
// budget before it can touch a real workflow. Both come from app_settings so an
// operator can enable training without a rebuild — and so a deployment that has
// not configured them reports a specific reason instead of failing mid-round.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/store"
)

const (
	trainingAssigneeTypeKey = "rsi.training_assignee_type"
	trainingAssigneeIDKey   = "rsi.training_assignee_id"
	trainingCaseBudgetKey   = "rsi.case_budget_usd"

	defaultTrainingAssigneeType = "agent"
	defaultTrainingCaseBudget   = 1.0
)

// Role identity types a probe can assume. A squad-owned workflow needs a squad
// owner (the goal guard checks it), while a legacy ownerless blueprint keeps
// the deployment-level agent identity.
const (
	AssigneeTypeAgent = "agent"
	AssigneeTypeSquad = "squad"
)

// NormalizeAssigneeType trims t and defaults an empty value to agent (the
// pre-squad contract). ok is false when the caller supplies an unknown type.
func NormalizeAssigneeType(t string) (string, bool) {
	t = strings.TrimSpace(t)
	if t == "" {
		return AssigneeTypeAgent, true
	}
	switch t {
	case AssigneeTypeAgent, AssigneeTypeSquad:
		return t, true
	default:
		return t, false
	}
}

// Exported setting names let the HTTP quick-setup write the same keys the
// resolver reads (and keeps handler/config drift visible in one place).
const (
	TrainingAssigneeTypeSetting = trainingAssigneeTypeKey
	TrainingAssigneeIDSetting   = trainingAssigneeIDKey
	JudgeAssigneeTypeSetting    = judgeAssigneeTypeKey
	JudgeAssigneeIDSetting      = judgeAssigneeIDKey
	ProposerAssigneeTypeSetting = proposerAssigneeTypeKey
	ProposerAssigneeIDSetting   = proposerAssigneeIDKey
)

// TrainingConfig is the resolved probe configuration.
type TrainingConfig struct {
	AssigneeType string
	AssigneeID   string
	CaseBudget   float64
}

// Configured reports whether probes can run at all.
func (c TrainingConfig) Configured() bool { return c.AssigneeID != "" && c.CaseBudget > 0 }

// MissingReason explains what an operator still has to set. Empty when ready.
func (c TrainingConfig) MissingReason() string {
	var missing []string
	if c.AssigneeID == "" {
		missing = append(missing, trainingAssigneeIDKey)
	}
	if c.CaseBudget <= 0 {
		missing = append(missing, trainingCaseBudgetKey)
	}
	if len(missing) == 0 {
		return ""
	}
	return "training probes are not configured: set " + strings.Join(missing, " and ") + " in app_settings"
}

// LoadTrainingConfig reads the probe knobs. Absent/zero budget resolves to the
// design default; a negative or unparseable value is reported as unconfigured
// rather than silently replaced (a typo must not inherit a budget).
func LoadTrainingConfig(ctx context.Context, settings *SettingsService) TrainingConfig {
	c := TrainingConfig{AssigneeType: defaultTrainingAssigneeType, CaseBudget: defaultTrainingCaseBudget}
	if settings == nil {
		c.AssigneeID = ""
		return c
	}
	if v, err := settings.Get(ctx, trainingAssigneeTypeKey); err == nil && strings.TrimSpace(v) != "" {
		c.AssigneeType = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, trainingAssigneeIDKey); err == nil {
		c.AssigneeID = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, trainingCaseBudgetKey); err == nil && strings.TrimSpace(v) != "" {
		if f, perr := strconv.ParseFloat(strings.TrimSpace(v), 64); perr == nil {
			c.CaseBudget = f
		} else {
			c.CaseBudget = -1 // unparseable → unconfigured, never "keep the default"
		}
	}
	return c
}

// NewTrainingExecutor builds a LiveExecutor from the resolved config. nil when
// probes are not configured; callers must report MissingReason() instead of
// running a round with no budget or no identity.
func NewTrainingExecutor(goals *GoalService, st *store.Store, cfg TrainingConfig) *LiveExecutor {
	if !cfg.Configured() {
		return nil
	}
	return NewLiveExecutor(&GoalWorkflowRunner{
		Goals:        goals,
		Store:        st,
		AssigneeType: cfg.AssigneeType,
		AssigneeID:   cfg.AssigneeID,
	}, "", cfg.CaseBudget)
}

// String is for logging: never prints the assignee id.
func (c TrainingConfig) String() string {
	return fmt.Sprintf("training{type=%s, assignee_set=%v, budget=%.2f}", c.AssigneeType, c.AssigneeID != "", c.CaseBudget)
}

// ── judge configuration ──────────────────────────────────────────────────

const (
	judgeAssigneeTypeKey = "rsi.judge_assignee_type"
	judgeAssigneeIDKey   = "rsi.judge_assignee_id"
	judgeBudgetKey       = "rsi.judge_budget_usd"
	judgeTimeoutKey      = "rsi.judge_timeout_seconds"

	defaultJudgeAssigneeType = "agent"
	defaultJudgeBudget       = 1.0
	defaultJudgeTimeoutSec   = 600
)

// JudgeConfig is the resolved judging identity.
type JudgeConfig struct {
	AssigneeType string
	AssigneeID   string
	BudgetUSD    float64
	Timeout      time.Duration
}

// Configured reports whether a judging turn can run.
func (c JudgeConfig) Configured() bool {
	return c.AssigneeID != "" && c.BudgetUSD > 0 && c.Timeout > 0
}

// MissingReason names what an operator still has to set.
func (c JudgeConfig) MissingReason() string {
	var missing []string
	if c.AssigneeID == "" {
		missing = append(missing, judgeAssigneeIDKey)
	}
	if c.BudgetUSD <= 0 {
		missing = append(missing, judgeBudgetKey)
	}
	if c.Timeout <= 0 {
		missing = append(missing, judgeTimeoutKey)
	}
	if len(missing) == 0 {
		return ""
	}
	return "the evaluation judge is not configured: set " + strings.Join(missing, " and ") + " in app_settings"
}

// LoadJudgeConfig reads the judge knobs. Unparseable values resolve to
// "unconfigured" rather than inheriting a default.
func LoadJudgeConfig(ctx context.Context, settings *SettingsService) JudgeConfig {
	c := JudgeConfig{
		AssigneeType: defaultJudgeAssigneeType,
		BudgetUSD:    defaultJudgeBudget,
		Timeout:      defaultJudgeTimeoutSec * time.Second,
	}
	if settings == nil {
		c.AssigneeID = ""
		return c
	}
	if v, err := settings.Get(ctx, judgeAssigneeTypeKey); err == nil && strings.TrimSpace(v) != "" {
		c.AssigneeType = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, judgeAssigneeIDKey); err == nil {
		c.AssigneeID = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, judgeBudgetKey); err == nil && strings.TrimSpace(v) != "" {
		if f, perr := strconv.ParseFloat(strings.TrimSpace(v), 64); perr == nil {
			c.BudgetUSD = f
		} else {
			c.BudgetUSD = -1
		}
	}
	if v, err := settings.Get(ctx, judgeTimeoutKey); err == nil && strings.TrimSpace(v) != "" {
		if n, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil && n > 0 {
			c.Timeout = time.Duration(n) * time.Second
		} else {
			c.Timeout = -1
		}
	}
	return c
}

// NewAgentJudge builds the goal-backed judge when configured; nil otherwise.
func NewAgentJudge(goals *GoalService, st *store.Store, cfg JudgeConfig) *AgentJudge {
	if !cfg.Configured() || goals == nil {
		return nil
	}
	spec := JudgeSpec{
		AssigneeType: cfg.AssigneeType,
		AssigneeID:   cfg.AssigneeID,
		BudgetUSD:    cfg.BudgetUSD,
		Timeout:      cfg.Timeout,
	}
	return &AgentJudge{Invoker: &GoalJudgeInvoker{Goals: goals, Store: st, Spec: spec}, Spec: spec}
}

// ── proposer configuration ───────────────────────────────────────────────

const (
	proposerAssigneeTypeKey = "rsi.proposer_assignee_type"
	proposerAssigneeIDKey   = "rsi.proposer_assignee_id"
	proposerBudgetKey       = "rsi.proposer_budget_usd"
	proposerTimeoutKey      = "rsi.proposer_timeout_seconds"

	defaultProposerBudget     = 1.0
	defaultProposerTimeoutSec = 600
)

// ProposerConfig is the resolved asking identity. Deliberately a SEPARATE
// identity from the judge: one agent that both proposes and grades becomes its
// own echo, which is exactly what D6/D7 forbid.
type ProposerConfig struct {
	AssigneeType string
	AssigneeID   string
	BudgetUSD    float64
	Timeout      time.Duration
}

// Configured reports whether an asking turn can run.
func (c ProposerConfig) Configured() bool {
	return c.AssigneeID != "" && c.BudgetUSD > 0 && c.Timeout > 0
}

// MissingReason names what an operator still has to set.
func (c ProposerConfig) MissingReason() string {
	var missing []string
	if c.AssigneeID == "" {
		missing = append(missing, proposerAssigneeIDKey)
	}
	if c.BudgetUSD <= 0 {
		missing = append(missing, proposerBudgetKey)
	}
	if c.Timeout <= 0 {
		missing = append(missing, proposerTimeoutKey)
	}
	if len(missing) == 0 {
		return ""
	}
	return "the workflow proposer is not configured: set " + strings.Join(missing, " and ") + " in app_settings"
}

// LoadProposerConfig reads the proposer knobs.
func LoadProposerConfig(ctx context.Context, settings *SettingsService) ProposerConfig {
	c := ProposerConfig{
		AssigneeType: defaultJudgeAssigneeType,
		BudgetUSD:    defaultProposerBudget,
		Timeout:      defaultProposerTimeoutSec * time.Second,
	}
	if settings == nil {
		return c
	}
	if v, err := settings.Get(ctx, proposerAssigneeTypeKey); err == nil && strings.TrimSpace(v) != "" {
		c.AssigneeType = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, proposerAssigneeIDKey); err == nil {
		c.AssigneeID = strings.TrimSpace(v)
	}
	if v, err := settings.Get(ctx, proposerBudgetKey); err == nil && strings.TrimSpace(v) != "" {
		if f, perr := strconv.ParseFloat(strings.TrimSpace(v), 64); perr == nil {
			c.BudgetUSD = f
		} else {
			c.BudgetUSD = -1
		}
	}
	if v, err := settings.Get(ctx, proposerTimeoutKey); err == nil && strings.TrimSpace(v) != "" {
		if n, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil && n > 0 {
			c.Timeout = time.Duration(n) * time.Second
		} else {
			c.Timeout = -1
		}
	}
	return c
}

// NewAgentProposer builds the goal-backed proposer when configured.
func NewAgentProposer(goals *GoalService, st *store.Store, cfg ProposerConfig) *AgentProposer {
	if !cfg.Configured() || goals == nil {
		return nil
	}
	return &AgentProposer{Invoker: &GoalJudgeInvoker{
		Goals: goals, Store: st, Title: "rsi:propose",
		Spec: JudgeSpec{AssigneeType: cfg.AssigneeType, AssigneeID: cfg.AssigneeID, BudgetUSD: cfg.BudgetUSD, Timeout: cfg.Timeout},
	}}
}

// BuildEvalRuntime assembles the three optional eval roles from resolved
// settings. Handlers call it per request so a just-saved quick configuration
// takes effect without restarting the daemon. nil means execution endpoints
// stay at 409; read/edit endpoints keep working.
func BuildEvalRuntime(goals *GoalService, st *store.Store, training TrainingConfig, judge JudgeConfig, proposer ProposerConfig) *EvalRuntime {
	if goals == nil || st == nil {
		return nil
	}
	rt := &EvalRuntime{}
	if training.Configured() {
		rt.Executor = NewTrainingExecutor(goals, st, training)
	}
	if judge.Configured() {
		rt.Judge = NewAgentJudge(goals, st, judge)
	}
	if proposer.Configured() {
		p := NewAgentProposer(goals, st, proposer)
		rt.Proposer = p
		if p != nil && p.Invoker != nil {
			rt.Author = &AgentCaseAuthor{Invoker: p.Invoker}
		}
	}
	if rt.Executor == nil && rt.Judge == nil && rt.Proposer == nil && rt.Author == nil {
		return nil
	}
	return rt
}
