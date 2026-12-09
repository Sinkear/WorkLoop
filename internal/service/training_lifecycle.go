package service

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// TrainingLoop is one row of the Loop 工作台 training lifecycle: a training
// task joined with the evaluation suite it trains against, the latest
// evaluation round, the workflow proposal awaiting adoption, and the next
// round spawned from it. The training page renders the five stages (execution
// progress moved to the message-center board) directly from these fields
// instead of recomputing joins in the browser.
type TrainingLoop struct {
	GoalID            string `json:"goal_id"`
	GoalTitle         string `json:"goal_title"`
	GoalStatus        string `json:"goal_status"`
	ProjectID         string `json:"project_id"`
	SquadID           string `json:"squad_id"`
	ExecutionMode     string `json:"execution_mode"`
	IterationFocus    string `json:"iteration_focus"`
	BlueprintID       string `json:"blueprint_id"`
	BlueprintName     string `json:"blueprint_name"`
	BlueprintVersion  int    `json:"blueprint_version"`
	WorkflowVersionID string `json:"workflow_version_id"`
	// RoundNo is the 1-based round index within the same workflow lineage
	// (training goals sharing a blueprint, oldest first).
	RoundNo   int            `json:"round_no"`
	Session   *RsiSession    `json:"session"`
	Suite     *LoopSuite     `json:"suite"`
	EvalRound *LoopEvalRound `json:"eval_round"`
	Proposal  *LoopProposal  `json:"proposal"`
	NextGoal  *LoopGoalRef   `json:"next_goal"`
	// Execution counters for the message-center training board. A pinned
	// workflow compiles task nodes into sub_goals, so verified/total is the
	// progress the human can actually see; ActiveRuns keeps agent-created
	// work visible before the first sub_goal exists.
	SubGoalTotal int    `json:"sub_goal_total"`
	SubGoalDone  int    `json:"sub_goal_done"`
	ActiveRuns   int    `json:"active_runs"`
	CreatedAt    string `json:"created_at"`
}

type LoopSuite struct {
	ID                 string `json:"id"`
	SquadID            string `json:"squad_id"`
	BlueprintID        string `json:"blueprint_id"`
	Version            int    `json:"version"`
	Status             string `json:"status"`
	CaseCount          int    `json:"case_count"`
	BlueprintVersionID string `json:"blueprint_version_id"`
	FrozenAt           string `json:"frozen_at"`
}

type LoopEvalRound struct {
	RoundNo     int     `json:"round_no"`
	PatchStatus string  `json:"patch_status"`
	SmokeCases  int     `json:"smoke_cases"`
	SmokePassed int     `json:"smoke_passed"`
	PairsWins   int     `json:"pairs_wins"`
	PairsLosses int     `json:"pairs_losses"`
	PValue      float64 `json:"p_value"`
	CreatedAt   string  `json:"created_at"`
}

type LoopProposal struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	Status           string `json:"status"`
	AppliedVersionID string `json:"applied_version_id"`
	DecidedAt        string `json:"decided_at"`
	CreatedAt        string `json:"created_at"`
}

