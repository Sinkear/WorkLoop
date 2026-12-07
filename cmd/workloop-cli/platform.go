package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// platformCmd is the steward's read/control handle on the control plane:
// practices (templates), RSI overview, and a compact whole-platform summary.
// It never reads SQLite and never hardcodes a deployment port — every request
// goes through serverURL(), which the chat bridge now pins to connect --server.
func platformCmd(args []string) {
	if len(args) < 1 || args[0] != "overview" {
		fmt.Fprintln(os.Stderr, "usage: workloop-cli platform overview [--days N]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("platform overview", flag.ExitOnError)
	days := fs.Int("days", 30, "RSI aggregate window in days")
	_ = fs.Parse(args[1:])
	if *days < 1 || *days > 365 {
		fail("--days must be between 1 and 365")
	}

	var goals, agents, squads, domains, schedules, templates []map[string]any
	var rsi any
	sectionErrs := map[string]string{}
	fetch := func(name, path string, out any) {
		if err := getJSON(serverURL()+path, out); err != nil {
			sectionErrs[name] = err.Error()
		}
	}
	fetch("goals", "/goals", &goals)
	fetch("agents", "/agents", &agents)
	fetch("squads", "/squads", &squads)
	fetch("projects", "/domains", &domains)
	fetch("schedules", "/schedules", &schedules)
	fetch("templates", "/templates", &templates)
	fetch("rsi", "/rsi/overview?days="+strconv.Itoa(*days), &rsi)

	goalCounts := map[string]int{}
	for _, g := range goals {
		status := strings.TrimSpace(fmt.Sprint(g["status"]))
		if status == "" {
			status = "unknown"
		}
		goalCounts[status]++
	}
	templateByKind := map[string]int{}
	appliedTemplates := 0
	for _, t := range templates {
		kind := strings.TrimSpace(fmt.Sprint(t["kind"]))
		templateByKind[kind]++
		if applied, ok := t["applied"].(map[string]any); ok && applied != nil {
			appliedTemplates++
		}
	}

	out := map[string]any{
		"ok":         len(sectionErrs) == 0,
		"server_url": serverURL(),
	}
	if errText, bad := sectionErrs["goals"]; bad {
		out["goals"] = map[string]any{"error": errText}
	} else {
		out["goals"] = map[string]any{
			"total":     len(goals),
			"by_status": goalCounts,
		}
	}
	if errText, bad := sectionErrs["agents"]; bad {
		out["agents"] = map[string]any{"error": errText}
	} else {
		out["agents"] = map[string]any{"count": len(agents)}
	}
	if errText, bad := sectionErrs["squads"]; bad {
		out["squads"] = map[string]any{"error": errText}
	} else {
		out["squads"] = map[string]any{"count": len(squads)}
	}
	if errText, bad := sectionErrs["projects"]; bad {
		out["projects"] = map[string]any{"error": errText}
	} else {
		out["projects"] = map[string]any{"count": len(domains)}
	}
	if errText, bad := sectionErrs["schedules"]; bad {
		out["schedules"] = map[string]any{"error": errText}
	} else {
		out["schedules"] = map[string]any{"count": len(schedules)}
	}
	if errText, bad := sectionErrs["templates"]; bad {
		out["templates"] = map[string]any{"error": errText}
	} else {
		out["templates"] = map[string]any{
			"total":   len(templates),
			"applied": appliedTemplates,
			"by_kind": templateByKind,
		}
	}
	if errText, bad := sectionErrs["rsi"]; bad {
		out["rsi"] = map[string]any{"error": errText}
	} else {
		out["rsi"] = rsi
	}
	if len(sectionErrs) > 0 {
		out["errors"] = sectionErrs
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
}

func templateCmd(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: workloop-cli template <list|show|detach>")
		os.Exit(2)
	}
	switch args[0] {
	case "list":
		templateList(args[1:])
	case "show":
		if len(args) < 3 {
			fail("usage: workloop-cli template show <kind> <id>")
		}
		get(serverURL() + "/templates/" + url.PathEscape(args[1]) + "/" + url.PathEscape(args[2]))
	case "detach":
		if len(args) < 3 {
			fail("usage: workloop-cli template detach <kind> <id>")
		}
		deleteURL(serverURL() + "/templates/" + url.PathEscape(args[1]) + "/" + url.PathEscape(args[2]) + "/applied")
	default:
		fmt.Fprintf(os.Stderr, "unknown template subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func templateList(args []string) {
	fs := flag.NewFlagSet("template list", flag.ExitOnError)
	kind := fs.String("type", "", "squad | project | agent | workflow (empty = all)")
	_ = fs.Parse(args)
	target := serverURL() + "/templates"
	if *kind != "" {
		target += "?type=" + url.QueryEscape(strings.TrimSpace(*kind))
	}
	get(target)
}

func rsiCmd(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: workloop-cli rsi <overview|sessions|session>")
		os.Exit(2)
	}
	switch args[0] {
	case "overview":
		fs := flag.NewFlagSet("rsi overview", flag.ExitOnError)
		days := fs.Int("days", 30, "aggregate window in days")
		_ = fs.Parse(args[1:])
		if *days < 1 || *days > 365 {
			fail("--days must be between 1 and 365")
		}
		get(serverURL() + "/rsi/overview?days=" + strconv.Itoa(*days))
	case "sessions":
		fs := flag.NewFlagSet("rsi sessions", flag.ExitOnError)
		limit := fs.Int("limit", 20, "maximum rows (1-200)")
		_ = fs.Parse(args[1:])
		if *limit < 1 {
			fail("--limit must be positive")
		}
		if *limit > 200 {
			*limit = 200
		}
		get(serverURL() + "/rsi/sessions?limit=" + strconv.Itoa(*limit))
	case "session":
		if len(args) < 2 {
			fail("usage: workloop-cli rsi session <id>")
		}
		get(serverURL() + "/rsi/sessions/" + url.PathEscape(args[1]))
	default:
		fmt.Fprintf(os.Stderr, "unknown rsi subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func deleteURL(target string) {
	req, err := apiRequest(http.MethodDelete, target, nil)
	if err != nil {
		fail("DELETE %s: %v", target, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		fail("DELETE %s: %v", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		fail("DELETE %s: HTTP %d: %s", target, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(os.Stdout, resp.Body)
}
