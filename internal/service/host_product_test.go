package service

import (
	"context"
	"testing"
)

// The chat surface IS workloop: attributing its feedback to anything else (or
// asking the user to pick a product) is the regression Issue #4 fixes.
func TestHostProductDefaultsToWorkloop(t *testing.T) {
	st := newTestStore(t)
	svc := NewHostProductService(st)
	ctx := context.Background()

	candidates := svc.Candidates(ctx)
	if len(candidates) == 0 || candidates[0] != DefaultHostProduct {
		t.Fatalf("host must be first in candidates, got %v", candidates)
	}

	res := svc.Resolve(ctx, "")
	if res.Ask {
		t.Fatal("no hint must not ask")
	}
	if res.Product != DefaultHostProduct || res.Repo != DefaultHostRepo {
		t.Fatalf("no hint must resolve to the host, got %+v", res)
	}
	if len(res.Candidates) == 0 || res.Candidates[0] != DefaultHostProduct {
		t.Fatalf("resolved candidates must carry the host first, got %v", res.Candidates)
	}
}

func TestHostProductResolveHostAndForeign(t *testing.T) {
	st := newTestStore(t)
	svc := NewHostProductService(st)
	ctx := context.Background()

	for _, hint := range []string{"workloop", "WorkLoop", "AiToolsTeam/workloop", "任务详情页时间线", "消息中心"} {
		res := svc.Resolve(ctx, hint)
		if res.Ask {
			t.Fatalf("hint %q must not ask", hint)
		}
		if res.Product != DefaultHostProduct {
			t.Fatalf("hint %q resolved to %q, want host", hint, res.Product)
		}
	}

	foreign := svc.Resolve(ctx, "CodeArts")
	if !foreign.Ask {
		t.Fatal("a product outside the roster must ask once")
	}
	if len(foreign.Candidates) == 0 || foreign.Candidates[0] != DefaultHostProduct {
		t.Fatalf("foreign hint candidates must still start with the host, got %v", foreign.Candidates)
	}

	if got := svc.Resolve(ctx, "AI shell"); got.Ask {
		t.Fatal("a request about this platform must not trigger a product gate")
	}
}

func TestHostProductSettingsOverride(t *testing.T) {
	st := newTestStore(t)
	svc := NewHostProductService(st)
	ctx := context.Background()
	setts := NewSettingsService(st)
	if err := setts.Set(ctx, "platform.host_product", "acme"); err != nil {
		t.Fatalf("set host product: %v", err)
	}
	if err := setts.Set(ctx, "platform.host_product_repos", `{"acme":"acme/console","workloop":"AiToolsTeam/workloop"}`); err != nil {
		t.Fatalf("set host repos: %v", err)
	}
	res := svc.Resolve(ctx, "")
	if res.Product != "acme" || res.Repo != "acme/console" {
		t.Fatalf("override not applied: %+v", res)
	}
	candidates := svc.Candidates(ctx)
	if candidates[0] != "acme" {
		t.Fatalf("overridden host must be first, got %v", candidates)
	}
	found := false
	for _, c := range candidates {
		if c == DefaultHostProduct {
			found = true
		}
	}
	if !found {
		t.Fatalf("workloop must stay in the roster, got %v", candidates)
	}
}
