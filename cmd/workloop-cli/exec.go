package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
	"github.com/Sinkear/workloop/internal/proto"
	"github.com/Sinkear/workloop/internal/proto/acpbackend"
	"github.com/Sinkear/workloop/internal/runtime"
)

// executor is the machine's run engine (CLI 分支 Phase 2, PULL model):
// the run.poll response carries the dispatch; execute spawns the ACP
// runtime with the daemon-assembled prompt, streams events back (per-run
// seq, 100ms batches), and reports the terminal state via run.finished.
// The machine NEVER queries the platform — the dispatch payload is a
// complete readonly snapshot.
type executor struct {
	peer *link.Peer
	// serverURL is the platform address THIS machine dialed (connect
	// --server / default) — the same address the agent's CLI callbacks use.
	serverURL string

	mu       sync.Mutex
	cancels  map[string]context.CancelFunc // runID → turn cancel
	sessions map[string]string             // sessionID → the in-flight runID holding it (resume mutual exclusion)
	// runSlots is the machine-wide run budget. Unlike agent.max_concurrent
	// (per-agent, daemon-side), this caps the TOTAL number of concurrent runs
	// on this machine.
	runSlots chan struct{}
	// spawnSlots caps simultaneous spawn+session-open handshakes. A run holds
	// its run slot for the whole turn, but only a spawn slot during startup —
	// a spawn storm cannot exhaust memory before the long-lived sessions settle.
	spawnSlots chan struct{}
	cgroupFD   int
}

type executorConfig struct {
	MaxRuns   int
	MaxSpawns int
	CgroupFD  int
}

func newExecutor(peer *link.Peer, serverURL string, cfgs ...executorConfig) *executor {
	var cfg executorConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	e := &executor{
		peer:      peer,
		serverURL: serverURL,
		cancels:   map[string]context.CancelFunc{},
		sessions:  map[string]string{},
		cgroupFD:  cfg.CgroupFD,
	}
	if cfg.MaxRuns > 0 {
		e.runSlots = make(chan struct{}, cfg.MaxRuns)
	}
	if cfg.MaxSpawns > 0 {
		e.spawnSlots = make(chan struct{}, cfg.MaxSpawns)
	}
	return e
}

// reprobeAfterSpawnFailure re-probes the machine and pushes a fresh probe
// report after a spawn failure — an uninstalled CLI should be marked
// absent immediately, not at the next 1-minute probe tick.
func (e *executor) reprobeAfterSpawnFailure() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		st, err := loadState()
		if err != nil || st.MachineID == "" {
			return
		}
		_ = e.peer.Notify(ctx, link.MethodMachineProbeUpdate, link.ProbeUpdateParams{
			MachineID: st.MachineID,
			CLIs:      probeCLIs(ctx, nil),
		})
	}()
}

// shutdown cancels every in-flight run (the link died — the platform will
// reclaim them via RecoverStuckRunning).
func (e *executor) shutdown() {
	e.mu.Lock()
	n := len(e.cancels)
	for _, cancel := range e.cancels {
		cancel()
	}
	e.cancels = map[string]context.CancelFunc{}
	e.mu.Unlock()
	if n > 0 {
		cliLogf("exec: link died — cancelling %d in-flight run(s)", n)
	}
}

// startIfNew launches a polled dispatch unless the run is already in
// flight — the poll delivery is at-least-once (a lost response makes the
// daemon re-serve the same dispatch) and the executor is the dedupe.
func (e *executor) startIfNew(p link.RunDispatchParams) {
	if p.RunID == "" || p.Prompt == "" || len(p.ACPSpawn) == 0 {
		cliLogf("exec: malformed dispatch dropped (run_id=%q)", p.RunID)
		return
	}
	e.mu.Lock()
	_, running := e.cancels[p.RunID]
	e.mu.Unlock()
	if running {
		return // already in flight — duplicate serve from a lost response
	}
	cliLogf("exec: run %s dispatch received (role=%s attempt=%d agent=%s proc=%v)", p.RunID, p.Role, p.Attempt, p.AgentID, p.Proc)
	go e.execute(p)
}

