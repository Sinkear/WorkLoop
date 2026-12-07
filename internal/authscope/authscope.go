package authscope

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Chat tokens are scoped credentials for the agent CLI used from the chat
// surface. They are signed with the daemon's worker token, so a remote chat
// no longer needs the full worker token in its environment. Verification is
// stateless; rotating the worker token invalidates outstanding chat tokens.
const (
	TokenPrefix = "wls1."
	// TokenTTL covers a long-running chat session without keeping a stale
	// credential forever. A chat opened after expiry gets a fresh token.
	TokenTTL = 24 * time.Hour

	// ScopeSteward is the platform-operations surface used by the steward's
	// `workloop` CLI. ScopeChat is deliberately read-only: a normal chat agent
	// may pull its own run history but must not mutate platform state.
	ScopeSteward = "steward"
	ScopeChat    = "chat"
)

var (
	ErrInvalidToken = errors.New("invalid chat token")
	ErrExpiredToken = errors.New("chat token expired")
)

// Claims identify the chat that owns a scoped token.
type Claims struct {
	AgentID   string `json:"agent_id"`
	ChatID    string `json:"chat_id"`
	Scope     string `json:"scope"`
	ExpiresAt int64  `json:"exp"`
}

// Mint creates a signed token for one chat and one capability scope. secret is
// the daemon's worker token; an empty secret means the deployment has no HTTP
// auth and needs no scoped token.
func Mint(secret, agentID, chatID, scope string, now time.Time) (string, error) {
	secret = strings.TrimSpace(secret)
	agentID = strings.TrimSpace(agentID)
	chatID = strings.TrimSpace(chatID)
	scope = strings.TrimSpace(scope)
	if secret == "" || agentID == "" || chatID == "" || !validScope(scope) {
		return "", ErrInvalidToken
	}
	payload, err := json.Marshal(Claims{
		AgentID:   agentID,
		ChatID:    chatID,
		Scope:     scope,
		ExpiresAt: now.Add(TokenTTL).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("marshal chat token: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return TokenPrefix + encoded + "." + signature, nil
}

// Verify checks the signature and expiry. The returned claims are suitable
// for auditing; authorization is a separate Allows call.
func Verify(secret, token string, now time.Time) (Claims, error) {
	var claims Claims
	secret = strings.TrimSpace(secret)
	token = strings.TrimSpace(token)
	if secret == "" || !strings.HasPrefix(token, TokenPrefix) {
		return claims, ErrInvalidToken
	}
	body := strings.TrimPrefix(token, TokenPrefix)
	encoded, signature, ok := strings.Cut(body, ".")
	if !ok || encoded == "" || signature == "" {
		return claims, ErrInvalidToken
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return claims, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return claims, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return Claims{}, ErrInvalidToken
	}
	if claims.AgentID == "" || claims.ChatID == "" || !validScope(claims.Scope) {
		return Claims{}, ErrInvalidToken
	}
	if now.Unix() >= claims.ExpiresAt {
		return Claims{}, ErrExpiredToken
	}
	return claims, nil
}

func validScope(scope string) bool {
	return scope == ScopeSteward || scope == ScopeChat
}

// Allows enforces the capability scope. The steward may use the platform
// operations exposed by the `workloop` CLI; a normal chat agent may only read
// its own run history. Settings, run dispatch, machine/runtime administration,
// hooks, logs and the ACP websocket stay behind the full worker token.
func Allows(scope, agentID, method, path string) bool {
	path = strings.TrimSpace(path)
	if path == "" || path[0] != '/' {
		return false
	}
	if strings.HasSuffix(path, "/") && path != "/" {
		path = strings.TrimSuffix(path, "/")
	}
	switch scope {
	case ScopeChat:
		return chatAllows(agentID, method, path)
	case ScopeSteward:
		// continue below
	default:
		return false
	}
	switch method {
	case "GET", "HEAD":
		if path == "/healthz" {
			return true
		}
		for _, root := range []string{
			"/agents", "/goals", "/squads", "/schedules", "/domains", "/skills",
			"/blueprints", "/blueprint-versions", "/templates", "/rsi",
			"/workflows", "/machines",
		} {
			if underRoot(path, root) {
				// The web chat itself upgrades over this route; a chat
				// credential must not be able to spawn a second chat.
				return !(root == "/agents" && strings.HasSuffix(path, "/acp"))
			}
		}
		return false
	case "POST":
		if path == "/intake/dispatch" || path == "/templates/refresh" {
			return true
		}
		return adminRoot(path)
	case "PUT", "DELETE":
		return adminRoot(path)
	case "PATCH":
		// The CLI does not need PATCH; keep it out of the scoped surface.
		return false
	default:
		return false
	}
}

// chatAllows is the least-privilege surface for a non-steward chat: only the
// agent-history read used by `workloop agent history`.
func chatAllows(agentID, method, path string) bool {
	if method != "GET" && method != "HEAD" {
		return false
	}
	agentID = strings.TrimSpace(agentID)
	return agentID != "" && path == "/agents/"+agentID+"/history"
}

func adminRoot(path string) bool {
	for _, root := range []string{
		"/goals", "/agents", "/squads", "/schedules", "/domains", "/skills",
		"/blueprints", "/blueprint-versions", "/templates",
	} {
		if underRoot(path, root) {
			return true
		}
	}
	return false
}

func underRoot(path, root string) bool {
	return path == root || (strings.HasPrefix(path, root) && len(path) > len(root) && path[len(root)] == '/')
}
