package authscope

import (
	"errors"
	"testing"
	"time"
)

func TestMintVerifyAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	token, err := Mint("worker-secret", "agent-1", "chat-1", ScopeSteward, now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	claims, err := Verify("worker-secret", token, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.AgentID != "agent-1" || claims.ChatID != "chat-1" || claims.Scope != ScopeSteward {
		t.Fatalf("claims = %+v", claims)
	}
	if _, err := Mint("worker-secret", "agent-1", "chat-1", "root", now); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("invalid scope: got %v", err)
	}
	if _, err := Verify("worker-secret", token, now.Add(TokenTTL)); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expired token: got %v", err)
	}
	if _, err := Verify("rotated-secret", token, now); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("rotated secret: got %v", err)
	}
	tampered := token + "x"
	if _, err := Verify("worker-secret", tampered, now); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("tampered token: got %v", err)
	}
}

func TestAllows(t *testing.T) {
	cases := []struct {
		agent  string
		scope  string
		method string
		path   string
		want   bool
	}{
		{"steward-1", ScopeSteward, "GET", "/templates", true},
		{"steward-1", ScopeSteward, "GET", "/templates/project/demo", true},
		{"steward-1", ScopeSteward, "GET", "/goals/g1/timeline", true},
		{"steward-1", ScopeSteward, "GET", "/rsi/overview", true},
		{"steward-1", ScopeSteward, "GET", "/agents/a1/acp", false},
		{"steward-1", ScopeSteward, "GET", "/logs", false},
		{"steward-1", ScopeSteward, "DELETE", "/templates/project/demo/applied", true},
		{"steward-1", ScopeSteward, "POST", "/templates/projects/demo/apply", true},
		{"steward-1", ScopeSteward, "POST", "/intake/dispatch", true},
		{"steward-1", ScopeSteward, "POST", "/blueprint-versions/v1/publish", true},
		{"steward-1", ScopeSteward, "PUT", "/agents/a1", true},
		{"steward-1", ScopeSteward, "PATCH", "/domains/d1/acceptance", false},
		{"steward-1", ScopeSteward, "POST", "/runtimes", false},
		{"steward-1", ScopeSteward, "GET", "/settings/platform", false},
		{"steward-1", ScopeSteward, "DELETE", "/hooks/h1", false},
		{"chat-1", ScopeChat, "GET", "/agents/chat-1/history", true},
		{"chat-1", ScopeChat, "HEAD", "/agents/chat-1/history", true},
		{"chat-1", ScopeChat, "GET", "/agents/other/history", false},
		{"chat-1", ScopeChat, "GET", "/agents/chat-1/history/extra", false},
		{"chat-1", ScopeChat, "GET", "/agents/chat-1", false},
		{"chat-1", ScopeChat, "GET", "/templates", false},
		{"chat-1", ScopeChat, "DELETE", "/agents/chat-1/history", false},
		{"chat-1", "unknown", "GET", "/agents/chat-1/history", false},
	}
	for _, c := range cases {
		if got := Allows(c.scope, c.agent, c.method, c.path); got != c.want {
			t.Errorf("Allows(%s, %s, %s, %s) = %v, want %v", c.scope, c.agent, c.method, c.path, got, c.want)
		}
	}
}