// cancelRun implements run.cancel — delivered in the poll response.
func (e *executor) cancelRun(p link.RunCancelParams) {
	cliLogf("exec: run %s cancel received (reason=%s)", p.RunID, p.Reason)
	e.mu.Lock()
	cancel := e.cancels[p.RunID]
	delete(e.cancels, p.RunID)
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// execSessionSpec builds the ACP session spec for a dispatched run: the
// connection, the run's workdir, the machine's autopermit handler, the
// agent's extra MCP servers, and the agent's configured model (an empty
// model keeps the CLI's default — applyModel then does nothing).
func execSessionSpec(p link.RunDispatchParams, conn proto.Conn, workdir string) proto.SessionSpec {
	return proto.SessionSpec{
		Conn:          conn,
		Cwd:           workdir,
		ClientHandler: newAutopermit(workdir, p.Role == "consult"),
		McpServers:    p.McpServers,
		Model:         p.Model,
	}
}

// execute runs one dispatched run to completion.
func (e *executor) execute(p link.RunDispatchParams) {
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancels[p.RunID] = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, p.RunID)
		for sid, rid := range e.sessions {
			if rid == p.RunID {
				delete(e.sessions, sid)
			}
		}
		e.mu.Unlock()
		cancel()
	}()

	// Machine-wide run budget. This is deliberately acquired AFTER the cancel
	// function is registered: a run.cancel that arrives while this run is
	// queued behind the budget must unblock it and produce a terminal report.
	if e.runSlots != nil {
		waitStart := time.Now()
		select {
		case e.runSlots <- struct{}{}:
			defer func() { <-e.runSlots }()
			if waited := time.Since(waitStart); waited > time.Second {
				cliLogf("exec: run %s waited %s for a machine run slot", p.RunID, waited.Round(time.Millisecond))
			}
		case <-ctx.Done():
			e.finish(p, "", "", "cancelled", "cancelled while waiting for a machine run slot")
			return
		}
	}

	// Workdir: processor runs get the proc dir (intake: a plain scratch
	// directory); scratch domains derive the local directory layout
	// (mirrors the daemon's); git domains get a
	// worktree on the goal branch — and the completed run's changes are
	// committed + pushed as workloop/<branch> (中转, Phase 3).
	var workdir, repo, branch, sessionID string
	var cleanupGit func()
	if p.Proc {
		workdir = machineProcWorkdir(p.RunID)
		if p.Scratch {
			if err := os.MkdirAll(workdir, 0o755); err != nil {
				e.finish(p, "", "", "failed", fmt.Sprintf("workdir: %v", err))
				return
			}
		} else {
			var err error
			repo, err = ensureBareRepo(ctx, p)
			if err != nil {
				e.finish(p, "", "", "failed", fmt.Sprintf("git: %v", err))
				return
			}
			def := p.DefaultBranch
			if def == "" {
				def = "main"
			}
			if out, err := runGit(ctx, repo, "worktree", "add", "--force", "--detach", workdir, "origin/"+def); err != nil {
				e.finish(p, "", "", "failed", fmt.Sprintf("worktree add: %v: %s", err, out))
				return
			}
			defer func() {
				_, _ = runGit(context.Background(), repo, "worktree", "remove", "--force", workdir)
			}()
		}
		// The artifact's ABSOLUTE paths — the proc dir is opaque to the
		// agent (it once guessed a path and the artifact never landed).
		if len(p.ArtifactFiles) > 0 {
			p.Prompt += fmt.Sprintf("\n\nThe artifact files' ABSOLUTE directory: %s\n(Write %s there with your file tools; do NOT guess the working directory.)\n",
				workdir, strings.Join(p.ArtifactFiles, ", "))
		}
	} else if p.Scratch {
		var err error
		workdir, err = scratchWorkdir(p)
		if err != nil {
			e.finish(p, "", "", "failed", fmt.Sprintf("workdir: %v", err))
			return
		}
	} else {
		var err error
		workdir, repo, branch, cleanupGit, err = ensureGitWorkdir(ctx, p)
		if err != nil {
			e.finish(p, "", "", "failed", fmt.Sprintf("git: %v", err))
			return
		}
		// The cleanup runs AFTER the finish report — a hang here (repo lock
		// contention with the daemon's completion worktrees) stalls the
		// sidecar's hottest window. Probe it: the timeout keeps the process
		// responsive and the log line tells us where the stall was.
		defer func() {
			done := make(chan struct{})
			go func() { cleanupGit(); close(done) }()
			select {
			case <-done:
				cliLogf("exec: run %s git cleanup done", p.RunID)
			case <-time.After(60 * time.Second):
				cliLogf("exec: run %s git cleanup TIMED OUT after 60s (worktree left for the daemon's sweeps)", p.RunID)
			}
		}()
	}

	// Scratch projects layer their inputs: project-level materials/assets are
	// pinned per goal and linked into the sandbox as materials/ and assets/.
	// A fetch/copy failure is terminal (the brief's paths would otherwise be
	// dead). Assets version 0 is the empty baseline; promotions move current.
	if p.Scratch && !p.Proc {
		inputs, err := prepareProjectInputs(ctx, p)
		if err != nil {
			e.finish(p, "", "", "failed", "inputs: "+err.Error())
			return
		}
		if err := linkGoalInputs(workdir, inputs); err != nil {
			e.finish(p, "", "", "failed", "inputs: "+err.Error())
			return
		}
		if p.Env == nil {
			p.Env = map[string]string{}
		}
		if inputs.MaterialsDir != "" {
			p.Env["WORKLOOP_MATERIALS_DIR"] = filepath.Join(workdir, "materials")
		}
		p.Env["WORKLOOP_ASSETS_DIR"] = filepath.Join(workdir, "assets")
	}

	// The analysis run's only output is a file; the artifact directory is
	// opaque to the agent, so it must be named explicitly (the processor
	// branch above does the same for its artifacts).
	if p.Role == "analysis" && len(p.ArtifactFiles) > 0 {
		// The workdir can outlive an attempt: scratch goal dirs are durable by
		// design, and a same-runID re-dispatch after a hard crash reuses the
		// worktree. An earlier attempt's decision file must never be uploaded
		// as THIS attempt's verdict — clear it before the agent starts.
		for _, f := range p.ArtifactFiles {
			if err := os.Remove(filepath.Join(workdir, f)); err != nil && !os.IsNotExist(err) {
				cliLogf("exec: run %s: stale artifact %s not cleared: %v — a leftover file may be uploaded as this attempt's verdict", p.RunID, f, err)
			}
		}
		p.Prompt += fmt.Sprintf("\n\nThe artifact files' ABSOLUTE directory: %s\n(Write %s there with your file tools; do NOT guess the working directory.)\n",
			workdir, strings.Join(p.ArtifactFiles, ", "))
	}

	// The agent's persona (pushed via config.push) rides AGENTS.md in the
	// workdir — the runtime loads it natively. The run's CONTEXT layer
	// (platform background, goal, team, role contract, tool surface —
	// shipped in the dispatch) is persona material too and is staged into
	// the same file; the prompt carries the task only.
	pushedProfile := stageRunProfile(ctx, p, workdir)
	if !p.Proc {
		// Skills ride the workdir too (project-level): staged from the
		// pushed dir under their ORIGINAL names — the user's own global
		// skills are never touched. Scratch workdirs are platform-owned
		// and wiped first so deselected skills disappear; repo workdirs
		// are overwrite-only (the repo may have its own files there).
		// The dir comes from the machine's probe report (dispatch);
		// '' = legacy daemon — fall back to the local CLI mapping.
		subdir := p.ProjectSkillsDir
		if subdir == "" {
			subdir = skillSubdir(p.ACPSpawn[0])
		}
		copyAgentSkills(p.AgentID, workdir, subdir, p.Scratch)
	}

	// openSession spawns the CLI and opens its ACP session (used for the
	// initial open AND the post-resume fallback). The spawn itself was a
	// BLACK BOX: no start line, no elapsed time, no executable path, no
	// memory context — an incident where the process vanished mid-spawn had
	// nothing to correlate. Every phase is now timed and logged.
	openSession := func(stage string) (proto.Session, error) {
		spawnStart := time.Now()
		rssBefore := selfRSS()
		if e.spawnSlots != nil {
			waitStart := time.Now()
			select {
			case e.spawnSlots <- struct{}{}:
				defer func() { <-e.spawnSlots }()
				if waited := time.Since(waitStart); waited > time.Second {
					cliLogf("exec: run %s spawn[%s] waited %s for a machine spawn slot", p.RunID, stage, waited.Round(time.Millisecond))
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		cliLogf("exec: run %s spawn[%s] starting: %s (%d arg(s), cwd=%s, rss=%s)",
			p.RunID, stage, p.ACPSpawn[0], len(p.ACPSpawn)-1, workdir, rssBefore)
		conn, err := runtime.Open(ctx, runtime.Spec{
			Transport:  "stdio",
			Executable: p.ACPSpawn[0],
			Args:       p.ACPSpawn[1:],
			Env:        p.Env,
			Cwd:        workdir,
			CgroupFD:   e.cgroupFD,
		}, e.buildEnv(p, workdir))
		if err != nil {
			cliLogf("exec: run %s spawn[%s] FAILED after %s (rss=%s): %v",
				p.RunID, stage, time.Since(spawnStart).Round(time.Millisecond), selfRSS(), err)
			return nil, fmt.Errorf("runtime: %w", err)
		}
		spawnDur := time.Since(spawnStart)
		backend := &acpbackend.Backend{}
		// autopermit answers the CLI's permission requests (allow the
		// strongest option) and implements the delegated fs/terminal RPCs
		// — the machine runs autonomously, nobody clicks "allow", and the
		// platform judges the OUTCOME, not individual tool calls (live:
		// an unhandled permission request came back as "The user rejected
		// permission" and killed the agent's work).
		sessStart := time.Now()
		sess, err := backend.OpenSession(ctx, execSessionSpec(p, conn, workdir))
		if err != nil {
			_ = conn.Close()
			cliLogf("exec: run %s ACP session[%s] open FAILED after spawn+%s: %v",
				p.RunID, stage, time.Since(sessStart).Round(time.Millisecond), err)
			return nil, fmt.Errorf("session: %w", err)
		}
		cliLogf("exec: run %s spawn[%s] ready in %s (spawn %s + session %s, rss=%s, session=%s)",
			p.RunID, stage, time.Since(spawnStart).Round(time.Millisecond),
			spawnDur.Round(time.Millisecond), time.Since(sessStart).Round(time.Millisecond),
			selfRSS(), shortSHA(sess.SessionID()))
		return sess, nil
	}

	sess, err := openSession("initial")
	if err != nil {
		if ctx.Err() != nil {
			e.finish(p, "", "", "cancelled", "cancelled while waiting for a machine spawn slot or opening the session")
			return
		}
		// The spawn failed — likely an uninstalled CLI. Re-probe and push
		// a fresh report so the platform marks the runtime absent and
		// stops dispatching to it (multica's runtime_not_found recovery,
		// without waiting for the periodic probe).
		e.reprobeAfterSpawnFailure()
		e.finish(p, "", "", "failed", err.Error())
		return
	}
	sessionID = sess.SessionID()

	// Session resume (multica-style): a prior session id resolves ONLY in
	// the exact workdir it was recorded against — agent CLI session stores
	// are keyed by cwd. Mismatch: drop the pointer and say so in the
	// prompt (never silently restart). Load failure: the CLI's fresh
	// process cannot resolve the id — continue on the fresh session; the
	// cwd-keyed project store still gives partial continuity.
	resumed := false
	if p.PriorSessionID != "" && !p.Proc {
		if p.PriorWorkDir == workdir {
			// Mutual exclusion: one session, one in-flight run. A prior
			// run that the daemon expired while its exec kept running
			// still HOLDS the session — resuming it collides two runs on
			// one conversation (live: the collision's killed turn left a
			// poisoned history).
			e.mu.Lock()
			_, held := e.sessions[p.PriorSessionID]
			e.mu.Unlock()
			if held {
				cliLogf("exec: run %s prior session %s still in flight — continuing fresh", p.RunID, shortSHA(p.PriorSessionID))
			} else if err := sess.LoadSession(ctx, p.PriorSessionID); err != nil {
				cliLogf("exec: run %s session/load %s failed: %v — continuing fresh", p.RunID, shortSHA(p.PriorSessionID), err)
			} else {
				resumed = true
				e.mu.Lock()
				e.sessions[p.PriorSessionID] = p.RunID
				e.mu.Unlock()
				cliLogf("exec: run %s session resumed (%s)", p.RunID, shortSHA(p.PriorSessionID))
			}
		} else {
			p.Prompt += "\n\nYour previous session could not be resumed: the working directory for this turn differs from the recorded one — you are starting fresh in this workspace."
			cliLogf("exec: run %s prior session dropped (workdir %s != prior %s)", p.RunID, workdir, p.PriorWorkDir)
		}
	}

	// Probe like the git cleanup: a session close that hangs (child process
	// refusing to die) must not stall the sidecar.
	defer func() {
		done := make(chan struct{})
		go func() { sess.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			cliLogf("exec: run %s session close TIMED OUT after 30s", p.RunID)
		}
	}()

	// Ack the daemon: execution really started (run.claimed — the review
	// window's "审查中" flip hangs on it). A lost ack is NOT a lost run: the
	// daemon's 60s pickup timeout cannot tell the two apart, so name the
	// consequence here (the daemon side logs the same ambiguity).
	//
	// The ack carries the session we just opened (issue #42): the daemon
	// persists it immediately, so the resume pointer exists WHILE the run is
	// live — not only after run.finished. A run killed mid-turn now leaves a
	// resumable session and the UI/platform can see the run really started.
	if err := callRPC(e.peer, link.MethodRunClaimed, link.RunClaimedParams{
		RunID:     p.RunID,
		SessionID: sessionID,
		WorkDir:   workdir,
	}, nil, 15*time.Second); err != nil {
		cliLogf("exec: run %s claimed ack failed: %v — the run IS executing here; the daemon may time the dispatch out at 60s or re-serve it (deduped)", p.RunID, err)
	}

	run, err := sess.Prompt(ctx, p.Prompt)
	if err != nil && resumed {
		// A resumed session can be POISONED by a killed turn: the CLI's
		// persisted history carries an empty assistant message and EVERY
		// future prompt on the session fails (live: "message at position
		// 26 with role 'assistant' must not be empty" burned the attempt).
		// Fall back to a fresh session ONCE — the workdir continuity
		// survives, only the conversation memory is lost.
		cliLogf("exec: run %s prompt failed on resumed session (%v) — reopening fresh", p.RunID, err)
		sess.Close()
		sess, err = openSession("fresh-after-resume")
		if err != nil {
			e.finish(p, workdir, "", "failed", "fresh session after resume: "+err.Error())
			return
		}
		sessionID = sess.SessionID()
		run, err = sess.Prompt(ctx, p.Prompt)
	}
	if err != nil {
		e.finish(p, workdir, sessionID, "failed", fmt.Sprintf("prompt: %v", err))
		return
	}

	// Event pump: per-run monotonic seq, batched every ~100ms (or 64
	// events) — the per-token stream must not become per-token frames.
	// LOSS ACCOUNTING: a batch that fails to send is LOST (events have no
	// stash — only the terminal report does), so count the dropped events and
	// say so on recovery and at run end. The old code logged the first failure
	// and suppressed everything after, making a transcript-shaped hole
	// indistinguishable from a quiet run.
	seq := int64(0)
	buf := []link.RunEvent{}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	flushErrLogged := false
	lossEvents, lossBatches := 0, 0 // since the last recovery
	var lossFirstAt time.Time
	var lossTotal int // cumulative for the run (survives recoveries)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		err := e.peer.Notify(ctx, link.MethodRunEventBatch, link.RunEventBatchParams{
			RunID: p.RunID, SeqStart: buf[0].Seq, Events: buf,
		})
		if err != nil {
			lossEvents += len(buf)
			lossBatches++
			lossTotal += len(buf)
			if lossFirstAt.IsZero() {
				lossFirstAt = time.Now()
			}
			if !flushErrLogged {
				// First failure only — a dead link would otherwise flood the
				// log every 100ms.
				cliLogf("exec: run %s event batch failed (seq %d..%d, %d events): %v — %d event(s) LOST so far",
					p.RunID, buf[0].Seq, buf[len(buf)-1].Seq, len(buf), err, lossTotal)
				flushErrLogged = true
			}
		} else if lossEvents > 0 {
			cliLogf("exec: run %s event stream recovered after %s — %d event(s) in %d batch(es) lost and never delivered (run total %d)",
				p.RunID, time.Since(lossFirstAt).Round(time.Second), lossEvents, lossBatches, lossTotal)
			lossEvents, lossBatches = 0, 0
			lossFirstAt = time.Time{}
			flushErrLogged = false
		}
		buf = nil
	}
	defer func() {
		flush()
		if lossTotal > 0 {
			cliLogf("exec: run %s ended with %d event(s) NEVER delivered to the daemon (transcript gap on the platform)", p.RunID, lossTotal)
		}
	}()
