package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/proto"
	"github.com/Sinkear/workloop/internal/service"
)

// machineDispatch is the daemon's half of the machine link (CLI 分支
// Phase 2): a registry of live /connect peers keyed by machine id, the
// run dispatch send, the ingestion of claimed/event-batch/finished
// uploads, and the watchdog for dispatched runs.

// RegisterMachinePeer binds a machine's live /connect peer (the server
// calls this after a successful machine.register). A stale connection for
// the same machine is displaced: the CLI reconnects with the SAME
// machine_id, and without this the old link's deferred unregister would
// later evict the NEW peer (identity-checked below) while its lingering
// frames double-report.
func (d *Daemon) RegisterMachinePeer(machineID string, p *link.Peer) {
	d.machineMu.Lock()
	if d.machinePeers == nil {
		d.machinePeers = map[string]*link.Peer{}
	}
	if old, ok := d.machinePeers[machineID]; ok && old != p {
		// Displacement is an incident-relevant event: the machine RECONNECTED
		// (its old link was still registered). Silent before. Wait() must not
		// be used here — it blocks until the old link dies, and this one is
		// still alive; the peer's own logger records the close reason.
		logging.Warnf("chat_incident: displace machine=%s trigger=register — reconnected; displacing the previous live link", machineID)
		old.Close() // stale link — its unregister will no-op (peer identity)
	}
	d.machinePeers[machineID] = p
	d.machineMu.Unlock()
	// A reconnecting machine replaces its peer — but the old link's chats are
	// still bound to the dead peer (the old chatBridge process is gone). Tear
	// them down so pending ACP requests reject instead of hanging. The web can
	// reopen the chat (it reconnects to the same agent → new chat.open over the
	// new peer). This runs on EVERY register (including first connect, which
	// has no chats — the loop is a no-op).
	d.closeChatsForMachine(machineID, "register")
}

// closeChatsForMachine tears down all chats bound to a machine — the
// machine-side chatBridge is dead (link dropped or replaced), so pending
// ACP requests will never get a response. Closing done unblocks the writer
// pump, which closes the web socket — the web's onclose rejects every
// in-flight request. e.close() (which closes the web socket) is called
// AFTER releasing chat.mu — it may block on a write deadline, and holding
// the lock would stall ChatWrite/MachineChatFrame (same pattern as
// MachineChatClosed/CloseChat).
func (d *Daemon) closeChatsForMachine(machineID, trigger string) {
	var toClose []*chatEntry
	var toCloseIDs []string
	d.chat.mu.Lock()
	for id, e := range d.chat.chats {
		if e.machineID == machineID {
			delete(d.chat.chats, id)
			e.closeOnce.Do(func() { close(e.done) })
			toClose = append(toClose, e)
			toCloseIDs = append(toCloseIDs, id)
		}
	}
	d.chat.mu.Unlock()
	if len(toClose) > 0 {
		sort.Strings(toCloseIDs)
		logging.Warnf("chat_incident: teardown machine=%s chats=%s trigger=%s — tearing down %d chat(s) bound to machine %s: the machine-side bridge is gone", machineID, strings.Join(toCloseIDs, ","), trigger, len(toClose), machineID)
	}
	for _, e := range toClose {
		if e.close != nil {
			e.close("machine link dropped or replaced — the chat bridge is gone")
		}
	}
}

// UnregisterMachinePeer drops a machine's peer — ONLY if it is still the
// registered one. The peer identity check keeps a dying stale connection
// from evicting the live replacement (the same machine_id reconnecting
// while the old link is still draining). Chat cleanup runs ONLY when the
// peer is actually evicted (not on a stale drain) — a reconnecting machine's
// chats are cleaned by RegisterMachinePeer, not here.
func (d *Daemon) UnregisterMachinePeer(machineID string, p *link.Peer) {
	d.machineMu.Lock()
	cur, ok := d.machinePeers[machineID]
	if ok && cur == p {
		delete(d.machinePeers, machineID)
	}
	d.machineMu.Unlock()
	if ok && cur == p {
		// This IS the live peer dropping — tear down its chats.
		logging.Warnf("machine: %s went OFFLINE — its link was dropped (runs it was executing will not report back; queued dispatch for it now fails fast)", machineID)
		d.closeChatsForMachine(machineID, "unregister")
	} else {
		// A stale drain: the machine already reconnected. Worth one line —
		// otherwise a link flap looks like nothing happened.
		logging.Infof("machine: stale link for %s drained (a newer link is registered) — nothing evicted", machineID)
	}
	// else: stale drain (a reconnect already replaced this peer) — the new
	// peer's chats were cleaned by RegisterMachinePeer; do nothing here.
}

// MachinePeer returns the machine's live link peer (nil = offline).
func (d *Daemon) MachinePeer(machineID string) *link.Peer {
	d.machineMu.Lock()
	defer d.machineMu.Unlock()
	return d.machinePeers[machineID]
}

// ErrMachineOffline is the refresh path's "the machine is not connected"
// error — the HTTP layer maps it to 409 so the UI can say "offline" instead
// of a generic probe failure.
var ErrMachineOffline = errors.New("machine offline — the machine must run `workloop connect`")

// refreshModelsTimeout bounds one machine-side model re-detection. The
// machine's own catalog probe has a 15s budget (modelsTimeout) and the
// connectivity prompt that follows has a 60s budget (modelPromptTimeout),
// so the daemon has to wait for both plus link latency.
const refreshModelsTimeout = 90 * time.Second

// RefreshRuntimeModels forces the machine to re-detect one CLI's models
// (bypassing its 30-minute cache) and returns the authoritative list. The
// caller (HTTP refresh handler) persists the result on the runtime row.
func (d *Daemon) RefreshRuntimeModels(ctx context.Context, machineID, cli string) (*link.ModelsRefreshResult, error) {
	peer := d.MachinePeer(machineID)
	if peer == nil {
		return nil, ErrMachineOffline
	}
	callCtx, cancel := context.WithTimeout(ctx, refreshModelsTimeout)
	defer cancel()
	var res link.ModelsRefreshResult
	if err := peer.Call(callCtx, link.MethodModelsRefresh, link.ModelsRefreshParams{CLI: cli}, &res); err != nil {
		return nil, fmt.Errorf("machine models refresh: %w", err)
	}
	if res.Models == nil {
		res.Models = []link.ModelInfo{}
	}
	return &res, nil
}

// pendingRun is one dispatch queued for a machine's poll.
type pendingRun struct {
	runID  string
	params link.RunDispatchParams
	enqAt  time.Time
}

// pickupTimeout is how long a dispatch waits in the machine's queue — the
// machine polls every second, so 60s rides out transient one-way stalls
// (a lost poll response is retried a second later) while still failing
// fast on a dead link.
const pickupTimeout = 60 * time.Second

// pollHoldTimeout is how long DequeueMachineDispatchWait holds an empty poll
// before returning: long enough to slash idle-poll RPC volume (~30× fewer
// than 1s ticking), short enough that a lost connection is re-detected
// within the heartbeat window. Must be < pickupTimeout so a held poll can't
// mask a dispatch expiry, and < the CLI's per-call timeout (35s) so the
// response always lands inside the client window.
const pollHoldTimeout = 30 * time.Second

