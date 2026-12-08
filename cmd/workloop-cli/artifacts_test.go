package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sinkear/workloop/internal/link"
)

func TestCollectNodeArtifacts(t *testing.T) {
	workdir := t.TempDir()
	write := func(rel string, body []byte) {
		t.Helper()
		p := filepath.Join(workdir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("outputs/topic.md", []byte("# 选题\n"))
	write("outputs/empty.md", nil)
	bin := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff}
	write("outputs/cover.png", bin)

	got, err := collectNodeArtifacts(workdir, []link.RunArtifactSpec{
		{Name: "topic", Path: "outputs/topic.md", MediaType: "text/markdown", Required: true},
		{Name: "cover", Path: "outputs/cover.png", MediaType: "image/png"},
		{Name: "optional", Path: "outputs/missing.json"},
		{Name: "empty", Path: "outputs/empty.md"},
	})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected topic+cover, got %+v", got)
	}
	byName := map[string]link.RunArtifact{}
	for _, a := range got {
		byName[a.Name] = a
	}
	if byName["topic"].Encoding != "utf8" || byName["topic"].Content != "# 选题\n" || byName["topic"].SHA256 == "" {
		t.Fatalf("text artifact wrong: %+v", byName["topic"])
	}
	if byName["cover"].Encoding != "base64" {
		t.Fatalf("binary artifact must be base64: %+v", byName["cover"])
	}
	if raw, _ := base64.StdEncoding.DecodeString(byName["cover"].Content); string(raw) != string(bin) {
		t.Fatalf("binary content round-trip failed")
	}
}

func TestCollectNodeArtifactsRequiredMissing(t *testing.T) {
	workdir := t.TempDir()
	_, err := collectNodeArtifacts(workdir, []link.RunArtifactSpec{
		{Name: "missing", Path: "outputs/nope.md", Required: true},
	})
	if err == nil || !strings.Contains(err.Error(), "missing required artifacts") {
		t.Fatalf("expected missing-required error, got %v", err)
	}

	// Empty required file is missing evidence too.
	p := filepath.Join(workdir, "outputs", "empty.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = collectNodeArtifacts(workdir, []link.RunArtifactSpec{
		{Name: "empty", Path: "outputs/empty.md", Required: true},
	})
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty required artifact must fail, got %v", err)
	}
}

func TestCollectNodeArtifactsRejectsEscapes(t *testing.T) {
	workdir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(workdir, "outputs")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(outDir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workdir, "materials", "case"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "materials", "case", "input.md"), []byte("input"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workdir, "materials", "case", "input.md"), filepath.Join(outDir, "copied.md")); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []link.RunArtifactSpec{
		{Name: "up", Path: "../secret.txt", Required: true},
		{Name: "abs", Path: "/etc/passwd", Required: true},
		{Name: "link", Path: "outputs/escape.txt", Required: true},
		{Name: "materials", Path: "outputs/copied.md", Required: true},
	} {
		if _, err := collectNodeArtifacts(workdir, []link.RunArtifactSpec{spec}); err == nil {
			t.Fatalf("path %q must be rejected", spec.Path)
		}
	}
}

func TestCollectNodeArtifactsSizeCap(t *testing.T) {
	workdir := t.TempDir()
	p := filepath.Join(workdir, "outputs", "big.bin")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, maxInlineArtifact+1), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := collectNodeArtifacts(workdir, []link.RunArtifactSpec{
		{Name: "big", Path: "outputs/big.bin", Required: true},
	})
	if err == nil || !strings.Contains(err.Error(), "inline snapshot cap") {
		t.Fatalf("oversize artifact must fail, got %v", err)
	}
}

// A declared artifact must never resolve into the project-level inputs linked
// into the sandbox (materials/ and assets/). Even if a blueprint sneaks such a
// path in, the runtime refuses it.
func TestCollectNodeArtifactsRejectsInputLinks(t *testing.T) {
	work := t.TempDir()
	for _, name := range []string{"materials", "assets"} {
		in := t.TempDir()
		if err := os.WriteFile(filepath.Join(in, "x.md"), []byte("input"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(in, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := collectNodeArtifacts(work, []link.RunArtifactSpec{
			{Name: name, Path: name + "/x.md", Required: true},
		}); err == nil {
			t.Fatalf("artifact into %s/ must be refused", name)
		}
	}
}
