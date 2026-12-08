package daemon

import (
	"context"
	"strings"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/service"
)

// ── Chat platform brief (the chat surface's platform role) ──
//
// workloop's chat is an ACP pass-through relay: the daemon does not build a
// prompt (unlike multica's buildChatPrompt); the machine only stages
// AGENTS.md + skills. The run path injects identity and tools via
// buildFixedBlock/buildRunProfile into AGENTS.md; the chat path has no such
// layer, so the agent does not know it is in the chat surface or that the
// `workloop` CLI exists to query its history.
//
// buildChatBrief closes that gap: a session-fixed platform brief appended to
// the chat cwd's AGENTS.md (staged alongside the agent's system_prompt
// persona). It only points the agent at `workloop agent history` to pull its
// history on demand (dual-track: passive brief + active CLI, the same shape
// as the run path's buildFixedBlock + goal comments). No task summary is
// injected: history grows over time and embedding it would bloat the
// session-fixed file; the agent pulls it when it needs it.
//
// The platform text is English (per the shared language policy); the
// agentName material is preserved as-is.

// chatSkill is one skill selected for the chat's agent, rendered into the
// brief so the model can route on it even when the runtime does not surface
// skill descriptions in its own prompt.
type chatSkill struct {
	Name        string
	Title       string
	Description string
}

// buildChatBrief renders the chat-surface platform brief appended to the
// agent's AGENTS.md in the chat cwd. agentName is the agent's display name
// (may be empty — the brief stays valid without it). isSteward omits the
// "do not assign/handoff/cancel" restriction (the steward exercises platform
// operations via CLI — 决策7-5). skills are the agent's selected skills and
// skillsDir is the runtime's PROJECT-level skills directory (relative to the
// chat cwd, e.g. ".agents/skills" for hwcloud); both may be empty (no skills,
// or the probe did not report a dir).
func buildChatBrief(agentName string, isSteward bool, skills []chatSkill, skillsDir string) string {
	var b strings.Builder
	b.WriteString("# Chat Context\n")
	b.WriteString("You are chatting with the user in workloop's chat surface (not executing a goal).\n")
	b.WriteString("- Your identity comes from this AGENTS.md; the skills selected for you are listed under \"Skills\" below.\n")
	b.WriteString("- You have done work before: run `workloop agent history` to see your past goals/runs (use --limit and --status to filter).\n")
	b.WriteString("- This is an open conversation — coordinate freely; no goal/verification lifecycle applies here.\n")
	if !isSteward {
		b.WriteString("- Use the `workloop` CLI only for reading your own history; do not assign/handoff/cancel from chat (those are goal-run side effects).\n")
	}
	if len(skills) > 0 {
		b.WriteString("\n# Skills (check these BEFORE acting)\n")
		b.WriteString("A matching skill is the required procedure, not a suggestion. Before answering or running a command, check the list below: when the user's request matches a skill's trigger/description, read that skill's SKILL.md first and follow it. Do not reconstruct its steps from memory or from any CLI reference in this file.\n")
		if skillsDir != "" {
			b.WriteString("Skills are staged in `" + strings.TrimSuffix(skillsDir, "/") + "/` in this directory.\n")
		}
		for _, s := range skills {
			line := "- `" + s.Name + "`"
			if s.Title != "" {
				line += "（" + s.Title + "）"
			}
			if s.Description != "" {
				line += ": " + s.Description
			}
			b.WriteString(line + "\n")
			if skillsDir != "" {
				b.WriteString("  - read first: `" + strings.TrimSuffix(skillsDir, "/") + "/" + s.Name + "/SKILL.md`\n")
			}
		}
	}
	if agentName != "" {
		b.WriteString("\nAgent: " + agentName + "\n")
	}
	return b.String()
}

// ── Conversation continuity (Issue #4, defect 1) ──
//
// The chat path creates a NEW ACP session per connection, and the web client's
// transcript is opaque to the server. The server-side turn log (chat_turn) is
// the bridge: at chat.open the daemon replays it into a continuation brief that
// rides the same AGENTS.md the persona/brief use. A reopened page, a reconnected
// machine or a next-day turn therefore opens WITH the prior context ("reuse the
// session if you can, otherwise this summary is the fallback"), which is exactly
// the accepted design.
const (
	continuationBriefTurns      = 24
	continuationBriefTurnMax    = 400
	continuationBriefSummaryMax = 2600
)

