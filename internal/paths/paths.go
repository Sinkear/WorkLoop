// Package paths is the single source of truth for workloop's filesystem
// layout.
//
// All durable state lives under one data root. By default that root is
// ~/.workloop, but it can — and for production deployments SHOULD — be
// moved outside the release artifact with WORKLOOP_HOME:
//
//	WORKLOOP_HOME=/var/lib/workloop ./bin/workloop-daemon
//
// The release directory (bin/, web/) is stateless and can be replaced on every
// upgrade; only this root must survive. Keeping the root stable is what makes
// "replace the artifact, keep the agents/teams/config" safe.
//
// WORKLOOP_HOME is read on every call (never cached) so tests that set HOME
// or WORKLOOP_HOME with t.Setenv keep working.
package paths

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// EnvHome is the environment variable that overrides the data root.
const EnvHome = "WORKLOOP_HOME"

// EnvDB optionally overrides just the SQLite file (useful for tests and for
// splitting the DB onto a different volume). Relative paths stay relative to
// the process working directory, matching the daemon's -db flag.
const EnvDB = "WORKLOOP_DB"

// Home returns the state root: $WORKLOOP_HOME when set, otherwise
// ~/.workloop. A leading "~" in WORKLOOP_HOME is expanded.
func Home() string {
	if v := strings.TrimSpace(os.Getenv(EnvHome)); v != "" {
		return expandUser(v)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".workloop")
	}
	// Last-resort fallback: keep the process alive when HOME is unavailable
	// (containers). Operators should always set WORKLOOP_HOME explicitly.
	return filepath.Join(os.TempDir(), "workloop-home")
}

// EnsureHome creates the data root if needed.
func EnsureHome() (string, error) {
	home := Home()
	if err := os.MkdirAll(home, 0o755); err != nil {
		return home, err
	}
	return home, nil
}