loop:
	for {
		select {
		case ev, ok := <-run.Events:
			if !ok {
				flush()
				break loop
			}
			seq++
			buf = append(buf, link.RunEvent{
				Seq: seq, Kind: string(ev.Type), Text: ev.Text,
				Tool: ev.Tool, CallID: ev.CallID, Input: ev.Input, Output: ev.Output,
				ContextUsed: ev.ContextUsed, ContextSize: ev.ContextSize,
				CostUSD: ev.CostUSD, Currency: ev.Currency,
				TokensIn: ev.TokensIn, TokensOut: ev.TokensOut,
				TokensThought: ev.TokensThought, TokensCached: ev.TokensCached,
				TokensTotal: ev.TokensTotal,
			})
			if len(buf) >= 64 {
				flush()
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			_ = sess.Cancel(context.Background())
			// Forced handoff/stop: capture the still-uncommitted WIP BEFORE
			// the terminal report — the successor gets a different worktree,
			// and this list is its only view of what was in flight.
			snapshot := captureWorktreeSnapshot(ctx, workdir, branch, p)
			e.finishWithSnapshot(p, workdir, sessionID, "cancelled", "cancelled by platform", snapshot)
			return
		}
	}

	result, ok := <-run.Result
	if !ok {
		snapshot := captureWorktreeSnapshot(ctx, workdir, branch, p)
		e.finishWithSnapshot(p, workdir, sessionID, "failed", "backend closed result channel", snapshot)
		return
	}
	status := "completed"
	switch result.Status {
	case proto.StatusFailed, proto.StatusAborted:
		status = "failed"
	case proto.StatusCancelled:
		status = "cancelled"
	}
	// A non-completed run never reached commitAndPush: capture its WIP so a
	// handoff successor (or a retry) can see what was left behind. Completed
	// runs skip this — their state is already published on the branch.
	if status != "completed" {
		snapshot := captureWorktreeSnapshot(ctx, workdir, branch, p)
		e.finishWithSnapshot(p, workdir, sessionID, status, result.Output, snapshot)
		return
	}
	headSHA := ""
	// Analysis is READ-ONLY on the repository: its decision file is uploaded
	// as an artifact, never published as a commit.
	if !p.Scratch && !p.Proc && p.Role != "analysis" {
		sha, err := commitAndPush(context.Background(), p, workdir, repo, branch, p.RunID, pushedProfile)
		if err != nil {
			cliLogf("exec: run %s commit/push failed: %v", p.RunID, err)
			// The "completed" result could not be published, so this is now a
			// failed terminal: its staged/WIP state is exactly the handoff
			// forensics the next owner needs.
			snapshot := captureWorktreeSnapshot(ctx, workdir, branch, p)
			e.finishWithSnapshot(p, workdir, sessionID, "failed", "commit/push: "+err.Error(), snapshot)
			return
		}
		if sha != "" {
			cliLogf("exec: run %s pushed %s → workloop/%s", p.RunID, shortSHA(sha), branch)
		}
		headSHA = sha
	}
	// Declared outputs are validated + frozen BEFORE the terminal report: a
	// required file that was never produced is a failed run, not a green
	// "completed" with missing evidence. Optional artifacts are collected
	// when present. Uploaded content is the snapshot the daemon freezes.
	nodeArtifacts, aerr := collectNodeArtifacts(workdir, p.ExpectedArtifacts)
	if aerr != nil {
		cliLogf("exec: run %s artifact contract failed: %v", p.RunID, aerr)
		snapshot := captureWorktreeSnapshot(ctx, workdir, branch, p)
		e.finishWithSnapshot(p, workdir, sessionID, "failed", "artifacts: "+aerr.Error(), snapshot)
		return
	}
	// result.Output is empty for a completed agent run (the output stream is
	// internal — chat_message; the agent communicates via goal comment). For
	// a failed/cancelled run it carries the error/stderr (the platform stamps
	// it into result_summary + writes a system failure comment).
	// Processor runs upload their FILE results (the platform reads
	// structured side effects, never agent stdout). Digest goal runs too:
	// the dispatch lists the goal-directory files (manifest + articles) the
	// daemon collects — same channel, not a processor run.
	finishParams := link.RunFinishedParams{RunID: p.RunID, Status: status, Summary: result.Output, Token: p.Token, HeadSHA: headSHA, SessionID: sessionID, WorkDir: workdir, NodeArtifacts: nodeArtifacts, ArtifactsChecked: len(p.ExpectedArtifacts) > 0}
	if (p.Proc || len(p.ArtifactFiles) > 0) && status == "completed" {
		finishParams.Artifacts = map[string]string{}
		for _, f := range p.ArtifactFiles {
			if b, err := os.ReadFile(filepath.Join(workdir, f)); err == nil {
				finishParams.Artifacts[f] = string(b)
			}
		}
	}
	if err := callRPC(e.peer, link.MethodRunFinished, finishParams, nil, 30*time.Second); err != nil {
		// A lost terminal report would leave the run 'running' until the
		// daemon restarts — stash it for the next register.
		cliLogf("exec: run %s → %s report undeliverable (%v) — stashing for the next register", p.RunID, status, err)
		stashPendingReport(finishParams)
		return
	}
	cliLogf("exec: run %s → %s", p.RunID, status)
}