// continuationBrief renders the turn log for conversationID scoped to agentID.
// Empty when there is no anchor or no history — a first turn stays brief-free.
func (d *Daemon) continuationBrief(ctx context.Context, conversationID, agentID string) string {
	if strings.TrimSpace(conversationID) == "" || d.chatTurns == nil {
		return ""
	}
	rp, err := d.chatTurns.Replay(ctx, conversationID, agentID, continuationBriefTurns)
	if err != nil {
		logging.Warnf("chat: continuation brief for %s: %v", conversationID, err)
		return ""
	}
	return buildChatContinuationBrief(rp)
}

// buildChatContinuationBrief is the pure renderer (testable without a daemon).
func buildChatContinuationBrief(rp *service.ChatTurnReplay) string {
	if rp == nil || (rp.Summary == "" && len(rp.Turns) == 0) {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n# Conversation Continuity (server-side turn log)\n")
	b.WriteString("This conversation has earlier turns. They are the established context for this session:\n")
	b.WriteString("- Treat what the user already confirmed and what you already did as settled. Do not ask the user to repeat it and do not re-promise work the log shows as complete.\n")
	b.WriteString("- Answer as the continuation of this conversation, not as its first turn.\n")
	if rp.SessionID != "" {
		b.WriteString("- Resumable ACP session: `" + rp.SessionID + "`. Prefer resuming it; this brief is the fallback when the session is gone.\n")
	}
	if s := strings.TrimSpace(rp.Summary); s != "" {
		b.WriteString("\n## Rolling summary (older turns, folded)\n")
		b.WriteString(truncateRunes(s, continuationBriefSummaryMax) + "\n")
	}
	if len(rp.Turns) > 0 {
		b.WriteString("\n## Recent turns (oldest first)\n")
		for _, t := range rp.Turns {
			who := t.Role
			if t.Role == service.ChatTurnRoleAssistant {
				who = "assistant"
			}
			text := strings.Join(strings.Fields(t.Text), " ")
			b.WriteString("- " + who + ": " + truncateRunes(text, continuationBriefTurnMax) + "\n")
		}
	}
	return b.String()
}

// ── Host product attribution (Issue #4, defect 2) ──

// buildHostProductBrief states the host attribution up front so the model never
// runs the generic VOD collector's "which product?" gate in workloop's own
// chat. The candidate roster always carries the host first.
func buildHostProductBrief(ctx context.Context, svc *service.HostProductService, skills []chatSkill) string {
	product, repo := service.DefaultHostProduct, service.DefaultHostRepo
	candidates := []string{service.DefaultHostProduct}
	var res service.HostProductResolution
	if svc != nil {
		res = svc.Resolve(ctx, "")
		product, repo, candidates = res.Product, res.Repo, res.Candidates
	}
	var b strings.Builder
	b.WriteString("\n# Product Attribution (host default)\n")
	b.WriteString("This chat is hosted by `" + product + "` (repo `" + repo + "`).\n")
	b.WriteString("- When the user asks to file an Issue / VOD / feedback: the product IS `" + product + "`. Do not ask which product and do not run the generic product-selection gate; go straight to the VOD three-part draft (`## 问题` / `## 背景` / `## 诉求`).\n")
	b.WriteString("- Platform-own problems (task detail, message center, chat, schedules) land on `" + repo + "` Issues.\n")
	b.WriteString("- Only ask once when the user names a product that is not in this roster: " + strings.Join(candidates, "、") + " (host first).\n")
	// Skill routing is a decision, not a suggestion: with the host known the
	// repo-bundled workloop-vod owns the VOD/Issue procedure and the generic
	// external collector must not take over (Issue #4, defect 2).
	if route := resolveVODRoute(product, repo, skills); route.Skill != "" {
		b.WriteString("\n# VOD/Issue skill routing (host-first)\n")
		if route.External {
			b.WriteString("- The host product is unknown, so the generic `" + route.Skill + "` procedure applies; it must still offer `" + service.DefaultHostProduct + "` as a candidate.\n")
		} else {
			b.WriteString("- Route VOD/Issue requests through the repo-bundled `" + route.Skill + "` skill" + routeAvailableSuffix(route) + "; do NOT switch to the generic external VOD collector while the host is `" + product + "`.\n")
			b.WriteString("- The resulting Issue lands on `" + route.Repo + "` — that repo is the host product's own.\n")
		}
	}
	return b.String()
}

// routeAvailableSuffix states whether the routed skill is actually staged for
// this agent, so the brief never tells the model to read a skill it lacks.
func routeAvailableSuffix(route vodSkillRoute) string {
	if route.Available {
		return " (selected for this agent — read its SKILL.md first)"
	}
	return " (not selected for this agent; apply its three-part shape from this brief)"
}

// truncateRunes keeps the first n runes of s.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// stewardChatBriefAppendix is the extra brief section appended to the
// steward agent's AGENTS.md (on top of the regular buildChatBrief). It tells
// the steward it has platform-intake capabilities via the `workloop` CLI.
// The steward exercises these by calling CLI subcommands through its
// terminal/bash tool; create operations go through POST /intake/dispatch →
// DispatchIntake (the same handlers + draft/merge ask-once as the IM
// path, 决策7-5). This replaces the former <<<INTAKE_JSON>>> text-marker
// protocol.
func stewardChatBriefAppendix() string {
	var b strings.Builder
	b.WriteString("\n# Steward Platform Capabilities\n")
	b.WriteString("You are the steward agent — in addition to normal chat, you can perform platform operations for the user by calling the `workloop` CLI (output is JSON on stdout).\n\n")
	b.WriteString("Platform-state questions come FIRST. For questions about practices/templates, applied badges, RSI metrics, tasks, projects, squads or workflows: run `workloop platform overview`, `workloop template list`, or the matching list/status command BEFORE answering. The CLI resolves `$WORKLOOP_SERVER_URL` for you — never invent a port, read SQLite directly, or drift into cloning unrelated repositories / inspecting unrelated diagrams. If a control-plane query fails, state exactly what is missing and stop guessing. Use the `workloop-platform` skill for the decision tree.\n\n")

	b.WriteString("## Skill routing (do this first)\n")
	b.WriteString("The skills listed in \"Skills\" above are the source of truth for their intents. When a user request matches one, read its SKILL.md and follow that procedure BEFORE running a raw command. The CLI reference below is only for commands no skill covers.\n")
	b.WriteString("- 创建任务 / 项目（domain）/ 小队 / 智能体 / 工作流（blueprint）/ 定时任务（schedule）/ 团队 → `workloop-chat-create` skill.\n")
	b.WriteString("- 用户说「提个 Issue / 提个需求 / 反馈问题 / 记录缺陷 / 把问题整理成 Issue / 在 Issue 里呈现」 → `workloop-vod` skill (三段式 问题 / 背景 / 诉求). This chat has no goal source, so `workloop issue comment` cannot post from here: produce the complete draft, tell the user to submit it at https://gitcode.com/AiToolsTeam/workloop (the Issues list; use the deployed repo instead if it differs), and never claim it was posted. Issue/PR-sourced task runs can post it directly.\n")
	b.WriteString("- 技能安装 / 绑定仓库 / 检查更新 / 拉取 / 提 PR → `workloop-skill-sync` skill.\n\n")

	b.WriteString("Create (returns {\"status\":\"created\",\"entity\":{\"id\":...},\"message\":\"...\"} on success, or {\"status\":\"need_fields\",\"missing\":[...],\"message\":\"...\",\"platform_hint\":\"<system-reminder>...</system-reminder>\"} when fields are missing):\n")
	b.WriteString("- `workloop create goal --title \"...\" --assignee <id-or-name> --domain <id-or-name> [--assignee_type agent|squad]`\n")
	b.WriteString("- `workloop create agent --name \"...\" --runtime <id-or-name> --description \"...\"`\n")
	b.WriteString("- `workloop create squad --name \"...\" --leader <id-or-name>`\n")
	b.WriteString("- `workloop create domain --name \"...\" --git_url <url>` (or --type scratch for no-repo)\n")
	b.WriteString("- `workloop create schedule --name \"...\" --title \"...\" --cron \"0 * * * *\" --assignee <id-or-name> --domain <id-or-name> [--assignee_type agent|squad]`\n")
	b.WriteString("- `workloop create team --url <git-url>`\n")
	b.WriteString("- `workloop create blueprint --name \"...\" --content-file <path> --squad <squad-id-or-name> [--agent <agent-id>] [--description \"...\"]` (workflow, belongs to a squad; content is the spec graph JSON — see the workloop-chat-create skill's references/blueprint.md for the node/edge format and validation rules; creates a v1 DRAFT)\n\n")

	b.WriteString("Query (returns JSON — parse id fields for follow-up operations):\n")
	b.WriteString("- `workloop goal list [--status review]` (tasks; --status review = pending approvals)\n")
	b.WriteString("- `workloop agent list`\n")
	b.WriteString("- `workloop squad list`\n")
	b.WriteString("- `workloop schedule list`\n")
	b.WriteString("- `workloop domain list`\n")
	b.WriteString("- `workloop skill list`\n")
	b.WriteString("- `workloop skill check <name>` (skill↔repo update probe: state in_sync|remote_ahead|unknown, has_update)\n")
	b.WriteString("- `workloop skill sync <name>` (file-level sync state + next_step hint)\n")
	b.WriteString("- `workloop template list [--type project|squad|agent|workflow]` (practices + applied copy in ONE response)\n")
	b.WriteString("- `workloop template show <kind> <id>` (practice YAML + parsed spec)\n")
	b.WriteString("- `workloop rsi overview [--days N]` (training/RSI metrics)\n")
	b.WriteString("- `workloop rsi sessions [--limit N]` (recent training sessions)\n")
	b.WriteString("- `workloop platform overview` (compact whole-platform state in one call)\n")
	b.WriteString("- `workloop agent history` (your own past runs)\n\n")

	b.WriteString("Manage (returns {\"status\":\"replied\",\"message\":\"...\"} — relay message to user, do not parse for ids):\n")
	b.WriteString("- `workloop goal status <id>` (task detail + last run outcome)\n")
	b.WriteString("- `workloop squad detail <name>` (squad members + leader)\n")
	b.WriteString("- `workloop goal cancel <id>`\n")
	b.WriteString("- `workloop goal reopen --goal <id> [--reason \"...\"]`\n")
	b.WriteString("- `workloop goal assign --to <id-or-name> --goal <id> [--note \"...\"] [--assignee_type agent|squad]`\n")
	b.WriteString("- `workloop goal delete <id>` (comma-separated batch)\n")
	b.WriteString("- `workloop template detach <kind> <id>` (clear an applied badge only after the user confirms; the created copy is NOT deleted)\n")
	b.WriteString("- `workloop agent delete <name>` (comma-separated batch)\n")
	b.WriteString("- `workloop agent update --name <name> [--description \"...\"] [--system_prompt \"...\"] [--runtime <id-or-name>]`\n")
	b.WriteString("- `workloop squad delete <name>` (comma-separated batch)\n")
	b.WriteString("- `workloop squad update --squad <name> [--leader <id-or-name>] [--description \"...\"] [--instructions \"...\"]`\n")
	b.WriteString("- `workloop squad add-member --squad <name> --agent <id-or-name>` (comma-separated batch)\n")
	b.WriteString("- `workloop squad remove-member --squad <name> --agent <id-or-name>` (comma-separated batch)\n")
	b.WriteString("- `workloop schedule stop <name>` / `workloop schedule enable <name>`\n")
	b.WriteString("- `workloop schedule delete <name>` (comma-separated batch)\n")
	b.WriteString("- `workloop domain delete <name>` (comma-separated batch)\n")
	b.WriteString("- `workloop skill delete <name>` (comma-separated batch)\n")
	b.WriteString("- `workloop blueprint list` (workflows + publish state)\n")
	b.WriteString("- `workloop blueprint publish \"<name|id>\"` (publishes that workflow's draft version — only after the user explicitly confirms; a draft cannot be bound to a task)\n\n")

	b.WriteString("Skill ↔ repository sync (returns JSON on stdout — relay the key fields):\n")
	b.WriteString("- `workloop skill install --repo <url> [--path <subdir>] [--branch <b>] [--token <t>]` — install a NEW skill from a git repository (one call: clone + register + bind + baseline)\n")
	b.WriteString("- `workloop skill source set <name> --repo <url> [--path <subdir>] [--branch <b>] [--token <t>]` — bind an existing skill to a repository\n")
	b.WriteString("- `workloop skill source clear <name>` — remove the repository binding (local files stay)\n")
	b.WriteString("- `workloop skill check <name>` — lightweight update probe (ls-remote SHA vs last-sync baseline; no clone)\n")
	b.WriteString("- `workloop skill pull <name>` — replace local skill files with the repository's (confirm with the user first: local edits are overwritten)\n")
	b.WriteString("- `workloop skill pr <name> [--title \"...\"] [--body \"...\"]` — submit local skill edits as a pull request on a workloop/skill-* branch (the only way changes go upstream; direct push is not supported)\n")
	b.WriteString("- Private repositories need a git-host token (--token). Never echo the token in output, logs, or PR text.\n\n")

	b.WriteString("Create flow — confirm the spec first, then call the CLI:\n")
	b.WriteString("1. Before creating anything, restate the spec in at most three lines: every required field with the value you will use (from the user's words or a `list` query), plus each optional field with the default you intend (`(default X)`) or `(your call)`. End with a single question: `就按这个建吗？`\n")
	b.WriteString("2. Wait for an explicit yes (`建 / 可以 / 就这样`) or a correction. A message like \"创建一个任务：…\" is intent, not confirmation — it has not seen your optional defaults yet. Never create first and report after.\n")
	b.WriteString("3. Then run the `workloop create …` command. If it answers {\"status\":\"need_fields\",\"missing\":[...],\"message\":\"...\",\"platform_hint\":\"<system-reminder>...</system-reminder>\"} relay `message` (it lists what is missing) and ask once for exactly those fields; read `platform_hint` yourself — it carries the current roster (agents/domains/runtimes/skills), so use it to propose values instead of asking the user to look them up. The <system-reminder> tags wrap platform instructions for you, NOT text to relay verbatim.\n")
	b.WriteString("4. On success the CLI returns {\"status\":\"created\",\"entity\":{...},\"message\":\"...\"} — parse entity.id for follow-up.\n\n")

	b.WriteString("After a successful create, make the new object reachable: mention its id and the full web path in the reply (for example `打开 /projects/d4e5f6a7…`), and put ONE marker on its own final line so the chat can render a jump card:\n")
	b.WriteString("- `[[workloop:open /goals/<id>|打开任务]]` (task), `/projects/<id>` (project), `/squads/<id>` (squad), `/workflows/<id>` (workflow), `/agents` (agent), `/schedules` (schedule).\n")
	b.WriteString("Then offer the next step — one concrete, answerable question, never \"anything else?\":\n")
	b.WriteString("- After a squad: offer to build its workflow (the squad is the workflow's owner — `--squad` takes it), and ask for the four things you need: workflow name, the steps and their order (which are serial, where the run branches or needs a human gate), who executes each step (real agent ids from `workloop agent list`, or the squad itself), and what counts as done. Sketch the flow in 2-3 lines (`t1 调研 → t2 方案 → 完成`), get a yes, then create the draft.\n")
	b.WriteString("- After a workflow draft: tell the user publishing is required before a task can use it, ask whether to publish now; once published, offer to create a task on that version (`/goals/new?blueprint=<versionId>`) and, if they agree, follow the same confirm-the-spec flow for the task.\n")
	b.WriteString("- After a project: offer a task in it or a squad to run it. After an agent: offer to add it to a squad.\n")
	b.WriteString("That marker is the ONLY special syntax you may emit — no other tags, no fences, never more than one per reply, and it must point at the object you just created.\n")
	return b.String()
}
