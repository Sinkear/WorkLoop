// Declared node artifacts: validate + freeze the outputs a compiled task owes.
//
// A blueprint task declares (name, path, media_type, required). On a
// completed run the executor reads each declared file from the workdir:
//   - required + missing/empty  → the run FAILS (missing evidence is not success)
//   - optional + missing        → skipped
//   - present                   → hashed + uploaded as an immutable snapshot
//
// Only declared paths are collected; everything else in the workspace stays
// free-form. Content is capped so the terminal report cannot balloon.
package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Sinkear/workloop/internal/link"
)

// maxInlineArtifact bounds one snapshot. Text and small binaries both fit;
// anything larger must be split by the workflow author instead of bloating
// the run report (blob transfer is a later phase).
const maxInlineArtifact = 1 << 20 // 1 MiB

// maxTotalArtifacts bounds one run's upload (raw bytes) so a task declaring
// many large outputs cannot blow up the terminal report.
const maxTotalArtifacts = 8 << 20 // 8 MiB

func collectNodeArtifacts(workdir string, specs []link.RunArtifactSpec) ([]link.RunArtifact, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	root, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		root = filepath.Clean(workdir)
	}
	var out []link.RunArtifact
	var missing []string
	var total int64
	for _, spec := range specs {
		rel := strings.TrimSpace(spec.Path)
		clean := path.Clean(rel)
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("artifact %q has an invalid path %q", spec.Name, spec.Path)
		}
		target := filepath.Join(workdir, filepath.FromSlash(clean))
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			if os.IsNotExist(err) {
				if spec.Required {
					missing = append(missing, clean)
				}
				continue
			}
			return nil, fmt.Errorf("artifact %q: %w", spec.Name, err)
		}
		if real != root && !strings.HasPrefix(real, root+string(os.PathSeparator)) {
			return nil, fmt.Errorf("artifact %q resolves outside the workspace", spec.Name)
		}
		// materials/ and assets/ are links to project-level, pinned versions.
		// They are inputs (assets are promoted by humans), never node outputs.
		for _, name := range []string{"materials", "assets"} {
			inputRoot, lerr := filepath.EvalSymlinks(filepath.Join(root, name))
			if lerr != nil {
				continue
			}
			if real == inputRoot || strings.HasPrefix(real, inputRoot+string(os.PathSeparator)) {
				return nil, fmt.Errorf("artifact %q resolves into the read-only %s/ tree", spec.Name, name)
			}
		}
		info, err := os.Stat(real)
		if err != nil {
			return nil, fmt.Errorf("artifact %q: %w", spec.Name, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("artifact %q is a directory (%s)", spec.Name, clean)
		}
		data, err := os.ReadFile(real)
		if err != nil {
			return nil, fmt.Errorf("artifact %q: %w", spec.Name, err)
		}
		if len(data) == 0 {
			if spec.Required {
				missing = append(missing, clean+" (empty)")
			}
			continue
		}
		if len(data) > maxInlineArtifact {
			return nil, fmt.Errorf("artifact %q is %d bytes; the inline snapshot cap is %d", spec.Name, len(data), maxInlineArtifact)
		}
		total += int64(len(data))
		if total > maxTotalArtifacts {
			return nil, fmt.Errorf("declared artifacts exceed the %d-byte per-run cap", maxTotalArtifacts)
		}
		sum := sha256.Sum256(data)
		artifact := link.RunArtifact{
			Name:      spec.Name,
			Path:      clean,
			MediaType: artifactMediaType(spec.MediaType, clean),
			Required:  spec.Required,
			Size:      int64(len(data)),
			SHA256:    hex.EncodeToString(sum[:]),
		}
		if isTextArtifact(data) {
			artifact.Encoding = "utf8"
			artifact.Content = string(data)
		} else {
			artifact.Encoding = "base64"
			artifact.Content = base64.StdEncoding.EncodeToString(data)
		}
		out = append(out, artifact)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required artifacts: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func artifactMediaType(declared, rel string) string {
	if strings.TrimSpace(declared) != "" {
		return strings.TrimSpace(declared)
	}
	if mt := mime.TypeByExtension(filepath.Ext(rel)); mt != "" {
		return mt
	}
	return "application/octet-stream"
}

// isTextArtifact accepts valid UTF-8 without NUL; binaries go base64.
func isTextArtifact(data []byte) bool {
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return utf8.Valid(data)
}