// dispatchToMachine QUEUES an assembled run for the machine's poll
// (PULL model — multica-style: the daemon never writes the dispatch over
// the link; the push direction kept dying in one-way link stalls). The
// machine picks it up via run.poll; a dispatch never picked up within
// pickupTimeout fails the run. On a missing machine the run fails with a
// clear reason (the claim gate keeps offline machines from claiming in
// the first place — this is the narrow race where the machine dropped
// between claim and dispatch).
func (d *Daemon) dispatchToMachine(ctx context.Context, q *service.ClaimedRow, p link.RunDispatchParams, machineID string) {
	if d.MachinePeer(machineID) == nil {
		d.failRun(ctx, q, fmt.Sprintf("machine offline — the machine must run `workloop connect` (machine %s)", machineID))
		return
	}
	// Stamp the ownership anchor BEFORE enqueueing: every /connect report
	// (claimed/events/finished) is checked against run.machine_id — no
	// other machine can complete or pollute this run.
	if _, err := d.st.DB().ExecContext(ctx,
		`UPDATE run SET machine_id=? WHERE id=? AND status='running'`, machineID, q.RunID); err != nil {
		logging.Infof("dispatch: stamp machine %s on run %s: %v", machineID, q.RunID, err)
	}
	d.machineLastEventMu.Lock()
	d.machineRunMachine[q.RunID] = machineID
	d.machineLastEventMu.Unlock()
	d.machinePendingMu.Lock()
	d.machinePending[machineID] = append(d.machinePending[machineID], &pendingRun{runID: q.RunID, params: p, enqAt: time.Now()})
	d.machinePendingMu.Unlock()
	d.wakeMachinePoll(machineID)
	logging.Infof("dispatch: run %s queued for machine %s (role=%s, attempt=%d — poll pickup)", q.RunID, machineID, p.Role, q.Attempt)
	// Unpicked dispatch must not hang the run: expire it after the
	// pickup window (covers a machine that never polls again). The
	// failure fires ONLY when the entry is still queued — a claimed ack
	// arriving inside the window removes it, and the machineRunMachine
	// map alone is NOT proof of non-pickup (it lives until the run
	// finishes; a claimed run must never be failed here).
	go func() {
		<-time.After(pickupTimeout)
		d.machinePendingMu.Lock()
		removed := false
		for i, pr := range d.machinePending[machineID] {
			if pr.runID == q.RunID {
				d.machinePending[machineID] = append(d.machinePending[machineID][:i], d.machinePending[machineID][i+1:]...)
				removed = true
				break
			}
		}
		d.machinePendingMu.Unlock()
		if !removed {
			return
		}
		// The machine may have picked the dispatch up while the claimed
		// ack was lost — cancel it so the orphan exec stops (a killed
		// turn otherwise leaves poisoned history in the CLI's session
		// store, and the NEXT run's resume dies on it).
		// Was there ANY sign the machine started? A claimed ack that was lost
		// on the wire leaves the same evidence as a machine that never polled
		// — except the run may actually be executing on the machine right
		// now, so the reason string must not claim "did not pick up".
		d.machineLastEventMu.Lock()
		_, started := d.machineLastEvent[q.RunID]
		d.machineLastEventMu.Unlock()
		d.enqueueMachineCancel(machineID, link.RunCancelParams{RunID: q.RunID, Reason: "dispatch_timeout"})
		if started {
			logging.Warnf("dispatch: run %s was picked up by machine %s but no claimed ack arrived within %s — cancelling the orphan execution", q.RunID, machineID, pickupTimeout)
			d.failRun(context.Background(), q, fmt.Sprintf("the machine started the run but its claimed acknowledgement was lost within %s — the execution was cancelled on the machine", pickupTimeout))
		} else {
			logging.Warnf("dispatch: run %s was never picked up by machine %s within %s — failing the run", q.RunID, machineID, pickupTimeout)
			d.failRun(context.Background(), q, "the machine did not pick up the dispatch (60s poll timeout)")
		}
	}()
}

// tryDequeue is the lock-held, non-blocking core of run.poll: sweep expired
// entries (failing them), keep the rest, and return the oldest dispatch +
// queued cancels if any. Returns the result and whether it is non-empty
// (Run != nil OR Cancels present) — the caller uses that to decide whether
// to hold for the long-poll wake or return immediately. The mu is taken
// inside; failRun is called with mu released (it may hit the DB / bus).
func (d *Daemon) tryDequeue(machineID string) (link.RunPollResult, bool) {
	var res link.RunPollResult
	d.machinePendingMu.Lock()
	defer d.machinePendingMu.Unlock()
	var kept []*pendingRun
	var expired []*pendingRun
	for _, pr := range d.machinePending[machineID] {
		if time.Since(pr.enqAt) > pickupTimeout {
			expired = append(expired, pr)
			continue
		}
		kept = append(kept, pr)
	}
	d.machinePending[machineID] = kept
	if len(kept) > 0 {
		res.Run = &kept[0].params
	}
	res.Cancels = d.machineCancels[machineID]
	d.machineCancels[machineID] = nil
	// Fail expired entries with mu released (failRun may publish to the bus).
	d.machinePendingMu.Unlock()
	for _, pr := range expired {
		d.failRun(context.Background(), &service.ClaimedRow{RunID: pr.runID}, "the machine did not pick up the dispatch (60s poll timeout)")
	}
	// Re-acquire for the deferred unlock (the deferred unlock runs on return,
	// so the mutex state must be "held" at this point — re-lock).
	d.machinePendingMu.Lock()
	nonEmpty := res.Run != nil || len(res.Cancels) > 0
	return res, nonEmpty
}

// wakeMachinePoll closes the machine's current wake chan (unblocking any
// held DequeueMachineDispatchWait) and installs a fresh chan for the next
// wait. Called after a dispatch or cancel is enqueued. Guarded by
// machinePendingMu.
func (d *Daemon) wakeMachinePoll(machineID string) {
	d.machinePendingMu.Lock()
	defer d.machinePendingMu.Unlock()
	if ch, ok := d.machinePollWake[machineID]; ok && ch != nil {
		close(ch)
	}
	d.machinePollWake[machineID] = make(chan struct{})
}

// pollWakeChan returns the machine's current wake chan, creating one if
// absent. The caller holds the chan reference and selects on it; a
// wakeMachinePoll call will close it. Guarded by machinePendingMu.
func (d *Daemon) pollWakeChan(machineID string) chan struct{} {
	d.machinePendingMu.Lock()
	defer d.machinePendingMu.Unlock()
	ch, ok := d.machinePollWake[machineID]
	if !ok || ch == nil {
		ch = make(chan struct{})
		d.machinePollWake[machineID] = ch
	}
	return ch
}

// DequeueMachineDispatchWait serves the machine's run.poll with a long-poll
// hold: if nothing is queued, block up to pollHoldTimeout (30s) for a
// dispatch/cancel to arrive — woken immediately by wakeMachinePoll. The
// request ctx cancels the hold on connection loss (no leaked goroutines).
// Protocol-compatible with the old DequeueMachineDispatch: an old CLI that
// polls every 1s gets immediate empty returns (tryDequeue is non-blocking);
// a new CLI gets the hold.
func (d *Daemon) DequeueMachineDispatchWait(ctx context.Context, machineID string) link.RunPollResult {
	if res, nonEmpty := d.tryDequeue(machineID); nonEmpty {
		return res
	}
	// Nothing queued — hold for the wake signal, ctx cancel, or timeout.
	wake := d.pollWakeChan(machineID)
	timer := time.NewTimer(pollHoldTimeout)
	defer timer.Stop()
	select {
	case <-wake:
		// A dispatch or cancel was enqueued — try again (may still be empty
		// on a rare race where another poller grabbed it first; return empty).
		res, _ := d.tryDequeue(machineID)
		return res
	case <-ctx.Done():
		return link.RunPollResult{}
	case <-timer.C:
		return link.RunPollResult{}
	}
}

