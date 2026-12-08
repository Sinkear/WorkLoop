package handler

import "testing"

func TestSafeArtifactContentType(t *testing.T) {
	cases := []struct{ media, want string }{
		{"text/markdown", "text/plain; charset=utf-8"},
		{"application/json", "text/plain; charset=utf-8"},
		{"image/png", "image/png"},
		{"image/svg+xml", "application/octet-stream"},
		{"text/html", "text/plain; charset=utf-8"},
		{"application/zip", "application/octet-stream"},
	}
	for _, c := range cases {
		if got := safeArtifactContentType(c.media, false); got != c.want {
			t.Fatalf("%q: got %q, want %q", c.media, got, c.want)
		}
	}
	if got := safeArtifactContentType("image/png", true); got != "application/octet-stream" {
		t.Fatalf("download must force octet-stream, got %q", got)
	}
}