// finish uploads run.finished — the daemon runs Finish + reconcile. If the
// link is down at this exact moment, the report is STASHED to disk and
// flushed on the next successful register (a lost terminal report would
// leave the run hanging 'running' until the daemon restarts). The report
// echoes the dispatch's per-run TOKEN: the daemon swallows stale reports
// (an exec killed before a daemon restart must not cancel the attempt the
// daemon re-dispatched after recovery).
func (e *executor) finish(p link.RunDispatchParams, workdir, sessionID, status, summary string) {
	e.finishWithSnapshot(p, workdir, sessionID, status, summary, "")
}

// finishWithSnapshot is finish plus the handoff forensics bundle captured on
// the machine. The bundle rides RunFinishedParams (and therefore the
// stashed-pending-report path) unchanged.
func (e *executor) finishWithSnapshot(p link.RunDispatchParams, workdir, sessionID, status, summary, snapshot string) {
	report := link.RunFinishedParams{RunID: p.RunID, Status: status, Summary: summary, Token: p.Token, SessionID: sessionID, WorkDir: workdir, WorktreeSnapshot: snapshot}
	err := callRPC(e.peer, link.MethodRunFinished, report, nil, 30*time.Second)
	if err == nil {
		cliLogf("exec: run %s → %s", p.RunID, status)
		return
	}
	cliLogf("exec: run %s → %s report undeliverable (%v) — stashing for the next register", p.RunID, status, err)
	stashPendingReport(report)
}

