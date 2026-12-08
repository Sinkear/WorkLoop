package service

import (
	"context"
	"fmt"
	"time"
)

// TaskUsage is one task (goal) rolled up from its runs' ACP usage snapshots.
// It answers the two questions the Loop 工作台 cost page asks: "how many
// tokens did this task use" (TokensUsed) and "did the context fill up"
// (ContextUsed / ContextSize).
//
// Semantics:
//   - TokensUsed is the task's token total: exact end-turn counters when the
//     agent reported PromptResponse.usage, otherwise the per-run estimate
//     accumulated from usage_update.used (context occupancy per model call).
//     TokensEstimated flags any part of the total that came from the latter.
//   - ContextUsed/ContextSize come from the session with the highest fill
//     ratio — "how close did this task get to the window", not the sum.
//   - HasUsage=false means no runtime ever reported usage (0 tokens is NOT
//     the same as "free"); the page must label it 未采集 rather than 0.
type TaskUsage struct {
	GoalID          string  `json:"goal_id"`
	GoalTitle       string  `json:"goal_title"`
	Status          string  `json:"status"`
	ExecutionMode   string  `json:"execution_mode"`
	ProjectID        string  `json:"project_id"`
	RunCount        int     `json:"run_count"`
	Sessions        int     `json:"sessions"`
	TokensUsed      int     `json:"tokens_used"`
	TokensIn        int     `json:"tokens_in"`
	TokensOut       int     `json:"tokens_out"`
	TokensEstimated bool    `json:"tokens_estimated"`
	ContextUsed     int     `json:"context_used"`
	ContextSize     int     `json:"context_size"`
	ContextPct      float64 `json:"context_pct"` // 0..1, highest fill ratio seen
	DurationMS      int64   `json:"duration_ms"`
	HasUsage        bool    `json:"has_usage"`
	CreatedAt       string  `json:"created_at"`
}

// TaskUsage aggregates run usage by goal over the last days. Tasks with no
// usage are returned too (HasUsage=false): "no data" is information, and the
// duration column still works for them.
func (s *RunService) TaskUsage(ctx context.Context, days int) ([]TaskUsage, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	since := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
	const q = `
WITH sess AS (
  SELECT goal_id, session_id,
         MAX(context_used) AS ctx_used,
         MAX(context_size) AS ctx_size,
         MAX(CASE WHEN context_size > 0 THEN CAST(context_used AS REAL) / context_size ELSE 0 END) AS ctx_ratio
    FROM run
   WHERE session_id != '' AND context_size > 0
   GROUP BY goal_id, session_id
), ranked AS (
  SELECT *,
         ROW_NUMBER() OVER (PARTITION BY goal_id ORDER BY ctx_ratio DESC, ctx_used DESC) AS rn
    FROM sess
), agg AS (
  SELECT goal_id,
         MAX(ctx_ratio) AS ctx_ratio,
         MAX(CASE WHEN rn = 1 THEN ctx_used ELSE 0 END) AS ctx_used,
         MAX(CASE WHEN rn = 1 THEN ctx_size ELSE 0 END) AS ctx_size,
         COUNT(*) AS sessions
    FROM ranked GROUP BY goal_id
), tok AS (
  -- Per-run choice: exact PromptResponse counters if the agent reported
  -- them, else the accumulated usage_update occupancy, else the latest
  -- context_used (older rows predate tokens_est). SUM over runs: a run is
  -- one prompt turn, so this is the task's token total.
  SELECT goal_id,
         SUM(CASE
               WHEN tokens_total > 0 THEN tokens_total
               WHEN tokens_in + tokens_out > 0 THEN tokens_in + tokens_out
               WHEN tokens_est > 0 THEN tokens_est
               ELSE context_used
             END) AS tokens_used,
         SUM(tokens_in) AS tokens_in,
         SUM(tokens_out) AS tokens_out,
         SUM(CASE WHEN tokens_total > 0 OR tokens_in + tokens_out > 0 THEN 0 ELSE 1 END) AS estimated_runs
    FROM run
   WHERE goal_id != ''
   GROUP BY goal_id
)
SELECT g.id, g.title, g.status, g.execution_mode, g.project_id, g.created_at,
       COALESCE(a.ctx_used, 0), COALESCE(a.ctx_size, 0), COALESCE(a.ctx_ratio, 0),
       COALESCE(a.sessions, 0),
       COALESCE(t.tokens_used, 0), COALESCE(t.tokens_in, 0), COALESCE(t.tokens_out, 0),
       COALESCE(t.estimated_runs, 0),
       (SELECT COUNT(*) FROM run r WHERE r.goal_id = g.id),
       (SELECT CAST(ROUND(COALESCE(SUM((julianday(NULLIF(r.finished_at, '')) - julianday(NULLIF(r.started_at, ''))) * 86400000), 0)) AS INTEGER)
          FROM run r WHERE r.goal_id = g.id)
  FROM goal g LEFT JOIN agg a ON a.goal_id = g.id
  LEFT JOIN tok t ON t.goal_id = g.id
 WHERE julianday(g.created_at) >= julianday(?)
   AND g.status NOT IN ('backlog', 'cancelled')
 ORDER BY COALESCE(t.tokens_used, 0) DESC, g.created_at DESC
 LIMIT 200`
	rows, err := s.st.DB().QueryContext(ctx, q, since)
	if err != nil {
		return nil, fmt.Errorf("query task usage: %w", err)
	}
	defer rows.Close()
	out := []TaskUsage{}
	for rows.Next() {
		var t TaskUsage
		var estimatedRuns int
		if err := rows.Scan(&t.GoalID, &t.GoalTitle, &t.Status, &t.ExecutionMode, &t.ProjectID,
			&t.CreatedAt, &t.ContextUsed, &t.ContextSize, &t.ContextPct, &t.Sessions,
			&t.TokensUsed, &t.TokensIn, &t.TokensOut, &estimatedRuns,
			&t.RunCount, &t.DurationMS); err != nil {
			return nil, err
		}
		t.TokensEstimated = estimatedRuns > 0
		t.HasUsage = t.ContextSize > 0 || t.TokensUsed > 0
		out = append(out, t)
	}
	return out, rows.Err()
}