// enqueueMachineCancel queues a run.cancel for the machine's next poll
// (the PULL equivalent of the old push notification).
func (d *Daemon) enqueueMachineCancel(machineID string, c link.RunCancelParams) {
	d.machinePendingMu.Lock()
	d.machineCancels[machineID] = append(d.machineCancels[machineID], c)
	d.machinePendingMu.Unlock()
	d.wakeMachinePoll(machineID)
}

// IngestRunClaimed — the machine's run.claimed ack: publish the bus event
// (the frontend's queued→running flip and the review window's "审查中"
// state hang on it). `mid` is the reporting machine: only the run's own
// machine may ack it, and only while the run is still running.
func (d *Daemon) IngestRunClaimed(ctx context.Context, mid string, p link.RunClaimedParams) *link.RPCError {
	var goalID, agentID, machineID, status string
	var attempt int
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT goal_id, agent_id, attempt, machine_id, status FROM run WHERE id=?`,
		p.RunID).Scan(&goalID, &agentID, &attempt, &machineID, &status); err != nil {
		return &link.RPCError{Code: link.CodeInternal, Message: "unknown run"}
	}
	if machineID != "" && machineID != mid {
		return &link.RPCError{Code: link.CodeForbidden, Message: "not this machine's run"}
	}
	if status != "running" {
		return nil // late ack from a stale exec — the run is already decided
	}
	// Issue #42: persist the session the exec opened (it opens the ACP session
	// before acking). The pointer used to land only at run.finished, so a run
	// killed mid-execution left nothing to resume and the platform had to wait
	// for the idle timeout to call it stuck. Persisting here makes the live
	// run self-describing. Old executors send neither field — the
	// run.finished fallback (IngestRunFinished) still covers them.
	if p.SessionID != "" || p.WorkDir != "" {
		if err := d.runSvc.MarkSession(ctx, p.RunID, p.SessionID, p.WorkDir); err != nil {
			logging.Infof("machine: run %s: persist claimed session: %v", p.RunID, err)
		}
	}
	// The claim IS the delivery ack for the pull queue: retire the pending
	// entry (a lost poll response re-serves; this stops the re-serving),
	// arm the watchdog's activity stamp, and start the watchdog — execution
	// really began only now.
	d.machinePendingMu.Lock()
	for i, pr := range d.machinePending[mid] {
		if pr.runID == p.RunID {
			d.machinePending[mid] = append(d.machinePending[mid][:i], d.machinePending[mid][i+1:]...)
			break
		}
	}
	d.machinePendingMu.Unlock()
	d.machineLastEventMu.Lock()
	d.machineLastEvent[p.RunID] = time.Now()
	d.machineLastEventMu.Unlock()
	d.startMachineWatchdog(p.RunID, mid)
	d.bus.Publish(ctx, events.Event{Topic: "run:claimed", Payload: map[string]any{
		"run_id": p.RunID, "goal_id": goalID, "agent_id": agentID,
		"attempt": attempt, "started_at": time.Now().UTC().Format(time.RFC3339Nano),
	}})
	logging.Infof("machine: run %s claimed (remote execution started)", p.RunID)
	return nil
}

// IngestRunEvents persists a batch of stream events — the machine's
// per-run seq, contiguous within the batch — exactly like the local
// executor's persistEvent, refreshes the watchdog's activity stamp, and
// broadcasts run:event for the live panels. `mid` is the reporting
// machine; batches from any other machine are rejected, and batches for a
// run that is no longer running (a stale exec flushing after a daemon
// restart re-queued it) are dropped.
func (d *Daemon) IngestRunEvents(ctx context.Context, mid string, p link.RunEventBatchParams) *link.RPCError {
	if p.RunID == "" || len(p.Events) == 0 {
		return nil
	}
	// Ownership: the dispatch-time map entry (fast path). Missing = daemon
	// restarted since dispatch — re-derive from the run row and cache.
	d.machineLastEventMu.Lock()
	expect, seen := d.machineRunMachine[p.RunID]
	d.machineLastEventMu.Unlock()
	if !seen {
		var rm, status string
		if err := d.st.DB().QueryRowContext(ctx,
			`SELECT machine_id, status FROM run WHERE id=?`, p.RunID).Scan(&rm, &status); err != nil {
			return &link.RPCError{Code: link.CodeInvalidParams, Message: "unknown run"}
		}
		if status != "running" {
			return nil // stale batch — the run was re-queued for another dispatch
		}
		expect = rm
		d.machineLastEventMu.Lock()
		d.machineRunMachine[p.RunID] = rm
		d.machineLastEventMu.Unlock()
	}
	if expect == "" || expect != mid {
		return &link.RPCError{Code: link.CodeForbidden, Message: "not this machine's run"}
	}
	// Gap detection: the daemon expects contiguous seq per run. A gap means
	// frames were lost (link degradation) — logged; the transcript refill
	// (loadSession) lands in a later phase.
	d.machineLastEventMu.Lock()
	last, seen := d.machineLastSeq[p.RunID]
	if !seen {
		// First batch: the machine's seq starts at 1 — no gap to judge.
	} else if p.SeqStart != last+1 {
		logging.Infof("machine: run %s event seq gap (have %d, got %d) — %d event(s) lost on the wire", p.RunID, last, p.SeqStart, p.SeqStart-last-1)
	}
	d.machineLastSeq[p.RunID] = p.SeqStart + int64(len(p.Events)) - 1
	d.machineLastEvent[p.RunID] = time.Now()
	d.machineLastEventMu.Unlock()

	for _, ev := range p.Events {
		pev := proto.Event{Type: proto.EventType(ev.Kind), Text: ev.Text, Tool: ev.Tool, CallID: ev.CallID, Input: ev.Input, Output: ev.Output,
			ContextUsed: ev.ContextUsed, ContextSize: ev.ContextSize, CostUSD: ev.CostUSD, Currency: ev.Currency,
			TokensIn: ev.TokensIn, TokensOut: ev.TokensOut, TokensThought: ev.TokensThought,
			TokensCached: ev.TokensCached, TokensTotal: ev.TokensTotal}
		broadcast := d.persistEvent(ctx, p.RunID, pev)
		// persistEvent returns a zero event when the update was an
		// aggregated tool-accumulation chunk (already broadcast on its first
		// update) — skip the WS push so the live stream does not duplicate
		// tool calls. Text/thought/first-tool-use/tool-result broadcast.
		if broadcast.Type != "" {
			d.bus.Publish(ctx, events.Event{Topic: "run:event", Payload: map[string]any{
				"run_id": p.RunID, "event": broadcast,
			}})
		}
	}
	return nil
}

// IngestRunFinished — the machine's terminal report. The platform is the
// only authority over run status: the report flows through the normal
// Finish (conditional stamp + reconcile). Before that, a COMPLETED repo
// run gets its gate evaluation (the daemon computes, the goal layer
// judges — the same division as the local path): the machine's transferred
// branch is adopted and diffed, and the fired gates land on the run row.
//
// The report is validated three ways: it must come from the run's OWN
// machine (run.machine_id), carry the run's CURRENT per-run token (a
// stashed report from an exec killed before a daemon restart must not
// finish the re-dispatched attempt), and the run must still be running.
func (d *Daemon) IngestRunFinished(ctx context.Context, mid string, p link.RunFinishedParams) *link.RPCError {
	if p.RunID == "" {
		return &link.RPCError{Code: link.CodeInvalidParams, Message: "run_id is required"}
	}
	var status, token, machineID, kind, runType, projectID, role string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT status, token, machine_id, run_kind, run_type, project_id, COALESCE(role,'') FROM run WHERE id=?`,
		p.RunID).Scan(&status, &token, &machineID, &kind, &runType, &projectID, &role); err != nil {
		return &link.RPCError{Code: link.CodeInvalidParams, Message: "unknown run"}
	}
	if machineID != "" && machineID != mid {
		return &link.RPCError{Code: link.CodeForbidden, Message: "not this machine's run"}
	}
	// The token gates everything that writes run state — including the
	// session pointer. A stale report from a re-claimed run (old token, the
	// run was reset queued then re-claimed with a fresh token) must not
	// overwrite the new run's session pointer. The handoff-cut case (status
	// already 'cancelled', token STILL matches — onGoalAssigned does not
	// rotate the token) is the reason MarkSession lives here, before the
	// status guard: a handoff cut must still record the session the
	// still-running executor was using, or the next owner loses memory.
	if p.Token != "" && p.Token != token {
		logging.Infof("machine: run %s: stale terminal report dropped (token mismatch — the run was re-claimed)", p.RunID)
		return nil
	}
	if kind != "processor" && (p.SessionID != "" || p.WorkDir != "") {
		if err := d.runSvc.MarkSession(ctx, p.RunID, p.SessionID, p.WorkDir); err != nil {
			logging.Infof("machine: run %s: mark session: %v", p.RunID, err)
		}
	}
	// Same handoff-cut rule as MarkSession (决策 6-6 延伸): onGoalAssigned may
	// have already stamped the run 'cancelled' in the claim→register window,
	// but the executor's snapshot is still the forensic record the successor
	// needs — persist it BEFORE the status guard.
	if kind != "processor" && p.WorktreeSnapshot != "" {
		if err := d.runSvc.MarkWorktreeSnapshot(ctx, p.RunID, p.WorktreeSnapshot); err != nil {
			logging.Infof("machine: run %s: mark worktree snapshot: %v", p.RunID, err)
		}
	}
	if status != "running" {
		logging.Infof("machine: run %s: late terminal report (%s) dropped — run is %s", p.RunID, p.Status, status)
		return nil
	}
	// ACK NOW, process in the background: the completion pipeline (branch
	// adoption + fetch retries) ran INSIDE the link handler and the
	// machine's 30s Call raced it (live: "context deadline exceeded" stashes
	// on every finish) — and the daemon's busiest window was exactly when the
	// next dispatch's write timed out. The guards above stay synchronous;
	// everything below is safe to defer (Finish is conditional and the
	// completion stamps are idempotent).
	go d.finishMachineRun(context.Background(), p, kind, runType, projectID, role)
	return nil
}

