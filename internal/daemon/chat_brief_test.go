package daemon

import (
	"strings"
	"testing"
)

// TestBuildChatBriefRoutesSkills pins the fix for "the chat agent never looks
// for a loaded skill": the brief must name every selected skill, give its real
// SKILL.md path under the runtime's actual project skills dir, and require the
// model to read the skill BEFORE acting. The old brief only said skills exist
// in a hardcoded .claude/skills/ dir (wrong for hwcloud, which uses
// .agents/skills) and gave no routing rule.
func TestBuildChatBriefRoutesSkills(t *testing.T) {
	skills := []chatSkill{
		{Name: "workloop-vod", Title: "开发者声音", Description: "把开发中发现的问题整理成 问题/背景/诉求 并评论到来源 Issue"},
		{Name: "workloop-chat-create", Title: "对话式创建", Description: "对话式创建任务/团队/智能体/蓝本"},
	}
	got := buildChatBrief("管家", true, skills, ".agents/skills")

	for _, want := range []string{
		"# Skills (check these BEFORE acting)",
		"`workloop-vod`",
		"`workloop-chat-create`",
		"`.agents/skills/workloop-vod/SKILL.md`",
		"`.agents/skills/workloop-chat-create/SKILL.md`",
		"read that skill's SKILL.md first and follow it",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("chat brief must contain %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, ".claude/skills") {
		t.Errorf("chat brief must not hardcode .claude/skills (runtime may be hwcloud):\n%s", got)
	}
}

// TestBuildChatBriefNoSkills: an agent without skills keeps the plain brief
// (no empty skills section, no fake paths).
func TestBuildChatBriefNoSkills(t *testing.T) {
	got := buildChatBrief("worker", false, nil, "")
	if strings.Contains(got, "# Skills") {
		t.Errorf("no skills must render no skills section:\n%s", got)
	}
	if !strings.Contains(got, "# Chat Context") {
		t.Errorf("plain brief must still be present:\n%s", got)
	}
}

// TestStewardBriefRoutesVOD: the steward's AGENTS.md must route 提 Issue
// intents to workloop-vod first, and say a chat cannot post (draft only), so
// the model does not fall through to a raw "workloop issue" invocation or
// claim a comment was published.
func TestStewardBriefRoutesVOD(t *testing.T) {
	got := stewardChatBriefAppendix()
	for _, want := range []string{
		"Skill routing (do this first)",
		"`workloop-vod`",
		"`workloop-chat-create`",
		"`workloop-skill-sync`",
		"提个 Issue",
		"never claim it was posted",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("steward brief must contain %q, got:\n%s", want, got)
		}
	}
}
