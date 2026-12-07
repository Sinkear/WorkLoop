package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIRequestAddsScopedChatToken(t *testing.T) {
	t.Setenv("WORKLOOP_API_TOKEN", "wls1.test")
	req, err := apiRequest(http.MethodGet, "http://example.test/templates", nil)
	if err != nil {
		t.Fatalf("apiRequest: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer wls1.test" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestServerURLTrimsTrailingSlash(t *testing.T) {
	t.Setenv("WORKLOOP_SERVER_URL", " http://127.0.0.1:17450/ ")
	if got := serverURL(); got != "http://127.0.0.1:17450" {
		t.Fatalf("serverURL = %q", got)
	}
}

func TestTemplateDetachCallsAppliedRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s, want DELETE", r.Method)
		}
		if r.URL.Path != "/templates/project/demo/applied" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()
	t.Setenv("WORKLOOP_SERVER_URL", srv.URL)

	out := captureStdout(t, func() {
		templateCmd([]string{"detach", "project", "demo"})
	})
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got["ok"] != true {
		t.Fatalf("response = %v", got)
	}
}

func TestPlatformOverviewSummarizesControlPlane(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/goals":
			_, _ = w.Write([]byte(`[{"id":"g1","status":"active"},{"id":"g2","status":"done"},{"id":"g3","status":"active"}]`))
		case "/agents":
			_, _ = w.Write([]byte(`[{"id":"a1"}]`))
		case "/squads":
			_, _ = w.Write([]byte(`[{"id":"s1"}]`))
		case "/domains":
			_, _ = w.Write([]byte(`[{"id":"d1"},{"id":"d2"}]`))
		case "/schedules":
			_, _ = w.Write([]byte(`[]`))
		case "/templates":
			_, _ = w.Write([]byte(`[{"kind":"project-template","applied":{"entity_id":"d1"}},{"kind":"squad-template"}]`))
		case "/rsi/overview":
			if r.URL.Query().Get("days") != "7" {
				t.Errorf("days = %q", r.URL.Query().Get("days"))
			}
			_, _ = w.Write([]byte(`{"sessions":4}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("WORKLOOP_SERVER_URL", srv.URL)

	out := captureStdout(t, func() {
		platformCmd([]string{"overview", "--days", "7"})
	})
	var got struct {
		OK    bool `json:"ok"`
		Goals struct {
			Total    int            `json:"total"`
			ByStatus map[string]int `json:"by_status"`
		} `json:"goals"`
		Agents    struct{ Count int } `json:"agents"`
		Squads    struct{ Count int } `json:"squads"`
		Projects  struct{ Count int } `json:"projects"`
		Templates struct {
			Total   int `json:"total"`
			Applied int `json:"applied"`
		} `json:"templates"`
		RSI map[string]any `json:"rsi"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got.Goals.Total != 3 || got.Goals.ByStatus["active"] != 2 || got.Goals.ByStatus["done"] != 1 {
		t.Fatalf("goals = %+v", got.Goals)
	}
	if !got.OK || got.Agents.Count != 1 || got.Squads.Count != 1 || got.Projects.Count != 2 {
		t.Fatalf("counts = ok:%v agents:%d squads:%d projects:%d", got.OK, got.Agents.Count, got.Squads.Count, got.Projects.Count)
	}
	if got.Templates.Total != 2 || got.Templates.Applied != 1 {
		t.Fatalf("templates = %+v", got.Templates)
	}
	if got.RSI["sessions"] != float64(4) {
		t.Fatalf("rsi = %+v", got.RSI)
	}
}

func TestPlatformOverviewReportsPartialFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/goals":
			_, _ = w.Write([]byte(`[{"id":"g1","status":"active"}]`))
		case "/agents":
			_, _ = w.Write([]byte(`[{"id":"a1"}]`))
		case "/squads":
			_, _ = w.Write([]byte(`[]`))
		case "/domains":
			_, _ = w.Write([]byte(`[{"id":"d1"}]`))
		case "/schedules":
			_, _ = w.Write([]byte(`[]`))
		case "/templates":
			http.Error(w, "template source unavailable", http.StatusBadGateway)
		case "/rsi/overview":
			_, _ = w.Write([]byte(`{"sessions":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("WORKLOOP_SERVER_URL", srv.URL)

	out := captureStdout(t, func() {
		platformCmd([]string{"overview"})
	})
	var got struct {
		OK        bool              `json:"ok"`
		Goals     map[string]any    `json:"goals"`
		Templates map[string]any    `json:"templates"`
		Errors    map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got.OK {
		t.Fatalf("partial failure must set ok=false: %s", out)
	}
	if got.Templates["error"] == nil {
		t.Fatalf("templates must carry the section error: %s", out)
	}
	if got.Goals["total"] != float64(1) {
		t.Fatalf("healthy sections must survive: %s", out)
	}
	if got.Errors["templates"] == "" {
		t.Fatalf("top-level errors missing: %s", out)
	}
}