// finishMachineRun runs the completion pipeline for an accepted terminal
// report: processor artifacts OR branch adoption + Finish. It must never run
// on the link handler goroutine.
func (d *Daemon) finishMachineRun(ctx context.Context, p link.RunFinishedParams, kind, runType, projectID, role string) {
	if kind == "processor" {
		d.ingestProcessorFinished(ctx, p, runType, projectID)
		return
	}
	// Digest collection BEFORE Finish: the uploaded articles land in
	// ~/.workloop/digest/ regardless of what the goal reconcile decides
	// next (idempotent per goal — a retried report re-collects harmlessly).
	digestGoalID := ""
	if p.Status == "completed" {
		if gid := d.digestGoalIDForRun(ctx, p.RunID); gid != "" {
			digestGoalID = gid
			d.collectDigestBatch(ctx, gid, p.Artifacts)
		}
	}
	// Import ingestion BEFORE Finish: the agent's team.json is upserted into
	// agent/skill/squad rows + team_import completed (Path D — the import run
	// is a worker run on a scratch domain, so processMachineRunCompletion
	// below is a no-op for it; this block does the real ingestion). A failure
	// flips the report to failed so Finish stamps the run failed (the
	// team_import row is already marked failed by IngestImport → failImport).
	importGoalID := ""
	if gid := d.importGoalIDForRun(ctx, p.RunID); gid != "" {
		importGoalID = gid
		if p.Status == "completed" {
			if d.teamImportSvc != nil {
				ti, squadName, err := d.teamImportSvc.IngestImport(ctx, importGoalID, p.Artifacts, p.Summary)
				if err != nil {
					logging.Errorf("daemon: team import %s failed: %v", p.RunID, err)
					p.Status = "failed"
					p.Summary = err.Error()
				} else {
					d.notifyTeamImportComplete(ctx, ti, squadName)
				}
			} else {
				logging.Warnf("daemon: import run %s finished but teamImportSvc is nil — artifacts dropped", p.RunID)
			}
		} else if p.Status == "failed" {
			// Machine-reported failure: flip team_import to failed +
			// publish team:import_failed (the worker path does not go
			// through failProcessorRun's import self-routing).
			if d.teamImportSvc != nil {
				if err := d.teamImportSvc.FailImportByGoal(ctx, importGoalID, p.Summary); err != nil {
					logging.Errorf("daemon: fail import run %s: %v", p.RunID, err)
				}
			}
		}
	}
	// Agent-led RSI: the decision artifact must be persisted BEFORE Finish,
	// because Finish's reconcile is what applies it. A completed run without
	// a usable artifact is a FAILED analysis, never a silent rules-only ready.
	if role == "analysis" && p.Status == "completed" {
		reason := ""
		if d.rsi == nil {
			reason = "RSI service not wired"
		} else if payload := p.Artifacts[service.RsiDecisionFile]; strings.TrimSpace(payload) == "" {
			reason = "analysis run finished without " + service.RsiDecisionFile
		} else if err := d.rsi.RecordAnalysisDecision(ctx, p.RunID, payload); err != nil {
			reason = "store analysis decision: " + err.Error()
		}
		if reason != "" {
			logging.Warnf("machine: run %s: %s", p.RunID, reason)
			p.Status = "failed"
			p.Summary = reason
		}
	}
	if p.Status == "completed" {
		// Freeze declared node outputs BEFORE branch adoption / goal
		// reconcile. This runs for EVERY completed run (the service no-ops
		// when the run has no compiled contract): an older CLI that ignores
		// ExpectedArtifacts must not turn a missing required output into a
		// green run. ArtifactsChecked is kept on the wire for observability,
		// not as an enforcement bypass.
		if err := service.NewArtifactService(d.st).SaveRunArtifacts(ctx, p.RunID, artifactInputs(p.NodeArtifacts)); err != nil {
			logging.Errorf("daemon: run %s artifacts: %v", p.RunID, err)
			p.Status = "failed"
			msg := err.Error()
			if !p.ArtifactsChecked {
				msg += " (machine CLI predates artifact contracts; upgrade the worker CLI)"
			}
			p.Summary = msg
		}
	}
	if p.Status == "completed" {
		// Adopt the transferred branch and validate the pushed tip. The
		// domain acceptance-policy verification is retired; the goal-level
		// 验收级别 checkpoint is the acceptance authority.
		if failReport := d.processMachineRunCompletion(ctx, p.RunID, p.HeadSHA); failReport != "" {
			p.Status = "failed"
			p.Summary = failReport
		}
	}
	d.flushRunMessages(ctx, p.RunID)
	d.machineLastEventMu.Lock()
	delete(d.machineLastSeq, p.RunID)
	delete(d.machineLastEvent, p.RunID)
	delete(d.machineRunMachine, p.RunID)
	d.machineLastEventMu.Unlock()
	// A completed PROBE turn must leave a retrievable summary. The executor may
	// have written its product only to a workdir report, a declared
	// run_artifact, or a goal comment; backfill run.result_summary from the same
	// priority chain the eval side reads so "completed" never means "no output"
	// (Issue #11). Scope is deliberately narrow: only execution_context='probe'
	// runs are backfilled (see backfillRunSummary), preserving 决策 4-4 revised
	// for ordinary runs. The intake path stamps its own summary above and is
	// untouched.
	if p.Status == "completed" {
		p.Summary = d.backfillRunSummary(ctx, p.RunID, p.Summary)
	}
	if err := d.runSvc.Finish(ctx, p.RunID, p.Status, p.Summary); err != nil && !errors.Is(err, service.ErrRunAlreadyTerminal) {
		logging.Infof("machine: finish run %s: %v", p.RunID, err)
		return
	}
	logging.Infof("machine: run %s finished (%s)", p.RunID, p.Status)
	// Digest auto-approval AFTER Finish: the reconcile inside Finish parks
	// the goal into review (the scratch checkpoint) — close it immediately
	// (maybeFireReviewReady skips digest goals, no card ever fires).
	if digestGoalID != "" && p.Status == "completed" {
		d.approveDigestGoal(ctx, digestGoalID, p.RunID)
	}
	// Import auto-approval AFTER Finish: same scratch checkpoint, same
	// auto-approve (maybeFireReviewReady skips import goals via
	// isAutoApproveGoal). Only on a completed run — a failed run's goal
	// reconcile parks it to failed, not review.
	if importGoalID != "" && p.Status == "completed" {
		d.approveImportGoal(ctx, importGoalID, p.RunID)
	}
}