func expandUser(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// DB is the SQLite database file.
func DB() string {
	if v := strings.TrimSpace(os.Getenv(EnvDB)); v != "" {
		return expandUser(v)
	}
	return filepath.Join(Home(), "workloop.db")
}

// Runs is the root of run/domain filesystem state.
func Runs() string { return filepath.Join(Home(), "runs") }

// Repos is the daemon's per-domain bare mirror root.
func Repos() string { return filepath.Join(Runs(), "repos") }

// RunWorktree is one run's execution worktree.
func RunWorktree(runID string) string { return filepath.Join(Runs(), runID) }

// GoalWorktree is the ephemeral deliver worktree for a goal.
func GoalWorktree(goalID string) string { return filepath.Join(Runs(), "deliver-"+goalID) }

// ScratchDomain is a scratch project's persistent root. The directory key is
// the immutable project ID (not the mutable, lossy human name), so renames and
// delete/recreate cycles cannot inherit another project's tree.
func ScratchDomain(projectID string) string { return filepath.Join(Runs(), "scratch", projectID) }

// ScratchGoal is a scratch goal's durable record directory (work sandbox +
// sub-goals). Project-level inputs/assets live one level up, under
// ScratchDomain, and are shared by every goal of the project.
func ScratchGoal(projectID, goalID string) string {
	return filepath.Join(ScratchDomain(projectID), "goals", goalID)
}

// ScratchGoalWork is the goal's mutable sandbox — the only directory an agent
// writes. materials/ and assets/ inside it are links to pinned project-level
// versions.
func ScratchGoalWork(projectID, goalID string) string {
	return filepath.Join(ScratchGoal(projectID, goalID), "work")
}

// ScratchProjectMaterials is the project's read-only input root. Versions are
// keyed by the resolved source SHA; current is a symlink to the active one.
func ScratchProjectMaterials(projectID string) string {
	return filepath.Join(ScratchDomain(projectID), "materials")
}

// ScratchProjectAssets is the project's durable, promoted asset root.
// versions/<n> are immutable; current is a symlink to the active version.
func ScratchProjectAssets(projectID string) string {
	return filepath.Join(ScratchDomain(projectID), "assets")
}

// Proc is a processor run's scratch directory.
func Proc(runID string) string { return filepath.Join(Runs(), "proc", runID) }

// MaterialsCache is the machine-local cache for a pinned materials source,
// keyed by a hash of (url, ref). Materialization copies from here; the cache
// itself is never a workspace and is never pushed.
func MaterialsCache(key string) string { return filepath.Join(Home(), "materials", key) }

// GoalAgent is the machine-side persistent worktree for a writable run,
// keyed by (goal, agent) or (goal, sub-goal, agent).
func GoalAgent(goalID, subGoalID, agentID string) string {
	if subGoalID != "" {
		return filepath.Join(Runs(), "goal", goalID, "sg", subGoalID, agentID)
	}
	return filepath.Join(Runs(), "goal", goalID, agentID)
}

// Digest is where collected daily-digest articles land.
func Digest() string { return filepath.Join(Home(), "digest") }

// DaemonLog is the daemon's rotated log file.
func DaemonLog() string { return filepath.Join(Home(), "daemon.log") }

// CLILog is the machine-side CLI log.
func CLILog() string { return filepath.Join(Home(), "cli.log") }

// CLIState is the machine identity / last connection state.
func CLIState() string { return filepath.Join(Home(), "workloop-cli-state.json") }

// AgentsConfig is the optional agents.yaml probe override.
func AgentsConfig() string { return filepath.Join(Home(), "agents.yaml") }

// PendingReports holds terminal run reports that could not be delivered.
func PendingReports() string { return filepath.Join(Home(), "pending-reports.json") }

// AgentProfileDir holds a pushed AGENTS.md per agent.
func AgentProfileDir(agentID string) string { return filepath.Join(Home(), "agents", agentID) }

// MachineSkillRoot holds pushed skill packages per agent on the machine.
func MachineSkillRoot(agentID string) string { return filepath.Join(Home(), "skills", agentID) }

// ChatDir is the stable, cwd-keyed chat session directory per agent.
func ChatDir(agentID string) string { return filepath.Join(Home(), "chat", agentID) }

// BinDir holds the `workloop` shim injected into agent PATH.
func BinDir() string { return filepath.Join(Home(), "bin") }

// RepoDir is the machine-side bare repo mirror for a domain. The daemon keeps
// its own copy under Runs/repos; a remote machine has this one.
func RepoDir(projectID string) string { return filepath.Join(Home(), "repos", projectID) }

// HookRuns is the root for hook execution scratch dirs.
func HookRuns() string { return filepath.Join(Runs(), "hooks") }

// HookRunDir is the per-execution working directory of one hook run: the
// script is staged here as `script` and runs with this as cwd. Kept after the
// run for output forensics; safe to prune by age.
func HookRunDir(runID string) string { return filepath.Join(HookRuns(), runID) }

// Layout is a JSON-friendly snapshot of every top-level path, used by the
// `paths` command and the operations docs.
type Layout struct {
	Home           string `json:"home"`
	Database       string `json:"database"`
	Runs           string `json:"runs"`
	Repos          string `json:"repos"`
	Digest         string `json:"digest"`
	DaemonLog      string `json:"daemon_log"`
	CLILog         string `json:"cli_log"`
	CLIState       string `json:"cli_state"`
	AgentsConfig   string `json:"agents_config"`
	PendingReports string `json:"pending_reports"`
	Agents         string `json:"agents"`
	Skills         string `json:"skills"`
	Chat           string `json:"chat"`
	Bin            string `json:"bin"`
	Hooks          string `json:"hooks"`
}

// Current returns the current layout snapshot.
func Current() Layout {
	return Layout{
		Home:           Home(),
		Database:       DB(),
		Runs:           Runs(),
		Repos:          Repos(),
		Digest:         Digest(),
		DaemonLog:      DaemonLog(),
		CLILog:         CLILog(),
		CLIState:       CLIState(),
		AgentsConfig:   AgentsConfig(),
		PendingReports: PendingReports(),
		Agents:         filepath.Join(Home(), "agents"),
		Skills:         filepath.Join(Home(), "skills"),
		Chat:           filepath.Join(Home(), "chat"),
		Bin:            BinDir(),
		Hooks:          HookRuns(),
	}
}

// JSON renders the layout for CLI output.
func (l Layout) JSON() string {
	b, _ := json.MarshalIndent(l, "", "  ")
	return string(b)
}
