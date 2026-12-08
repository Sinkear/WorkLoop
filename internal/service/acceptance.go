package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Sinkear/workloop/internal/store"
)

// Acceptance-level invariants (RSI-SCOPE-2026-12 D1/D2).
//
// domain.acceptance_level is the PROJECT-level commitment: "hitl" (a human
// accepts every finished goal at a checkpoint) or "hootl" (human out of the
// loop — a finished goal auto-completes). goal.category is DERIVED from it,
// never chosen per task: a task that promised a different human commitment
// than its project would silently change who reviews the work.
//
// The second half of the invariant is structural: a gate node IS a human
// decision point, so a hootl project must not bind a workflow containing one.
// That is validation V7.

const (
	// AcceptanceHITL parks a finished goal in review for human acceptance.
	AcceptanceHITL = "hitl"
	// AcceptanceHOOTL auto-completes a finished goal (human out of the loop).
	AcceptanceHOOTL = "hootl"
)

// EffectiveAcceptanceLevel normalizes the stored project level: "" means
// "未设置/待定" and must behave as hitl — the human checkpoint is the safe
// default, and an unset project must never silently run unattended.
func EffectiveAcceptanceLevel(level string) string {
	if strings.TrimSpace(level) == AcceptanceHOOTL {
		return AcceptanceHOOTL
	}
	return AcceptanceHITL
}

// rowQuerier is the slice of *sql.DB / *sql.Tx these checks need, so the same
// helper runs inside a create (plain DB) and inside Activate's transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// GateNodeIDs returns the gate node ids of a spec graph in declaration order.
// Gate nodes are the only node type whose semantics require a human decision
// (an `auto` rule only lets the PLATFORM resolve it; a human still decides
// whenever the rule misses), so they are what a hootl project may not carry.
func GateNodeIDs(g *SpecGraph) []string {
	if g == nil {
		return nil
	}
	out := make([]string, 0, 2)
	for i := range g.Nodes {
		if g.Nodes[i].Type == "gate" {
			out = append(out, g.Nodes[i].ID)
		}
	}
	return out
}

// ValidateAgainstAcceptance returns V7 problems: a hootl project must not
// bind a workflow containing gate nodes. Empty = valid. The level is the
// PROJECT level (raw stored value; "" is normalized to hitl here).
func ValidateAgainstAcceptance(g *SpecGraph, level string) []string {
	if EffectiveAcceptanceLevel(level) != AcceptanceHOOTL {
		return nil
	}
	gates := GateNodeIDs(g)
	if len(gates) == 0 {
		return nil
	}
	return []string{fmt.Sprintf(
		"V7: the project's acceptance level is hootl (human out of the loop), but the workflow contains gate node(s) %s — a gate is a human decision point, so it contradicts the project's acceptance level. Fix: (1) pin a workflow that has no gate nodes, or (2) set the project's acceptance level back to hitl first.",
		strings.Join(gates, ", "))}
}

// acceptanceGateError wraps the V7 problems as the validation error surfaced
// by goal create/activate — the message must tell the caller what to do, not
// only what failed.
func acceptanceGateError(versionID string, problems []string) error {
	return NewValidationError(fmt.Sprintf(
		"workflow version %q cannot be used: %s", versionID, strings.Join(problems, "; ")))
}

// effectiveDomainLevel reads a project's normalized acceptance level.
// found=false means the domain row does not exist (the caller's domain
// validation reports that separately with a better message).
func effectiveDomainLevel(ctx context.Context, q rowQuerier, projectID string) (level string, found bool, err error) {
	if projectID == "" {
		return AcceptanceHITL, false, nil
	}
	var raw string
	if err := q.QueryRowContext(ctx,
		`SELECT acceptance_level FROM domain WHERE id=?`, projectID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AcceptanceHITL, false, nil
		}
		return "", false, fmt.Errorf("load domain acceptance level: %w", err)
	}
	return EffectiveAcceptanceLevel(raw), true, nil
}

// pinnedVersionAcceptanceProblem loads a pinned workflow version and reports
// the V7 violation, if any, for the given project level. A missing version
// is NOT this helper's concern (the pin check reports it).
func pinnedVersionAcceptanceProblem(ctx context.Context, q rowQuerier, versionID, level string) ([]string, error) {
	if versionID == "" || EffectiveAcceptanceLevel(level) != AcceptanceHOOTL {
		return nil, nil
	}
	var content string
	if err := q.QueryRowContext(ctx,
		`SELECT content FROM blueprint_version WHERE id=?`, versionID).Scan(&content); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load pinned workflow version: %w", err)
	}
	var g SpecGraph
	if err := json.Unmarshal([]byte(content), &g); err != nil {
		return nil, fmt.Errorf("pinned workflow version %q is not valid JSON: %w", versionID, err)
	}
	return ValidateAgainstAcceptance(&g, level), nil
}