// backfillRunSummary returns a non-empty summary for a completed probe run.
// When the executor reported none, it resolves the turn's output through the
// shared priority chain (result_summary → run_artifact → workdir reports → goal
// comment), scoped to THIS run. Resolution failures never fail the run; the
// original summary is kept so the terminal path still completes.
//
// Scope (Issue #11 review): only execution_context='probe' goals are backfilled.
// Ordinary completed runs keep the 决策 4-4 revised semantics — the platform does
// NOT extract a result_summary for them; their product is the agent's goal
// comment, rendered by the notify layer. This is an explicit, deliberate
// revision of that decision for the probe/eval slice only, recorded in
// docs/design/probe-output-contract.md.
func (d *Daemon) backfillRunSummary(ctx context.Context, runID, summary string) string {
	if strings.TrimSpace(summary) != "" || d.st == nil {
		return summary
	}
	var goalID, execContext string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT r.goal_id, COALESCE(g.execution_context,'') FROM run r LEFT JOIN goal g ON g.id=r.goal_id WHERE r.id=?`,
		runID).Scan(&goalID, &execContext); err != nil || goalID == "" {
		return summary
	}
	if execContext != service.GoalExecutionContextProbe {
		return summary
	}
	out, err := service.CollectProbeOutputForRun(ctx, d.st, goalID, runID)
	if err != nil {
		logging.Warnf("daemon: run %s: resolve completed output: %v", runID, err)
		return summary
	}
	if out.Empty() {
		return summary
	}
	logging.Infof("daemon: run %s: backfilled result_summary from %s", runID, out.Source)
	return out.Text
}

// ingestProcessorFinished completes a machine-dispatched processor run
// from its uploaded artifacts (intake.json — the only remaining processor
// run type). The caller already validated ownership, token, and status.
func (d *Daemon) ingestProcessorFinished(ctx context.Context, p link.RunFinishedParams, runType, projectID string) *link.RPCError {
	d.flushRunMessages(ctx, p.RunID)
	q := &service.ClaimedRow{RunID: p.RunID}
	if p.Status != "completed" {
		if runType == "intake" || runType == "intake_web" {
			d.failIntakeRun(ctx, q, p.Summary, runType)
		} else {
			d.failProcessorRun(ctx, q, p.Summary)
		}
		return nil
	}
	if runType == "intake" || runType == "intake_web" {
		d.ingestIntakeArtifact(ctx, q, p.Artifacts["intake.json"], runType)
		return nil
	}
	d.failProcessorRun(ctx, q, "unknown processor run type: "+runType)
	return nil
}

func (d *Daemon) notifyTeamImportComplete(ctx context.Context, ti *service.TeamImport, squadName string) {
	var result struct {
		Agents   int  `json:"agents"`
		Skills   int  `json:"skills"`
		HasSquad bool `json:"has_squad"`
	}
	_ = json.Unmarshal([]byte(ti.Result), &result)
	summary := fmt.Sprintf("✅ 团队导入完成：%d 个 agent、%d 个 skill", result.Agents, result.Skills)
	if result.HasSquad {
		summary += "、1 个 squad"
	}
	body := summary
	if squadName != "" {
		sq, err := d.resolveSquadByName(ctx, squadName)
		if err == nil {
			body += "\n\n**👥 " + sq.Name + "**"
			if sq.Description != "" {
				body += "\n\n**描述：** " + firstLineIn(sq.Description)
			}
			body += "\n\n**leader：** " + d.agentDisplayName(ctx, sq.LeaderID)
			if sq.Instructions != "" {
				body += "\n\n**协作规则：** " + truncateIn(sq.Instructions, 200)
			}
			members, err := d.squadSvc.ListMembers(ctx, sq.ID)
			if err == nil && len(members) > 0 {
				body += "\n\n**成员：**"
				for _, m := range members {
					body += "  \n　- " + d.agentDisplayName(ctx, m.MemberID) + "（" + m.Role + "）"
				}
			} else {
				body += "\n\n**成员：** （无）"
			}
		}
	}
	if n := d.imNotifier(); n != nil {
		n.SendMilestoneCard("✅", "green", "团队导入完成", body)
	}
}

// longToolIdleBudget is the silent-tool budget: an OPEN tool call (a
// tool_use whose CallID has no newer tool_result) is treated as a long
// command, not a stuck run. 15 minutes comes from the observed worst case
// (`uv sync --frozen` resolving 183 packages: 5–10 min on a cold cache) plus
// headroom, and is min(30m, max_run_duration/4) clamped — max_run_duration
// remains the platform's only auto-cancel authority (W4).
const longToolIdleBudget = 15 * time.Minute

// runActivity is what the idle watchdog needs to decide whether silence is a
// long tool or a stalled turn.
type runActivity struct {
	lastEvent time.Time // newest persisted event (falls back to the in-memory signal)
	openTool  string    // newest tool row is an unpaired tool_use, if any
	openSince time.Time // when that tool_use row was created (= tool start)
}

// lastRunActivity reads the run's recent persisted event stream
// (chat_message, last 8 rows) and detects the "inside one command" shape:
// the newest tool row is a tool_use whose CallID has no NEWER tool_result.
// Tool rows are role='tool' with tool_calls holding a JSON-encoded
// proto.Event (daemon.persistEvent); tool_use/tool_result are separate rows
// aggregated by CallID. A tool_use with an empty CallID cannot be paired and
// is treated as closed (the legacy fallback row shape).
func (d *Daemon) lastRunActivity(ctx context.Context, runID string) runActivity {
	var out runActivity
	closed := map[string]bool{}
	rows, err := d.st.DB().QueryContext(ctx,
		`SELECT tool_calls, created_at FROM chat_message WHERE run_id=? ORDER BY created_at DESC LIMIT 8`,
		runID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var raw, ts string
			if err := rows.Scan(&raw, &ts); err != nil {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, ts)
			if err != nil {
				continue
			}
			if out.lastEvent.IsZero() {
				out.lastEvent = t
			}
			var ev proto.Event
			if raw == "" || raw == "[]" || json.Unmarshal([]byte(raw), &ev) != nil {
				continue
			}
			switch ev.Type {
			case proto.EventToolResult:
				if ev.CallID != "" {
					closed[ev.CallID] = true
				}
			case proto.EventToolUse:
				if ev.CallID == "" || closed[ev.CallID] {
					continue
				}
				// Scanning newest→oldest: a result newer than this use would
				// have been seen already. An unclosed use is the open call.
				out.openTool = ev.Tool
				if out.openTool == "" {
					out.openTool = "tool"
				}
				out.openSince = t
				return out
			}
		}
		// A mid-iteration driver error must not masquerade as "no rows
		// read": lastEvent would stay zero and the watchdog would fall
		// through to the in-memory fallback with a stale timestamp.
		if err := rows.Err(); err != nil {
			return out
		}
	}
	if out.lastEvent.IsZero() {
		d.machineLastEventMu.Lock()
		if t, ok := d.machineLastEvent[runID]; ok {
			out.lastEvent = t
		}
		d.machineLastEventMu.Unlock()
	}
	return out
}

// watchdogState is the slow-moving half of a remote run's supervision. The
// clock itself lives in the deadline scheduler's heap (one deadline per
// running remote run), NOT in a goroutine and ticker per run — at N parallel
// remote runs the old shape meant N timers waking every 60s.
type watchdogState struct {
	machineID       string
	start           time.Time
	cancelSent      time.Time
	idleNotified    bool
	sessionNotified bool
}

// startMachineWatchdog registers a claimed remote run and arms its first
// supervision deadline. Called from IngestRunClaimed (execution really began
// only at the ack). A restart loses this in-memory state, but the run rows
// still say 'running' — RecoverStuckRunning decides their fate, which is the
// same policy the watchdog would have applied.
func (d *Daemon) startMachineWatchdog(runID, machineID string) {
	d.watchdogMu.Lock()
	if d.watchdogs == nil {
		// Tests and partially wired daemons reach here without New.
		d.watchdogs = make(map[string]*watchdogState)
	}
	if d.sched == nil {
		d.sched = newDeadlineScheduler(d)
	}
	if _, ok := d.watchdogs[runID]; ok {
		d.watchdogMu.Unlock()
		return
	}
	d.watchdogs[runID] = &watchdogState{machineID: machineID, start: time.Now()}
	d.watchdogMu.Unlock()
	d.sched.set(deadlineWatchdog, runID, time.Now().Add(idleWindow/2))
}

// runWatchdogTick runs ONE supervision pass for a remote run and re-arms the
// next one. The state is copied out under the lock (machineWatchdogTick does
// DB I/O, which must not run under watchdogMu) and written back afterwards.
//
// Two signals, two policies:
//
//   - idle (no events for idleWindow): NOTIFY the human, do NOT cancel. The
//     silence may be a model rate-limit backoff that will recover — cancelling
//     turns "will finish, slowly" into "a broken run" with no recovery. The human
//     decides (manual stop, or wait). One comment per run (idleNotified).
//
//   - max_run_duration (total duration > 2h): CANCEL automatically. This is a
//     budget the run declared ("I take at most N minutes"); exceeding it is a
//     contract violation, not a speculation — the platform may act unilaterally.
//
// The cancel is a REQUEST, not a stamp: after firing it keeps ticking, and if
// the machine has not reported the terminal state within a grace period (dead
// link, or an executor that ignores run.cancel) it stamps cancelled locally —
// the run must never hang 'running' on an unresponsive machine.
func (d *Daemon) runWatchdogTick(_ context.Context, runID string) {
	d.watchdogMu.Lock()
	cur, ok := d.watchdogs[runID]
	if !ok {
		d.watchdogMu.Unlock()
		return
	}
	st := *cur
	d.watchdogMu.Unlock()

	cancelSent := st.cancelSent
	idleNotified := st.idleNotified
	sessionNotified := st.sessionNotified
	done := d.machineWatchdogTick(runID, st.machineID, st.start, &cancelSent, &idleNotified, &sessionNotified)

	d.watchdogMu.Lock()
	if cur, ok := d.watchdogs[runID]; ok {
		if done {
			delete(d.watchdogs, runID)
		} else {
			cur.cancelSent = cancelSent
			cur.idleNotified = idleNotified
			cur.sessionNotified = sessionNotified
		}
	}
	d.watchdogMu.Unlock()
	if !done {
		d.sched.set(deadlineWatchdog, runID, time.Now().Add(idleWindow/2))
	}
}

// sessionReportGrace is how long after the claim ack may go by without a
// reported ACP session before the watchdog calls it out (issue #42). The exec
// opens the session BEFORE acking, so the ack normally carries it; the grace
// only needs to outlast a slow link, and must stay below the first watchdog
// tick (idleWindow/2) so the warning lands on that tick.
const sessionReportGrace = 45 * time.Second

// machineWatchdogTick is one watchdog iteration. Returns true to stop the
// watchdog (run terminal or max_run_duration grace exhausted). Mutates
// cancelSent, idleNotified and sessionNotified in place across ticks.
func (d *Daemon) machineWatchdogTick(runID, machineID string, start time.Time, cancelSent *time.Time, idleNotified, sessionNotified *bool) bool {
	// Terminal? The run's state is the truth — the watchdog dies when
	// its run is no longer running.
	var status, sessionID, goalID string
	if err := d.st.DB().QueryRowContext(context.Background(),
		`SELECT status, COALESCE(session_id,''), COALESCE(goal_id,'') FROM run WHERE id=?`, runID).
		Scan(&status, &sessionID, &goalID); err != nil || status != "running" {
		return true
	}

	// Issue #42: a claimed run that never reported an agent session got stuck
	// BEFORE a model turn started. The historical idle alarm cannot see this
	// (it needs an event, and none will ever come), so the run looked
	// identical to a live one. Name the failure: one visible system comment,
	// never a cancel — a slow spawn may still recover.
	if !*sessionNotified {
		switch {
		case sessionID != "":
			*sessionNotified = true // reported — the healthy shape
		case time.Since(start) < sessionReportGrace:
			// Still inside the claim window; check again next tick.
		case goalID == "":
			*sessionNotified = true // processor run: no goal feed to warn on
		default:
			content := fmt.Sprintf("Run claimed %s ago but no agent session has been reported — execution likely stalled before the model turn started (issue #42). The platform will not auto-cancel; stop it manually if it does not recover.",
				time.Since(start).Round(time.Second))
			if _, err := d.commentSvc.CreateNoDispatch(context.Background(), service.Comment{
				GoalID:     goalID,
				AuthorType: "system",
				Content:    content,
				RunID:      runID,
			}); err != nil {
				logging.Infof("machine: watchdog session-notify comment for run %s: %v", runID, err)
			} else {
				*sessionNotified = true // only lock after a successful post
				logging.Infof("machine: watchdog session-notify for run %s (no session %s after claim)",
					runID, time.Since(start).Round(time.Second))
			}
		}
	}

	// Idle signal: notify once, never cancel. Two shapes:
	//   - the newest tool row is an OPEN tool_use (no matching tool_result
	//     yet): a long command (`uv sync` 183 packages takes 5–10 min) is
	//     normal, so nothing is emitted below longToolIdleBudget, and ONE
	//     context-rich comment naming the tool above it. Without this every
	//     long command produced a false "stuck" alarm (W4).
	//   - otherwise keep the historical 2-minute notify, now with the
	//     absolute last-event time so the reader can tell a stalled turn
	//     from a stalled TOOL.
	// The run always stays: if the agent is in rate-limit backoff it
	// recovers; if truly stuck the human stops it (or max_run_duration
	// below eventually cancels).
	state := d.lastRunActivity(context.Background(), runID)
	idleContent := ""
	idleElapsed := time.Duration(0)
	if state.openTool != "" {
		idleElapsed = time.Since(state.openSince)
		if idleElapsed >= longToolIdleBudget && !*idleNotified {
			idleContent = fmt.Sprintf("Run is waiting on long-running tool %q (%s) — no events since %s. The platform will not auto-cancel; check the process or wait.",
				state.openTool, idleElapsed.Round(time.Second), state.openSince.UTC().Format(time.RFC3339))
		}
	} else if !state.lastEvent.IsZero() && time.Since(state.lastEvent) > idleWindow && !*idleNotified {
		idleElapsed = time.Since(state.lastEvent)
		idleContent = fmt.Sprintf("Run idle for %s (last event %s, %s ago) — possibly stuck or in rate-limit backoff. The platform will not auto-cancel. Stop it manually if needed, otherwise wait for recovery.",
			idleWindow, state.lastEvent.UTC().Format(time.RFC3339), idleElapsed.Round(time.Second))
	}
	if idleContent != "" {
		var goalID string
		if err := d.st.DB().QueryRowContext(context.Background(),
			`SELECT goal_id FROM run WHERE id=?`, runID).Scan(&goalID); err == nil && goalID != "" {
			if _, err := d.commentSvc.CreateNoDispatch(context.Background(), service.Comment{
				GoalID:     goalID,
				AuthorType: "system",
				Content:    idleContent,
				RunID:      runID,
			}); err != nil {
				logging.Infof("machine: watchdog idle-notify comment for run %s: %v", runID, err)
			} else {
				*idleNotified = true // only lock after a successful post
			}
		}
		logging.Infof("machine: watchdog idle-notify for run %s (silent %s) — not cancelling, waiting for recovery or human stop",
			runID, idleElapsed.Round(time.Second))
		return false
	}

	// max_run_duration: declared budget exceeded — cancel unilaterally.
	if time.Since(start) <= 2*time.Hour {
		return false
	}
	if cancelSent.IsZero() {
		logging.Infof("machine: watchdog firing for run %s (max_run_duration)", runID)
		if _, err := d.st.DB().ExecContext(context.Background(),
			`UPDATE run SET cancel_reason='timeout' WHERE id=? AND status='running'`, runID); err != nil {
			logging.Infof("machine: watchdog stamp cancel_reason %s: %v", runID, err)
		}
		// PULL model: the cancel rides the machine's next poll.
		d.enqueueMachineCancel(machineID, link.RunCancelParams{RunID: runID, Reason: "max_run_duration"})
		*cancelSent = time.Now()
		return false
	}
	// Cancel sent but no terminal report: grace, then stamp locally.
	if time.Since(*cancelSent) > 2*time.Minute {
		logging.Infof("machine: watchdog stamping run %s cancelled locally (machine unresponsive after cancel)", runID)
		_ = d.runSvc.Finish(context.Background(), runID, "cancelled", "watchdog cancelled (machine unresponsive)")
		return true
	}
	return false
}

// processMachineRunCompletion is the daemon-side completion processing for
// a machine-executed run: adopt the transferred branch (retrying for the git
// host's ref-visibility delay) and stamp the run's base/head refs. Returns a
// failure report when the transfer cannot be adopted — the caller flips the
// run to failed. The platform no longer runs acceptance checks here (the
// domain acceptance-policy subsystem is retired; the goal-level 验收级别 is
// the only acceptance mode).
//
// headSHA is the transfer tip the machine reported: when non-empty, the
// adopted branch must point AT it, and a branch that cannot be adopted at
// all is a hard failure — a completed run that pushed work must never fall
// back to the zero-change path (a lost push is not "no changes").
func (d *Daemon) processMachineRunCompletion(ctx context.Context, runID, headSHA string) string {
	var goalID, role, subGoalID, projectID, gitURL, defaultBranch, gitCredentials, domainType string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT r.goal_id, r.role, r.sub_goal_id, d.id, d.git_url, d.default_branch, d.git_credentials, COALESCE(d.type,'')
		 FROM run r JOIN goal g ON g.id = r.goal_id JOIN domain d ON d.id = g.project_id WHERE r.id=?`,
		runID).Scan(&goalID, &role, &subGoalID, &projectID, &gitURL, &defaultBranch, &gitCredentials, &domainType); err != nil {
		return "" // unknown run / no domain — the goal layer's judgment stands
	}
	if domainType == "scratch" {
		return "" // no repository and no transfer to adopt
	}
	if role == "consult" || role == "review" || role == "verify" || role == "analysis" {
		return "" // read-only roles: nothing to adopt or record
	}
	subGoalRun := role == "subgoal"

	unlock := d.lockDomain(projectID)
	repo := domainRepoPath(projectID)
	if err := d.ensureSharedRepo(ctx, projectID, gitURL, gitCredentials); err != nil {
		unlock()
		logging.Infof("machine: completion %s: prepare repo: %v", runID, err)
		return ""
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	branchName := goalBranchName(goalID)
	if subGoalRun {
		branchName = subGoalBranchName(goalID, subGoalID)
	}

	// Adopt the transferred branch (retries cover the git host's ref
	// visibility delay — live: a fetch at finished+0ms missed a push that
	// was already on the remote). When the run reports a HeadSHA the
	// TRANSFER REF IS AUTHORITATIVE: a local branch is only the PREVIOUS
	// turn's adoption and must not win over this run's push (live: the
	// stale local ref "won", the tip mismatch hard-failed the run). The
	// local ref is a fallback only when nothing was pushed (zero-change).
	adopted := false
	if headSHA == "" {
		if _, err := gitRun(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branchName); err == nil {
			adopted = true
		}
	}
	for attempt := 0; !adopted && attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				unlock()
				return ""
			case <-time.After(2 * time.Second):
			}
		}
		if _, err := gitRun(ctx, repo, "fetch", "origin"); err != nil {
			continue
		}
		if _, err := gitRun(ctx, repo, "branch", "-f", branchName, "origin/workloop/"+branchName); err == nil {
			adopted = true
		}
	}
	// The machine reported a pushed commit: the adoption MUST reproduce it
	// exactly — a lost push must never fall through to the zero-change path
	// and complete silently.
	if headSHA != "" {
		if !adopted {
			unlock()
			return fmt.Sprintf("transfer branch missing: the machine pushed %s but origin/workloop/%s was not visible after retries", headSHA, branchName)
		}
		tip := strings.TrimSpace(mustGit(ctx, repo, "rev-parse", "refs/heads/"+branchName))
		if tip != headSHA {
			unlock()
			return fmt.Sprintf("transfer mismatch: adopted branch tip %s does not match the pushed commit %s", tip, headSHA)
		}
	}

	// The recorded diff base: sub-goal runs measure against the goal
	// branch's integration base; goal-level runs against origin/<default>.
	// The head is the adopted transfer tip, or the base itself for a
	// zero-change run (no transfer was pushed) — the diff is then empty.
	base := strings.TrimSpace(mustGit(ctx, repo, "rev-parse", "origin/"+defaultBranch))
	head := base
	if adopted {
		head = strings.TrimSpace(mustGit(ctx, repo, "rev-parse", "refs/heads/"+branchName))
	}
	if subGoalRun && adopted {
		if mb, err := gitRun(ctx, repo, "merge-base", "origin/"+defaultBranch, head); err == nil && strings.TrimSpace(mb) != "" {
			base = strings.TrimSpace(mb)
		}
	}
	unlock()

	if _, err := d.st.DB().ExecContext(ctx,
		`UPDATE run SET base_ref=?, head_ref=? WHERE id=?`,
		base, head, runID); err != nil {
		logging.Infof("machine: completion %s: stamp refs: %v", runID, err)
		return ""
	}
	return ""
}

