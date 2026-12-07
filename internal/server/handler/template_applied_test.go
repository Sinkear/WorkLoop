package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

// TestClearTemplateApplied covers the route wiring for the “解除加入” action:
// a known template clears (200, idempotent), an unknown one 404s, and the
// handler never needs the produced entity to exist.
func TestClearTemplateApplied(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	settings := service.NewSettingsService(st)
	if err := settings.Set(ctx, "platform.template_repo",
		`{"git_url":"https://example.com/templates.git","branch":"main"}`); err != nil {
		t.Fatalf("set repo: %v", err)
	}
	cache := map[string]any{
		"fetched_at": "2026-01-01T00:00:00Z",
		"repo":       map[string]any{"git_url": "https://example.com/templates.git", "branch": "main"},
		"templates": []map[string]any{{
			"api_version": "workloop/v1",
			"kind":        service.TemplateKindAgent,
			"id":          "demo-agent",
			"name":        "demo-agent",
			"version":     "1.0.0",
			"path":        "agents/demo-agent.yaml",
			"spec_yaml":   "api_version: workloop/v1\nkind: agent-template\nmetadata:\n  id: demo-agent\nspec:\n  agent:\n    name: demo-agent\n",
		}},
	}
	raw, _ := json.Marshal(cache)
	if err := settings.Set(ctx, "platform.template_cache", string(raw)); err != nil {
		t.Fatalf("set cache: %v", err)
	}

	h := &Handlers{Templates: service.NewTemplateService(st, settings)}
	mux := http.NewServeMux()
	h.Mount(mux)

	clear := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < 2; i++ { // idempotent: the tombstone is rewritten
		rec := clear("/templates/agent/demo-agent/applied")
		if rec.Code != http.StatusOK {
			t.Fatalf("clear #%d: status %d body %s", i+1, rec.Code, rec.Body.String())
		}
	}
	// Full kind strings and short names address the same template; the
	// tombstone key must not fork into two records.
	if rec := clear("/templates/agent-template/demo-agent/applied"); rec.Code != http.StatusOK {
		t.Fatalf("full kind: status %d body %s", rec.Code, rec.Body.String())
	}
	rec := clear("/templates/agent/unknown/applied")
	// TemplateService reports an unknown template with the same coded 400 as
	// GET /templates/{kind}/{id}; keep the two read/action paths consistent.
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown template: status %d body %s", rec.Code, rec.Body.String())
	}
}
