package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStewardPromptPrefixAddsDeploymentPreset(t *testing.T) {
	t.Setenv(StewardPromptEnv, "")
	t.Setenv(StewardPromptFileEnv, "")
	base := StewardPromptPrefix()
	if !strings.Contains(base, "WorkLoop 平台的总管家") {
		t.Fatalf("platform persona missing: %s", base)
	}

	path := filepath.Join(t.TempDir(), "steward-prompt.md")
	if err := os.WriteFile(path, []byte("部署文件规则 A"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(StewardPromptFileEnv, path)
	t.Setenv(StewardPromptEnv, "环境变量规则 B")
	got := StewardPromptPrefix()
	if !strings.Contains(got, "# 部署预置") ||
		strings.Index(got, "部署文件规则 A") > strings.Index(got, "环境变量规则 B") {
		t.Fatalf("preset order/content wrong:\n%s", got)
	}
}

func TestStewardPromptPrefixToleratesMissingFile(t *testing.T) {
	t.Setenv(StewardPromptFileEnv, filepath.Join(t.TempDir(), "missing.md"))
	t.Setenv(StewardPromptEnv, "仍然生效的预置")
	got := StewardPromptPrefix()
	if !strings.Contains(got, "仍然生效的预置") || !strings.Contains(got, "平台的总管家") {
		t.Fatalf("missing file must not drop the inline preset:\n%s", got)
	}
}
