package service

import (
	"os"
	"strings"

	"github.com/Sinkear/workloop/internal/logging"
)

const (
	// StewardPromptEnv injects deployment-specific steward instructions.
	StewardPromptEnv = "WORKLOOP_STEWARD_PROMPT"
	// StewardPromptFileEnv points at a file with the same content. The file is
	// read when a chat opens, so updating it takes effect on the next chat
	// without rewriting the database or replacing the binary.
	StewardPromptFileEnv = "WORKLOOP_STEWARD_PROMPT_FILE"
)

// StewardPromptPrefix is the platform-owned steward identity plus the optional
// deployment preset. Ordering is intentional:
//
//	platform persona → deployment preset → user DB system_prompt → chat brief
//
// The machine stages the user DB prompt after this prefix and the daemon stages
// the chat brief after both, so neither a binary upgrade nor a template swap
// needs to mutate the user's database.
func StewardPromptPrefix() string {
	parts := []string{strings.TrimSpace(StewardSystemPrompt)}
	preset := strings.TrimSpace(readStewardPreset())
	if preset != "" {
		parts = append(parts, "# 部署预置（Deployment Preset）\n"+preset)
	}
	return strings.Join(parts, "\n\n")
}

func readStewardPreset() string {
	var parts []string
	if path := strings.TrimSpace(os.Getenv(StewardPromptFileEnv)); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			logging.Warnf("steward prompt preset: read %s: %v", path, err)
		} else if text := strings.TrimSpace(string(data)); text != "" {
			parts = append(parts, text)
		}
	}
	if text := strings.TrimSpace(os.Getenv(StewardPromptEnv)); text != "" {
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n")
}