// shortSHA trims a commit sha for log lines.
func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// selfRSS reports this process's resident set size (Linux /proc; "" where the
// file does not exist). Spawn-time memory pressure was invisible in the
// incident — a sidecar that dies while spawning a heavy CLI leaves no RSS
// context, so sample it around every spawn and stamp it into the log line.
func selfRSS() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "n/a"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:"))
		}
	}
	return "n/a"
}

// pendingReportFile is where unreported terminal states wait for the next
// connection.
func pendingReportFile() string {
	return paths.PendingReports()
}

// pendingReportsMu serializes every read-modify-write of the stash file.
// Two writers share it: stashPendingReport runs on each run's exec goroutine,
// flushPendingReports on the link goroutine. Without the lock a report stashed
// while a flush was mid-cycle was overwritten and never delivered (the run
// then stayed 'running' with no error anywhere), and two concurrent saves
// wrote the same temp path.
var pendingReportsMu sync.Mutex

// stashPendingReport appends a terminal report that could not be delivered.
// EVERY failure is logged: a stash that silently fails to write means the run
// stays 'running' on the platform forever (the exact incident symptom — the
// platform had no terminal report and no machine-side error).
func stashPendingReport(p link.RunFinishedParams) {
	pendingReportsMu.Lock()
	defer pendingReportsMu.Unlock()
	reports, err := loadPendingReports()
	if err != nil && !os.IsNotExist(err) {
		// A corrupt stash must NOT be silently replaced: preserve it aside so
		// the reports it holds (runs already stuck 'running') stay recoverable,
		// and say so.
		bad := pendingReportFile() + ".corrupt-" + time.Now().Format("20060102-150405")
		if rerr := os.Rename(pendingReportFile(), bad); rerr != nil {
			cliLogf("exec: run %s pending-report stash UNREADABLE (%v) and could not be moved aside (%v) — new report will overwrite it",
				p.RunID, err, rerr)
		} else {
			cliLogf("exec: run %s pending-report stash UNREADABLE (%v) — preserved as %s", p.RunID, err, bad)
		}
		reports = nil
	}
	reports = append(reports, p)
	if err := savePendingReports(reports); err != nil {
		// The terminal report is GONE: the run will sit 'running' until the
		// daemon restarts. This is the loudest failure in the sidecar.
		cliLogf("exec: run %s TERMINAL REPORT LOST (%s=%s) — stash write failed: %v; the run will stay 'running' on the platform",
			p.RunID, p.Status, p.Summary, err)
		return
	}
	cliLogf("exec: run %s → %s stashed (%d report(s) pending)", p.RunID, p.Status, len(reports))
}

