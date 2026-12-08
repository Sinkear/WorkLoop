package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Sinkear/workloop/internal/store"
)

// Host product attribution (Issue #4, defect 2).
//
// The chat surface belongs to the host product: this daemon IS workloop, so a
// bug report, VOD or Issue raised from workloop's own chat defaults to workloop
// (repo AiToolsTeam/workloop) instead of running the generic VOD collector's
// "which product is this?" gate, whose candidate roster historically did not
// even contain workloop.
const (
	DefaultHostProduct = "workloop"
	DefaultHostRepo    = "AiToolsTeam/workloop"

	// Settings keys that let a deployment override the host identity without
	// a code change; both are read through app_settings.
	settingHostProduct = "platform.host_product"
	settingHostRepos   = "platform.host_product_repos"
)

// HostProductResolution is the attribution decision for one chat turn.
type HostProductResolution struct {
	Product    string   `json:"product"`
	Repo       string   `json:"repo,omitempty"`
	Ask        bool     `json:"ask"`
	Reason     string   `json:"reason"`
	Candidates []string `json:"candidates"`
}

// HostProductService resolves the host product for the chat surface.
type HostProductService struct {
	st    *store.Store
	setts *SettingsService
}

func NewHostProductService(st *store.Store) *HostProductService {
	return &HostProductService{st: st, setts: NewSettingsService(st)}
}

// host reads the configured host atomically (product + repo). The repo list is
// a JSON array aligned by product name; a missing entry falls back to the
// default repo.
func (s *HostProductService) host(ctx context.Context) (string, string) {
	product := DefaultHostProduct
	repo := DefaultHostRepo
	if v, err := s.setts.Get(ctx, settingHostProduct); err == nil && strings.TrimSpace(v) != "" {
		product = strings.TrimSpace(v)
	}
	var repos map[string]string
	if v, err := s.setts.Get(ctx, settingHostRepos); err == nil && strings.TrimSpace(v) != "" {
		_ = json.Unmarshal([]byte(v), &repos)
	}
	if r, ok := repos[product]; ok && strings.TrimSpace(r) != "" {
		repo = strings.TrimSpace(r)
	}
	return product, repo
}

// Candidates returns the product roster with the host ALWAYS first — the
// regression this Issue fixes was a roster that omitted workloop entirely.
func (s *HostProductService) Candidates(ctx context.Context) []string {
	host, _ := s.host(ctx)
	out := []string{host}
	seen := map[string]bool{strings.ToLower(host): true}
	if v, err := s.setts.Get(ctx, settingHostRepos); err == nil && strings.TrimSpace(v) != "" {
		var repos map[string]string
		if json.Unmarshal([]byte(v), &repos) == nil {
			for name := range repos {
				if name == "" || seen[strings.ToLower(name)] {
					continue
				}
				seen[strings.ToLower(name)] = true
				out = append(out, name)
			}
		}
	}
	return out
}

// Resolve maps a free-text product hint to a decision.
//
// Rules (accepted design): platform-own issue → host, never ask; no hint →
// host, never ask; a hint matching the host or a candidate → adopt silently;
// only a truly foreign product asks once, and the candidate list still carries
// the host first so the user never has to spell it out.
func (s *HostProductService) Resolve(ctx context.Context, hint string) HostProductResolution {
	host, repo := s.host(ctx)
	candidates := s.Candidates(ctx)
	h := strings.ToLower(strings.TrimSpace(hint))
	res := HostProductResolution{Product: host, Repo: repo, Candidates: candidates}
	switch {
	case h == "":
		res.Reason = "no product hint — host default"
		return res
	case matchesHost(h, host, repo):
		res.Reason = "hint matches the host product"
		return res
	case strings.Contains(h, "workloop"), strings.Contains(h, "任务详情"), strings.Contains(h, "消息中心"),
		strings.Contains(h, "工作台"), strings.Contains(h, "ai shell"), strings.Contains(h, "aishell"),
		strings.Contains(h, "对话栏"):
		res.Reason = "platform-own issue — host default"
		return res
	}
	for _, c := range candidates {
		if strings.EqualFold(h, c) || strings.Contains(h, strings.ToLower(c)) {
			res.Product = c
			if c != host {
				res.Repo = ""
			}
			res.Reason = "hint matches roster candidate"
			return res
		}
	}
	res.Ask = true
	res.Reason = "product is outside the host roster — ask once (host stays first)"
	return res
}

// matchesHost reports whether the hint names the host product or repo (full
// name, owner/name, or bare repo name).
func matchesHost(hint, product, repo string) bool {
	if strings.EqualFold(hint, product) {
		return true
	}
	lr := strings.ToLower(repo)
	if hint == lr {
		return true
	}
	if i := strings.LastIndex(lr, "/"); i >= 0 && hint == lr[i+1:] {
		return true
	}
	return false
}