// blueprintHasGateInPublished reports whether any PUBLISHED version of the
// blueprint contains a gate node — the hootl selection filter's criterion.
func blueprintHasGateInPublished(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, blueprintID string) (bool, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT content FROM blueprint_version WHERE blueprint_id=? AND status='published'`, blueprintID)
	if err != nil {
		return false, fmt.Errorf("load published versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return false, fmt.Errorf("scan published version: %w", err)
		}
		var g SpecGraph
		if err := json.Unmarshal([]byte(content), &g); err != nil {
			// Unparseable content cannot be proven gate-free: fail closed.
			return true, nil
		}
		if len(GateNodeIDs(&g)) > 0 {
			return true, nil
		}
	}
	return false, rows.Err()
}

// AcceptanceDrift is the read-only reconciliation report for pre-D1 rows: the
// data written before the invariant shipped (a goal or schedule whose stored
// category disagrees with its project, or a hootl goal pinned to a workflow
// that contains a gate). P0 never rewrites these — a human decides what the
// project's level really is — but the daemon names them once at startup so the
// drift is visible instead of silently grandfathered.
type AcceptanceDrift struct {
	Goals      []string `json:"goals"`
	Schedules  []string `json:"schedules"`
	HootlGates []string `json:"hootl_gate_goals"`
}

// Empty reports whether there is nothing to reconcile.
func (d AcceptanceDrift) Empty() bool {
	return len(d.Goals) == 0 && len(d.Schedules) == 0 && len(d.HootlGates) == 0
}

// Count is the total number of drifting rows.
func (d AcceptanceDrift) Count() int {
	return len(d.Goals) + len(d.Schedules) + len(d.HootlGates)
}

// AuditAcceptanceDrift lists rows that predate the D1 invariant. It is
// deliberately read-only: the project level wins going forward, but rewriting
// historical rows would flip a finished goal's semantics after the fact.
func AuditAcceptanceDrift(ctx context.Context, st *store.Store) (AcceptanceDrift, error) {
	var out AcceptanceDrift
	rows, err := st.DB().QueryContext(ctx, `
		SELECT g.id, g.category, COALESCE(d.acceptance_level,'')
		FROM goal g JOIN domain d ON d.id=g.project_id
		WHERE d.acceptance_level != '' AND g.category != d.acceptance_level
		ORDER BY g.created_at`)
	if err != nil {
		return out, fmt.Errorf("audit goal categories: %w", err)
	}
	for rows.Next() {
		var id, cat, level string
		if err := rows.Scan(&id, &cat, &level); err != nil {
			rows.Close()
			return out, fmt.Errorf("scan goal category: %w", err)
		}
		out.Goals = append(out.Goals, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	rows, err = st.DB().QueryContext(ctx, `
		SELECT s.id, s.category, COALESCE(d.acceptance_level,'')
		FROM schedule s JOIN domain d ON d.id=s.project_id
		WHERE d.acceptance_level != '' AND s.category != d.acceptance_level
		ORDER BY s.created_at`)
	if err != nil {
		return out, fmt.Errorf("audit schedule categories: %w", err)
	}
	for rows.Next() {
		var id, cat, level string
		if err := rows.Scan(&id, &cat, &level); err != nil {
			rows.Close()
			return out, fmt.Errorf("scan schedule category: %w", err)
		}
		out.Schedules = append(out.Schedules, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	rows, err = st.DB().QueryContext(ctx, `
		SELECT g.id, g.blueprint_version_id
		FROM goal g
		JOIN domain d ON d.id=g.project_id
		JOIN blueprint_version bv ON bv.id=g.blueprint_version_id
		WHERE d.acceptance_level='hootl' AND g.blueprint_version_id != ''
		  AND bv.status='published'
		ORDER BY g.created_at`)
	if err != nil {
		return out, fmt.Errorf("audit hootl gate pins: %w", err)
	}
	// The per-row content check runs its own query: collect first, then read,
	// so the audit never nests a query inside an open cursor (one connection
	// per store — a nested read would deadlock).
	type pin struct{ goalID, versionID string }
	var pins []pin
	for rows.Next() {
		var p pin
		if err := rows.Scan(&p.goalID, &p.versionID); err != nil {
			rows.Close()
			return out, fmt.Errorf("scan hootl gate pin: %w", err)
		}
		pins = append(pins, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	for _, p := range pins {
		problems, err := pinnedVersionAcceptanceProblem(ctx, st.DB(), p.versionID, AcceptanceHOOTL)
		if err != nil {
			// Unparseable content cannot be proven gate-free: fail closed and
			// keep reporting the rest of the drift instead of aborting.
			out.HootlGates = append(out.HootlGates, p.goalID)
			continue
		}
		if len(problems) > 0 {
			out.HootlGates = append(out.HootlGates, p.goalID)
		}
	}
	return out, nil
}