type LoopGoalRef struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// Lifecycle returns the training-loop rows for the last days, newest first.
// projectID "" = all projects. It deliberately returns goals that have a
// training session or execution_mode='train' only — ordinary work tasks do
// not belong on the training page.
func (s *RSIService) Lifecycle(ctx context.Context, projectID string, days int) ([]TrainingLoop, error) {
	if days <= 0 {
		days = 90
	}
	if days > 365 {
		days = 365
	}
	since := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)

	q := `SELECT g.id, g.title, g.status, g.project_id,
	             CASE WHEN g.assignee_type='squad' THEN g.assignee_id ELSE '' END,
	             COALESCE(g.execution_mode,'infer'), COALESCE(g.iteration_focus,''),
	             COALESCE(bv.blueprint_id,''), COALESCE(bv.version,0), COALESCE(g.blueprint_version_id,''), g.created_at
	        FROM goal g
	        LEFT JOIN blueprint_version bv ON bv.id = g.blueprint_version_id
	       WHERE julianday(g.created_at) >= julianday(?)
	         AND (g.execution_mode = 'train'
	              OR g.id IN (SELECT goal_id FROM training_session))`
	args := []any{since}
	if projectID != "" {
		q += ` AND g.project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY g.created_at DESC LIMIT 200`
	rows, err := s.st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query training goals: %w", err)
	}
	out := []TrainingLoop{}
	index := map[string]int{}
	for rows.Next() {
		var t TrainingLoop
		if err := rows.Scan(&t.GoalID, &t.GoalTitle, &t.GoalStatus, &t.ProjectID, &t.SquadID, &t.ExecutionMode, &t.IterationFocus,
			&t.BlueprintID, &t.BlueprintVersion, &t.WorkflowVersionID, &t.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		index[t.GoalID] = len(out)
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}

	// Execution counters in one query per table: the dashboard asks for every
	// running training task, so N+1 lookups would turn a board refresh into a
	// burst of round-trips.
	goalIDs := make([]string, len(out))
	for i := range out {
		goalIDs[i] = out[i].GoalID
	}
	goalIndex := map[string]int{}
	for i := range out {
		goalIndex[out[i].GoalID] = i
	}
	ph, args := inPlaceholders(goalIDs)
	countRows, err := s.st.DB().QueryContext(ctx, `SELECT goal_id,
	       COALESCE(SUM(CASE WHEN status != 'cancelled' THEN 1 ELSE 0 END), 0),
	       COALESCE(SUM(CASE WHEN status='verified' THEN 1 ELSE 0 END), 0)
	  FROM sub_goal WHERE goal_id IN (`+ph+`) GROUP BY goal_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("query sub-goal progress: %w", err)
	}
	for countRows.Next() {
		var goalID string
		var total, done int
		if err := countRows.Scan(&goalID, &total, &done); err != nil {
			countRows.Close()
			return nil, err
		}
		if i, ok := goalIndex[goalID]; ok {
			out[i].SubGoalTotal = total
			out[i].SubGoalDone = done
		}
	}
	countRows.Close()
	if err := countRows.Err(); err != nil {
		return nil, err
	}
	runRows, err := s.st.DB().QueryContext(ctx, `SELECT goal_id, COUNT(*)
	  FROM run WHERE goal_id IN (`+ph+`) AND status IN ('queued','running') GROUP BY goal_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("query active run count: %w", err)
	}
	for runRows.Next() {
		var goalID string
		var active int
		if err := runRows.Scan(&goalID, &active); err != nil {
			runRows.Close()
			return nil, err
		}
		if i, ok := goalIndex[goalID]; ok {
			out[i].ActiveRuns = active
		}
	}
	runRows.Close()
	if err := runRows.Err(); err != nil {
		return nil, err
	}

	// Sessions (one per goal) + blueprint names.
	sessRows, err := s.st.DB().QueryContext(ctx, `SELECT ts.goal_id, ts.id, ts.status, ts.analysis_state, ts.analysis_run_id, ts.finding_count, ts.node_count,
	       ts.critical_path_ms, ts.parallel_speedup, ts.error, ts.started_at, ts.sealed_at, ts.finished_at,
	       COALESCE(ts.blueprint_id,''), COALESCE(b.name,''), COALESCE(bv.version,0), COALESCE(ts.blueprint_version_id,'')
	  FROM training_session ts
	  LEFT JOIN blueprint b ON b.id = ts.blueprint_id
	  LEFT JOIN blueprint_version bv ON bv.id = ts.blueprint_version_id`)
	if err != nil {
		return nil, fmt.Errorf("query training sessions: %w", err)
	}
	for sessRows.Next() {
		var sid string
		var rs RsiSession
		if err := sessRows.Scan(&sid, &rs.ID, &rs.Status, &rs.AnalysisState, &rs.AnalysisRunID, &rs.FindingCount, &rs.NodeCount,
			&rs.CriticalPathMS, &rs.ParallelSpeedup, &rs.Error,
			&rs.StartedAt, &rs.SealedAt, &rs.FinishedAt, &rs.BlueprintID, &rs.BlueprintName,
			&rs.BlueprintVersion, &rs.WorkflowVersionID); err != nil {
			sessRows.Close()
			return nil, err
		}
		if i, ok := index[sid]; ok {
			rs.GoalID = sid
			out[i].Session = &rs
			if out[i].BlueprintID == "" {
				out[i].BlueprintID = rs.BlueprintID
				out[i].BlueprintName = rs.BlueprintName
				out[i].BlueprintVersion = rs.BlueprintVersion
			}
			if out[i].WorkflowVersionID == "" {
				out[i].WorkflowVersionID = rs.WorkflowVersionID
			}
		}
	}
	sessRows.Close()
	if err := sessRows.Err(); err != nil {
		return nil, err
	}
	// Fill blueprint name/version from the pinned blueprint for goals whose
	// session is missing (e.g. the goal finished before analysis started).
	bpRows, err := s.st.DB().QueryContext(ctx, `SELECT b.id, b.name,
	       COALESCE((SELECT MAX(version) FROM blueprint_version v WHERE v.blueprint_id = b.id), 0)
	  FROM blueprint b`)
	if err == nil {
		bpName := map[string]string{}
		bpVer := map[string]int{}
		for bpRows.Next() {
			var id, name string
			var ver int
			if bpRows.Scan(&id, &name, &ver) == nil {
				bpName[id], bpVer[id] = name, ver
			}
		}
		bpRows.Close()
		for i := range out {
			if out[i].BlueprintID != "" {
				if out[i].BlueprintName == "" {
					out[i].BlueprintName = bpName[out[i].BlueprintID]
				}
				if out[i].BlueprintVersion == 0 {
					out[i].BlueprintVersion = bpVer[out[i].BlueprintID]
				}
			}
		}
	}

	// Suites keyed by the workflow version they pin. A suite belongs to the
	// squad+workflow that trained against it; the workflow-level fallback adds
	// older baselines for rounds that already moved to the next version.
	suiteByVersion := map[string]*LoopSuite{}
	suiteBySquadVersion := map[string]*LoopSuite{}
	suiteBySquadBlueprint := map[string]*LoopSuite{}
	suiteRows, err := s.st.DB().QueryContext(ctx, `SELECT id, project_id, squad_id, blueprint_id, version, status, case_count, blueprint_version_id, frozen_at
	    FROM eval_suite ORDER BY version ASC`)
	if err != nil {
		return nil, fmt.Errorf("query eval suites: %w", err)
	}
	for suiteRows.Next() {
		var su LoopSuite
		projectID := ""
		if err := suiteRows.Scan(&su.ID, &projectID, &su.SquadID, &su.BlueprintID, &su.Version, &su.Status, &su.CaseCount, &su.BlueprintVersionID, &su.FrozenAt); err != nil {
			suiteRows.Close()
			return nil, err
		}
		cp := su
		if su.SquadID != "" {
			suiteBySquadVersion[projectID+"|"+su.SquadID+"|"+su.BlueprintVersionID] = &cp
			suiteBySquadBlueprint[projectID+"|"+su.SquadID+"|"+su.BlueprintID] = &cp
		} else {
			// Legacy rows (squad_id='') predate squad-owned suites. They may
			// still answer an old round, but must never stand in for a squad.
			suiteByVersion[projectID+"|"+su.BlueprintVersionID] = &cp
		}
	}
	suiteRows.Close()
	if err := suiteRows.Err(); err != nil {
		return nil, err
	}

	// Latest evaluation round per suite.
	latestRound := map[string]*LoopEvalRound{}
	roundRows, err := s.st.DB().QueryContext(ctx, `SELECT r.suite_id, r.round_no, r.patch_status, r.smoke_cases,
	       r.smoke_passed, r.pairs_wins, r.pairs_losses, r.p_value, r.created_at
	  FROM eval_round r JOIN (SELECT suite_id, MAX(round_no) AS mr FROM eval_round GROUP BY suite_id) m
	    ON m.suite_id = r.suite_id AND m.mr = r.round_no`)
	if err == nil {
		for roundRows.Next() {
			var sid string
			var er LoopEvalRound
			if roundRows.Scan(&sid, &er.RoundNo, &er.PatchStatus, &er.SmokeCases, &er.SmokePassed,
				&er.PairsWins, &er.PairsLosses, &er.PValue, &er.CreatedAt) == nil {
				cp := er
				latestRound[sid] = &cp
			}
		}
		roundRows.Close()
	}

	// Latest proposal per blueprint (adoption stage).
	propByBP := map[string]*LoopProposal{}
	propRows, err := s.st.DB().QueryContext(ctx, `SELECT p.blueprint_id, p.id, p.title, p.status, p.applied_version_id, p.decided_at, p.created_at
	  FROM blueprint_proposal p JOIN (SELECT blueprint_id, MAX(created_at) AS mc FROM blueprint_proposal GROUP BY blueprint_id) m
	    ON m.blueprint_id = p.blueprint_id AND m.mc = p.created_at`)
	if err == nil {
		for propRows.Next() {
			var bp string
			var pr LoopProposal
			if propRows.Scan(&bp, &pr.ID, &pr.Title, &pr.Status, &pr.AppliedVersionID, &pr.DecidedAt, &pr.CreatedAt) == nil {
				cp := pr
				propByBP[bp] = &cp
			}
		}
		propRows.Close()
	}

	// Join + round index per blueprint lineage. out is newest first, so walk a
	// chronological copy to assign round numbers, then attach the next goal.
	byBlueprint := map[string][]int{}
	for i := range out {
		byBlueprint[out[i].ProjectID+"|"+out[i].BlueprintID] = append(byBlueprint[out[i].ProjectID+"|"+out[i].BlueprintID], i)
	}
	lastRound := map[string]int{}
	for domainBlueprint, idxs := range byBlueprint {
		if domainBlueprint == "|" || domainBlueprint == "" {
			continue
		}
		sort.Slice(idxs, func(a, b int) bool { return out[idxs[a]].CreatedAt < out[idxs[b]].CreatedAt })
		for n, i := range idxs {
			out[i].RoundNo = n + 1
			lastRound[domainBlueprint] = i
			if n+1 < len(idxs) {
				next := out[idxs[n+1]]
				out[i].NextGoal = &LoopGoalRef{ID: next.GoalID, Title: next.GoalTitle, Status: next.GoalStatus}
			}
		}
	}

	for i := range out {
		t := &out[i]
		var su *LoopSuite
		if t.SquadID != "" && t.WorkflowVersionID != "" {
			su = suiteBySquadVersion[t.ProjectID+"|"+t.SquadID+"|"+t.WorkflowVersionID]
		}
		if su == nil && t.WorkflowVersionID != "" {
			su = suiteByVersion[t.ProjectID+"|"+t.WorkflowVersionID]
		}
		if su == nil && t.SquadID != "" && t.BlueprintID != "" {
			su = suiteBySquadBlueprint[t.ProjectID+"|"+t.SquadID+"|"+t.BlueprintID]
		}
		if su != nil {
			t.Suite = su
			t.EvalRound = latestRound[su.ID]
		}
		// A proposal targets the blueprint's next version, i.e. the NEXT
		// round — not the already-decided earlier rounds. Attach it only to
		// the latest round so adoption for older rounds comes from its
		// eval_round verdict instead of showing the same pending proposal.
		if lastRound[t.ProjectID+"|"+t.BlueprintID] == i {
			t.Proposal = propByBP[t.BlueprintID]
		}
	}
	return out, nil
}