func loadPendingReports() ([]link.RunFinishedParams, error) {
	b, err := os.ReadFile(pendingReportFile())
	if err != nil {
		return nil, err
	}
	var out []link.RunFinishedParams
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", pendingReportFile(), err)
	}
	return out, nil
}

// savePendingReports persists the stash (atomically: write-then-rename, so a
// crash mid-write cannot shred the previous stash). Returns the error — every
// caller either reports it or propagates it.
func savePendingReports(reports []link.RunFinishedParams) error {
	dir := filepath.Dir(pendingReportFile())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if len(reports) == 0 {
		if err := os.Remove(pendingReportFile()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", pendingReportFile(), err)
		}
		return nil
	}
	b, err := json.MarshalIndent(reports, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %d report(s): %w", len(reports), err)
	}
	// A UNIQUE temp path: a shared ".tmp" made two concurrent savers clobber
	// each other's bytes and race on the rename.
	f, err := os.CreateTemp(dir, "pending-report-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	// 0644 on the final file: CreateTemp creates 0600.
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, pendingReportFile()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return nil
}

// flushPendingReports re-sends stashed terminal reports over a fresh link
// (called after a successful register). Leftovers stay stashed. Successes now
// go to cli.log (they were stdout-only, i.e. invisible under nohup) and
// failures name the run instead of being counted silently.
func flushPendingReports(peer *link.Peer) {
	pendingReportsMu.Lock()
	reports, err := loadPendingReports()
	pendingReportsMu.Unlock()
	if err != nil {
		if !os.IsNotExist(err) {
			cliLogf("exec: pending-report stash unreadable — %d report(s) may be stuck: %v", len(reports), err)
		}
		return
	}
	if len(reports) == 0 {
		return
	}
	cliLogf("exec: flushing %d stashed terminal report(s) after register", len(reports))
	// Deliver WITHOUT the lock (each call can block 30s), remembering which
	// runs were accepted. The stash is then re-read under the lock and only
	// those entries removed — a report stashed meanwhile is preserved instead
	// of being overwritten by a stale write-back.
	delivered := map[string]bool{}
	for _, r := range reports {
		if err := callRPC(peer, link.MethodRunFinished, r, nil, 30*time.Second); err != nil {
			cliLogf("exec: stashed report for run %s (%s) still undeliverable: %v", r.RunID, r.Status, err)
			continue
		}
		delivered[r.RunID] = true
		cliLogf("exec: flushed stashed report for run %s (%s)", r.RunID, r.Status)
	}
	if len(delivered) == 0 {
		return // everything is still stashed; nothing to rewrite
	}
	pendingReportsMu.Lock()
	cur, cerr := loadPendingReports()
	if cerr != nil && !os.IsNotExist(cerr) {
		pendingReportsMu.Unlock()
		cliLogf("exec: pending-report stash UNREADABLE after flush — %d delivered report(s) stay queued: %v", len(delivered), cerr)
		return
	}
	keep := cur[:0]
	for _, r := range cur {
		if !delivered[r.RunID] {
			keep = append(keep, r)
		}
	}
	serr := savePendingReports(keep)
	pendingReportsMu.Unlock()
	if serr != nil {
		// Logged for BOTH outcomes: an empty rewrite that cannot remove the
		// file leaves delivered reports to be re-sent forever.
		cliLogf("exec: could not rewrite the pending-report stash (%d left): %v", len(keep), serr)
	} else if len(keep) == 0 {
		cliLogf("exec: pending-report stash drained — all %d delivered report(s) cleared", len(delivered))
	}
}

// agentProfileDir is where config.push lands the agent's AGENTS.md
// (~/.workloop/agents/<agentID>/).
func agentProfileDir(agentID string) string {
	return paths.AgentProfileDir(agentID)
}

// writeAgentProfile persists the pushed system prompt as AGENTS.md
// ((empty) removes the file — an empty prompt leaves no profile).
func writeAgentProfile(agentID, systemPrompt string) error {
	dir := agentProfileDir(agentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "AGENTS.md")
	if strings.TrimSpace(systemPrompt) == "" {
		_ = os.Remove(path)
		return nil
	}
	return os.WriteFile(path, []byte(systemPrompt), 0o644)
}

// stageRunProfile writes THIS run's identity into the workdir's AGENTS.md —
// a per-run REWRITE, never a merge with on-disk history (F3, 身份唯一性).
//
// The working directory is shared across runs by different agents (owner,
// sub-goal executor, handoff successor) and by the same agent under
// different roles. The old append-only merge let a PREVIOUS run's persona +
// fixed block survive into the next run, so the executor read a
// predecessor's role contract as its own — the identity-hijack bug: a
// verifier woke to the executor's "You implement this work item" contract,
// and every re-run layered the whole fixed block again. A run's identity
// must come from THIS run alone:
//
//   - scratch workdirs are platform-owned: AGENTS.md is rewritten
//     WHOLESALE as this run's PersonaPrefix + persona + RunProfile;
//     nothing on disk survives the spawn.
//   - git workdirs keep the REPO's AGENTS.md (the COMMITTED HEAD version —
//     the project's ground truth, never clobbered) and replace everything
//     the platform layered after it with this run's persona + RunProfile;
//     worktree leftovers from previous runs (stale fixed blocks, a
//     predecessor's persona) are discarded.
//
// Returns the platform-written suffix actually staged ("" when nothing
// was) so commitAndPush can recognize and exclude AGENTS.md from the
// change commit.
func stageRunProfile(ctx context.Context, p link.RunDispatchParams, workdir string) string {
	personaB, _ := os.ReadFile(filepath.Join(agentProfileDir(p.AgentID), "AGENTS.md"))
	parts := make([]string, 0, 3)
	if prefix := strings.TrimSpace(p.PersonaPrefix); prefix != "" {
		parts = append(parts, prefix)
	}
	if persona := strings.TrimSpace(string(personaB)); persona != "" {
		parts = append(parts, persona)
	}
	block := strings.Join(parts, "\n\n")
	if rp := strings.TrimSpace(p.RunProfile); rp != "" {
		if block != "" {
			block += "\n\n"
		}
		block += rp
	}
	agentsMD := filepath.Join(workdir, "AGENTS.md")
	// The repo-owned baseline: the COMMITTED AGENTS.md on the worktree's
	// HEAD. Anything beyond it in the worktree file is platform-written
	// (the old code appended without markers) and gets replaced, not
	// preserved. Scratch workdirs have no repo — platform-owned whole.
	base := ""
	if !p.Scratch {
		if out, err := runGit(ctx, workdir, "show", "HEAD:AGENTS.md"); err == nil {
			base = strings.TrimSpace(out)
		}
	}
	switch {
	case block == "" && base == "":
		// Nothing platform-owned this run and no repo baseline: clear any
		// stale platform file outright.
		if _, err := os.Stat(agentsMD); err == nil {
			_ = os.Remove(agentsMD)
			cliLogf("exec: run %s stageRunProfile: removed stale AGENTS.md (no persona, no RunProfile) → %s", p.RunID, agentsMD)
		}
		return ""
	case block == "":
		// Nothing to stage: restore the repo baseline alone (the platform
		// adds nothing this run).
		_ = os.WriteFile(agentsMD, []byte(base+"\n"), 0o644)
		cliLogf("exec: run %s stageRunProfile: no persona/RunProfile — restored repo AGENTS.md (%d bytes) → %s", p.RunID, len(base), agentsMD)
		return ""
	}
	content := block
	if base != "" {
		content = base + "\n\n" + block
	}
	_ = os.WriteFile(agentsMD, []byte(content), 0o644)
	cliLogf("exec: run %s stageRunProfile: staged %d bytes%s → %s", p.RunID, len(block),
		map[bool]string{true: " below repo AGENTS.md", false: ""}[base != ""], agentsMD)
	return block
}

// machineSkillRoot is where config.push lands an agent's skill packages on
// the machine (~/.workloop/skills/<agentID>/<skillName>/...) — the
// platform-managed staging dir; the executor copies them into each run's
// workdir at spawn.
func machineSkillRoot(agentID string) string {
	return paths.MachineSkillRoot(agentID)
}

// skillSubdir maps a probed CLI (the acp_spawn executable) to its
// project-level skill directory inside a run workdir — the legacy-daemon
// fallback when the dispatch carries no ProjectSkillsDir. Project skills
// load from cwd — no global install, no collision with the user's own
// skills.
func skillSubdir(cli string) string {
	base := filepath.Base(cli)
	switch {
	case strings.HasPrefix(base, "opencode"):
		return ".opencode/skill"
	case strings.HasPrefix(base, "claude"):
		return ".claude/skills"
	default:
		return ".agents/skills" // the AgentSkills standard (npx skills add)
	}
}

// skillManagedMarker marks a workdir skill dir as platform-copied:
// copyAgentSkills writes it into every dir it copies; removeStaleSkillCopies
// removes ONLY marker-carrying dirs. The repository's own skill dirs (no
// marker) are never touched.
const skillManagedMarker = ".workloop-managed"

// copyAgentSkills stages the agent's pushed skill packages into the
// workdir's project-level skill directory. wipe removes the target subdir
// first (platform-owned scratch workdirs — a full projection of the staging
// set). Repo workdirs overwrite + deselect-clean: every copied dir carries
// skillManagedMarker, so dirs the platform previously copied but that are no
// longer in the staging set (the skill was deselected) are removed — without
// the cleanup a deselected skill kept loading from the stale workdir copy;
// the repository's own dirs (no marker) are preserved.
func copyAgentSkills(agentID, workdir, subdir string, wipe bool) {
	root := machineSkillRoot(agentID)
	entries, err := os.ReadDir(root)
	if err != nil {
		cliLogf("exec: copyAgentSkills agent=%s: no staging dir %s (no skills pushed)", agentID, root)
		return // no skills pushed — nothing to stage
	}
	// count skill subdirs (skip files)
	var skillDirs []string
	for _, ent := range entries {
		if ent.IsDir() {
			skillDirs = append(skillDirs, ent.Name())
		}
	}
	target := filepath.Join(workdir, subdir)
	cliLogf("exec: copyAgentSkills agent=%s: %d skill(s) %v → %s (wipe=%v)", agentID, len(skillDirs), skillDirs, target, wipe)
	if wipe {
		_ = os.RemoveAll(target)
	} else {
		removeStaleSkillCopies(target, skillDirs)
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		src := filepath.Join(root, ent.Name())
		dst := filepath.Join(target, ent.Name())
		_ = filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return nil // never follow symlinks
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			out := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return nil
			}
			_ = os.WriteFile(out, b, 0o644)
			return nil
		})
		// Mark the copy platform-owned: the next non-wipe run may remove it
		// when the skill is no longer in the staging set.
		_ = os.WriteFile(filepath.Join(dst, skillManagedMarker),
			[]byte("platform-managed by workloop — removed automatically when the skill is deselected\n"), 0o644)
	}
}