// mustGit runs git in dir and returns the output, trimmed (” on error) —
// judgment paths must not crash on a missing ref.
func mustGit(ctx context.Context, dir string, args ...string) string {
	out, err := gitRun(ctx, dir, args...)
	if err != nil {
		return ""
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ── config push (CLI 分支 Phase 4) ──

// PushMachineSkills full-syncs every agent whose runtime belongs to the
// machine (called on register — edits made while the machine was offline
// land here; the overwrite is idempotent).
func (d *Daemon) PushMachineSkills(ctx context.Context, machineID string) {
	rows, err := d.st.DB().QueryContext(ctx,
		`SELECT a.id FROM agent a JOIN runtime r ON r.id = a.runtime_id WHERE r.machine_id=?`, machineID)
	if err != nil {
		logging.Infof("machine: skills sync %s: %v", machineID, err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		d.PushAgentSkills(ctx, id)
	}
}

// PushAgentSkills sends the agent's selected skill packages to its machine
// via config.push. No-op for local/legacy runtimes and offline machines
// (the register-time full sync covers those).
func (d *Daemon) PushAgentSkills(ctx context.Context, agentID string) {
	var skillsJSON, machineID, systemPrompt string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT a.skills, r.machine_id, a.system_prompt FROM agent a JOIN runtime r ON r.id = a.runtime_id WHERE a.id=?`,
		agentID).Scan(&skillsJSON, &machineID, &systemPrompt); err != nil || machineID == "" {
		return // local/legacy runtime — nothing to push
	}
	peer := d.MachinePeer(machineID)
	if peer == nil {
		return // offline — the register-time sync replays it
	}
	var skillIDs []string
	_ = json.Unmarshal([]byte(skillsJSON), &skillIDs)
	skillSvc := service.NewSkillService(d.st)
	var pushes []link.SkillPush
	for _, sid := range skillIDs {
		var name string
		_ = d.st.DB().QueryRowContext(ctx, `SELECT name FROM skill WHERE id=?`, sid).Scan(&name)
		// The push carries the skill's ORIGINAL zip archive (scripts and
		// binary assets included) — the machine extracts it with the same
		// safe extractor the platform used (zipx, both ends).
		archive, err := skillSvc.PackageZip(ctx, sid)
		if err != nil {
			logging.Infof("machine: skills push %s: archive %s: %v", agentID, sid, err)
			continue
		}
		pushes = append(pushes, link.SkillPush{Name: name, Archive: archive})
	}
	// A push with ANY failed archive is refused wholesale (review §M1): the
	// machine's config.push wipes its staging dir before extracting, so a
	// partial push destroys the failed skill's last good staging copy — and
	// the machine reports success for the subset, which makes the machine
	// refresh live chat copies with wipe=true too. The skill's file content
	// exists nowhere else (the skill table is metadata-only; a skill without
	// a remote source cannot be pulled back). Only a genuinely empty
	// selection (the agent has no skills) still sends, to clear stale
	// staging.
	if len(pushes) < len(skillIDs) {
		logging.Infof("machine: config.push %s: refusing partial skill push — %d of %d selected archive(s) unavailable; machine staging left untouched", agentID, len(skillIDs)-len(pushes), len(skillIDs))
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	promptLen := len(systemPrompt)
	logging.Infof("machine: config.push %s: dispatching prompt=%d bytes, %d skill(s)", agentID, promptLen, len(pushes))
	var res link.ConfigPushResult
	if err := peer.Call(callCtx, link.MethodConfigPush, link.ConfigPushParams{
		AgentID:      agentID,
		SystemPrompt: systemPrompt,
		Skills:       pushes,
	}, &res); err != nil {
		logging.Infof("machine: config.push %s: rpc error: %v", agentID, err)
		return
	}
	if len(res.Errors) > 0 {
		logging.Infof("machine: config.push %s: %d error(s): %v", agentID, len(res.Errors), res.Errors)
		return
	}
	logging.Infof("machine: config.push %s: ok — %d skill(s) installed", agentID, len(res.Written))
}

// projectSkillsDirFor resolves a run's CLI's project-level skills
// directory from the machine's probe report (the CLI knowledge lives in
// the CLI's probe table; the daemon reads it back). ” = not probed —
// the executor falls back to its own mapping.
func (d *Daemon) projectSkillsDirFor(ctx context.Context, machineID string, spawn []string) string {
	if machineID == "" || len(spawn) == 0 {
		return ""
	}
	var probedJSON string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT probed_clis FROM machine WHERE id=?`, machineID).Scan(&probedJSON); err != nil {
		return ""
	}
	var clis []link.ProbeCLI
	if err := json.Unmarshal([]byte(probedJSON), &clis); err != nil {
		return ""
	}
	cliName := filepath.Base(spawn[0])
	for _, c := range clis {
		if c.Name == cliName || (len(c.ACPSpawn) > 0 && filepath.Base(c.ACPSpawn[0]) == cliName) {
			return c.ProjectSkillsDir
		}
	}
	return ""
}

// AgentMachineID resolves the machine an agent's runtime lives on (” for
// local/legacy or unknown agents).
func (d *Daemon) AgentMachineID(ctx context.Context, agentID string) string {
	var machineID string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT r.machine_id FROM agent a JOIN runtime r ON r.id = a.runtime_id WHERE a.id=?`,
		agentID).Scan(&machineID); err != nil {
		return ""
	}
	return machineID
}

// SkillAgents returns the agents that have the skill selected (their
// machines get a re-push after a library deletion so the skill's directory
// is cleaned up). Same predicate as SkillService.Delete's usage check
// (INSTR + quoted id) so both sides agree on what "selected" means.
func (d *Daemon) SkillAgents(ctx context.Context, skillID string) []string {
	rows, err := d.st.DB().QueryContext(ctx,
		`SELECT id FROM agent WHERE INSTR(skills, ?) > 0`, `"`+skillID+`"`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// PushSkillUpdate re-pushes one skill's CURRENT archive to every agent that
// has it selected — each machine's config.push carries the updated package,
// so the machine staging dir refreshes and the next run stages the fresh
// version. Closes the stale-copy gap: skill updates (UpsertByName — template
// apply / team import) used to reach machines only on the next agent edit or
// register. Detached + best-effort (the callers invoke it in a goroutine).
func (d *Daemon) PushSkillUpdate(skillID string) {
	ctx := context.Background()
	for _, id := range d.SkillAgents(ctx, skillID) {
		d.PushAgentSkills(ctx, id)
	}
}

// artifactInputs maps the link transport shape to the service input shape.
func artifactInputs(items []link.RunArtifact) []service.ArtifactInput {
	out := make([]service.ArtifactInput, 0, len(items))
	for _, a := range items {
		out = append(out, service.ArtifactInput{
			Name: a.Name, Path: a.Path, MediaType: a.MediaType, Required: a.Required,
			Size: a.Size, SHA256: a.SHA256, Encoding: a.Encoding, Content: a.Content,
		})
	}
	return out
}