// removeStaleSkillCopies deletes deselected platform skill copies from a
// non-wipe (repo) workdir: dirs carrying skillManagedMarker that are no
// longer in the machine staging set. The repository's own dirs are never
// touched (no marker). Best-effort — a failed removal leaves the copy; the
// next run retries.
func removeStaleSkillCopies(target string, current []string) {
	entries, err := os.ReadDir(target)
	if err != nil {
		return // no target dir yet — nothing stale
	}
	live := make(map[string]bool, len(current))
	for _, n := range current {
		live[n] = true
	}
	removed := 0
	for _, ent := range entries {
		if !ent.IsDir() || live[ent.Name()] {
			continue
		}
		dir := filepath.Join(target, ent.Name())
		if _, err := os.Stat(filepath.Join(dir, skillManagedMarker)); err != nil {
			continue // no marker — the repository's own dir, keep it
		}
		if err := os.RemoveAll(dir); err == nil {
			removed++
		}
	}
	if removed > 0 {
		cliLogf("exec: copyAgentSkills: removed %d deselected skill dir(s) from %s", removed, target)
	}
}

// machineProcWorkdir is where a processor run works on the machine.
func machineProcWorkdir(runID string) string {
	return paths.Proc(runID)
}

// scratchWorkdir derives the goal's writable sandbox
// (runs/scratch/<domain>/goals/<goalID>/work; sub-goals under work/sg/<id>).
// Project inputs live one level up and are linked into the sandbox.
func scratchWorkdir(p link.RunDispatchParams) (string, error) {
	if err := ensureProjectOwner(paths.ScratchDomain(p.ProjectID), p.ProjectID); err != nil {
		return "", err
	}
	base := paths.ScratchGoalWork(p.ProjectID, p.GoalID)
	if p.SubGoalID != "" {
		base = filepath.Join(base, "sg", p.SubGoalID)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	return base, nil
}

// buildEnv assembles the spawn environment: base + runtime/agent env +
// the run context (CLI 回调 + token) + a PATH entry pointing at an
// `workloop` shim of this binary (the agent's terminal must find the CLI).
func (e *executor) buildEnv(p link.RunDispatchParams, workdir string) []string {
	env := os.Environ()
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	shimDir, err := ensureWorkLoopShim()
	if err == nil && shimDir != "" {
		env = append(env, "PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	env = append(env,
		"WORKLOOP_SERVER_URL="+e.serverURL,
		"WORKLOOP_GOAL_ID="+p.GoalID,
		"WORKLOOP_RUN_ID="+p.RunID,
		"WORKLOOP_AGENT_ID="+p.AgentID,
		"WORKLOOP_TOKEN="+p.Token,
		"WORKLOOP_WORKDIR="+workdir,
	)
	// Scratch runs own a persistent project directory: name it explicitly
	// and give reports/ a durable home. Reports MUST NOT live in /tmp (the
	// case report's A9: a 100%-complete report rotted in tmp and the user
	// saw nothing) — the report dir is inside the project dir, survives
	// turns, and is the only place the platform can read evidence from.
	if p.Scratch && workdir != "" {
		reportDir := filepath.Join(workdir, "reports")
		_ = os.MkdirAll(reportDir, 0o755)
		env = append(env,
			"WORKLOOP_GOAL_DIR="+workdir,
			"WORKLOOP_REPORT_DIR="+reportDir,
		)
	}
	return env
}

// ensureWorkLoopShim symlinks this binary as `workloop` under
// ~/.workloop/bin so the agent's terminal has the command (the fixed
// block says "run `workloop help`"). Returns the shim directory.
func ensureWorkLoopShim() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := paths.BinDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	shim := filepath.Join(dir, "workloop")
	if _, err := os.Lstat(shim); err == nil {
		return dir, nil // exists (symlink or binary) — reuse
	}
	_ = os.Remove(shim)
	if err := os.Symlink(exe, shim); err != nil {
		// Fallback: copy the binary (some filesystems lack symlinks).
		if data, rerr := os.ReadFile(exe); rerr == nil {
			if werr := os.WriteFile(shim, data, 0o755); werr != nil {
				return "", werr
			}
			return dir, nil
		}
		return "", err
	}
	return dir, nil
}

// callRPC wraps peer.Call with a bounded ctx (one-shot acks must not hang
// the executor forever).
func callRPC(peer *link.Peer, method string, params, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return peer.Call(ctx, method, params, out)
}

// sanitizeName strips path-hostile characters from a domain name for the
// local directory layout. It MUST mirror the daemon's sanitizeDirName
// (internal/daemon/daemon.go): the daemon embeds ITS computed path into the
// run's AGENTS.md ("your artifacts live in <that dir>") and the agent obeys
// that absolute path over the spawn cwd — a mismatch between the two
// sanitizers makes the agent write its artifacts one directory tree away
// from where the CLI then looks for them (a CJK domain name diverges: the
// old ASCII-only sanitizer produced AI____ while the daemon meant AI知识精选).
func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r >= 0x4e00 && r <= 0x9fff, // CJK unified — kept, like the daemon's
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_-")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		out = "domain"
	}
	return out
}
