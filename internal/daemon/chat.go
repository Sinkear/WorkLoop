package daemon

// chatRelay is the daemon's half of the ACP chat relay (Phase 6): web ACP
// clients connect to GET /agents/{id}/acp; the daemon opens a machine-side
// chat channel and forwards ACP frames in both directions. The session
// lifecycle (new/list/load) is the protocol's own business.
//
// All chats are pure pass-through (the daemon never reads the frames) —
// steward included (决策7-5). The steward's platform-intake capability is
// exercised via the `workloop` CLI, not daemon-side frame interception.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Sinkear/workloop/internal/authscope"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/service"
)

// chatRelay keeps one entry per open web chat socket.
type chatRelay struct {
	mu            sync.Mutex
	chats         map[string]*chatEntry // chatID → the channel
	pendingClosed map[string]pendingChatClose
}

// pendingChatClose remembers a chat.closed that arrived before chat.open's
// response was registered. The machine starts its stdout pump before the
// response is written, so a fast-failing CLI can legitimately close the chat
// during that window. Without this cache the notification is lost and open
// returns success for a chat that no longer exists.
type pendingChatClose struct {
	reason string
	at     time.Time
}

const (
	pendingChatCloseTTL = 30 * time.Second
	maxPendingChatClose = 1024
)

type chatEntry struct {
	machineID string
	cwd       string // the machine-resolved absolute chat directory
	// agentID/conversationID identify the chat's owner for the turn log;
	// rec is nil when the client sent no conversation anchor (no recording).
	agentID        string
	conversationID string
	rec            *chatTurnRecorder
	// pump carries machine frames to the chat's ONE writer goroutine. The
	// /connect readLoop dispatches every incoming frame on its own
	// goroutine (peer.go: go dispatchRequest) — during an agent's reply
	// flood that is dozens of goroutines racing to the web socket, with no
	// order guarantee. The writer pump serializes them AND re-orders by the
	// machine-stamped seq (a scrambled agent reply is worse than a slow
	// one); done tears the writer down without ever closing pump (a send
	// on a closed channel would panic — senders select on done instead).
	pump      chan queuedFrame
	done      chan struct{}
	closeOnce sync.Once
	close     func(string) // → the web socket; the argument is the close reason
	// closed marks a chat.closed that arrived after registration but before
	// BindChatSink attached the web socket (e.close == nil). BindChatSink
	// consumes the flag and closes the socket as soon as it is bound.
	closed       bool
	closedReason string
}

// queuedFrame is one machine→web frame plus its ordering stamp.
type queuedFrame struct {
	seq  int64
	data []byte
}

// chatOpenTimeout bounds the readiness handshake of one chat.open. The
// machine performs an ACP initialize before returning, so this is a "can
// the CLI answer at all" deadline, not a cap on the user's turns. It must be
// short enough to sit inside the web client's initialize budget (45s).
var chatOpenTimeout = 10 * time.Second

// errChatClosedBeforeRegistration is the sentinel for the machine-side race
// where the CLI exited between chat.open being sent and the daemon registering
// the chat (log: "closed (machine-side) before registration"). The chat is dead
// on arrival, so retrying once with a fresh chat id is the only way a
// conversation survives it (Issue #4: this was the one-shot-session bug).
var errChatClosedBeforeRegistration = errors.New("chat closed before registration")

// chatOpenRetryBudget is how many EXTRA opens one OpenChatForAgent may spend on
// that race. One: a second pre-registration close is a real failure (broken
// CLI), not a race, and must surface instead of looping.
const chatOpenRetryBudget = 1

// chatSkills resolves the agent's selected skill ids (agent.skills JSON) to the
// names/titles/descriptions the chat brief routes on. Order is the
// selection order; an id that no longer exists is skipped (the machine push
// would have dropped it too). A malformed/empty skills JSON yields nil.
func (d *Daemon) chatSkills(ctx context.Context, skillsJSON string) []chatSkill {
	var ids []string
	if err := json.Unmarshal([]byte(skillsJSON), &ids); err != nil {
		return nil
	}
	out := make([]chatSkill, 0, len(ids))
	for _, id := range ids {
		var s chatSkill
		err := d.st.DB().QueryRowContext(ctx,
			`SELECT name, title, description FROM skill WHERE id=?`, id).
			Scan(&s.Name, &s.Title, &s.Description)
		if err == nil && s.Name != "" {
			out = append(out, s)
		}
	}
	return out
}

// OpenChatForAgent validates the agent's machine and spawns the
// machine-side chat (the CLI process + ACP connection). Returns the chat id.
// conversationID is the web conversation the chat belongs to ("" = no anchor):
// it selects the turn-log continuity brief injected into this chat's AGENTS.md
// and the key the relay records turns under.
//
// A machine-side close that arrives before this registration
// (errChatClosedBeforeRegistration) leaves a one-shot chat behind: the CLI
// exited between chat.open and the entry below. That is a race, not a user
// error, so exactly one fresh open is spent on the same agent/conversation
// before the failure is surfaced (Issue #4).
func (d *Daemon) OpenChatForAgent(ctx context.Context, agentID, conversationID string) (string, error) {
	chatID, err := d.openChatForAgentOnce(ctx, agentID, conversationID)
	for attempt := 0; attempt < chatOpenRetryBudget && errors.Is(err, errChatClosedBeforeRegistration); attempt++ {
		if ctx.Err() != nil {
			break
		}
		logging.Warnf("chat: open for agent %s closed before registration (%v) — reopening once on the same conversation %q", agentID, err, conversationID)
		chatID, err = d.openChatForAgentOnce(ctx, agentID, conversationID)
	}
	return chatID, err
}

// openChatForAgentOnce performs one chat.open attempt. Only the wrapper above
// retries; this function never loops, so the retry budget lives in exactly one
// place.
func (d *Daemon) openChatForAgentOnce(ctx context.Context, agentID, conversationID string) (string, error) {
	var machineID, argsJSON, envJSON, agentName, agentType, skillsJSON string
	if err := d.st.DB().QueryRowContext(ctx,
		`SELECT r.machine_id, r.args, r.env, a.name, a.type, a.skills
		 FROM agent a JOIN runtime r ON r.id = a.runtime_id WHERE a.id=?`,
		agentID).Scan(&machineID, &argsJSON, &envJSON, &agentName, &agentType, &skillsJSON); err != nil {
		return "", fmt.Errorf("unknown agent")
	}
	if machineID == "" {
		return "", fmt.Errorf("the agent's runtime has no machine")
	}
	peer := d.MachinePeer(machineID)
	if peer == nil {
		return "", fmt.Errorf("machine offline")
	}
	var args []string
	_ = json.Unmarshal([]byte(argsJSON), &args)
	var rtEnv map[string]string
	_ = json.Unmarshal([]byte(envJSON), &rtEnv)
	if rtEnv == nil {
		rtEnv = map[string]string{}
	}
	// Skills directory: resolve the runtime's PROJECT-level skills dir from the
	// machine's probe report (the CLI knowledge lives in the probe table, the
	// daemon reads it back). The SAME value rides ChatOpenParams so the machine
	// stages the skills where the runtime actually loads them, and the brief
	// tells the model the real path instead of a hardcoded ".claude/skills".
	// Empty = not probed; the machine falls back to its own mapping.
	skillsDir := d.projectSkillsDirFor(ctx, machineID, args)
	// MCP: reuse the run path's reader (extraMcpServers, daemon.go) so chat
	// and run share one source of truth for agent.mcp_servers. The machine
	// injects these into the ACP session/new frame (chat has no run token, so
	// unlike the run path they can't ride RunDispatchParams.McpServers).
	mcpServers := d.extraMcpServers(ctx, agentID)
	// Chat brief: every agent gets the regular chat-history brief. The steward
	// additionally gets a platform-owned persona prefix (code default +
	// WORKLOOP_STEWARD_PROMPT/_FILE preset) and a capabilities appendix
	// pointing it at the `workloop` CLI. The machine stages the user's DB
	// system_prompt after the prefix, so DB edits remain an addendum rather
	// than the platform identity.
	chatBrief := buildChatBrief(agentName, agentType == "steward", d.chatSkills(ctx, skillsJSON), skillsDir)
	// Host product attribution (Issue #4): this chat IS the host product, so a
	// "file an Issue/VOD" request must land on workloop's Issues without the
	// generic product-selection gate.
	chatBrief += buildHostProductBrief(ctx, d.hostProduct, d.chatSkills(ctx, skillsJSON))
	// Continuation brief (Issue #4): the server-side turn log makes a NEW ACP
	// session open WITH the prior conversation — a reopened page, a reconnected
	// machine or tomorrow's turn no longer starts blank.
	chatBrief += d.continuationBrief(ctx, conversationID, agentID)
	personaPrefix := stewardPersonaPrefix(agentType)
	if agentType == "steward" {
		chatBrief += stewardChatBriefAppendix()
	}
	// The chat id is minted HERE, before the call: a timeout must be able to
	// name the machine-side process even though chat.open has not returned
	// yet. The machine uses this id verbatim and registers it for cancellation
	// before spawning.
	chatID := "chat-" + uuid.NewString()
	var workerToken string
	_ = d.st.DB().QueryRowContext(ctx,
		`SELECT value FROM app_settings WHERE key='platform.worker_token'`).Scan(&workerToken)
	apiToken := ""
	if strings.TrimSpace(workerToken) != "" {
		scope := authscope.ScopeChat
		if agentType == "steward" {
			scope = authscope.ScopeSteward
		}
		token, err := authscope.Mint(workerToken, agentID, chatID, scope, time.Now())
		if err != nil {
			logging.Warnf("chat: %s scoped token: %v (CLI will use the unauthenticated path)", chatID, err)
		} else {
			apiToken = token
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, chatOpenTimeout)
	defer cancel()
	var res link.ChatOpenResult
	if err := peer.Call(callCtx, link.MethodChatOpen, link.ChatOpenParams{
		ChatID:         chatID,
		AgentID:        agentID,
		ConversationID: conversationID,
		ACPSpawn:       args,
		Env:            rtEnv,
		McpServers:     mcpServers,
		ChatBrief:      chatBrief,
		PersonaPrefix:  personaPrefix,
		APIToken:       apiToken,
		SkillsDir:      skillsDir,
		// Cwd is omitted — the MACHINE resolves its own chat directory
		// (~/.workloop/chat/<agentID>/); the path is machine-local.
	}, &res); err != nil {
		// A deadline is not just a client-side failure: the machine may still
		// be spawning/handshaking. Abort by the id we minted before the call.
		// A link failure needs no abort — the machine's link teardown kills
		// every chat — but a live link can hold the half-open chat forever.
		if callCtx.Err() != nil {
			_ = peer.Notify(context.Background(), link.MethodChatClose, link.ChatCloseParams{ChatID: chatID})
		}
		return "", fmt.Errorf("chat.open: %w", err)
	}
	if res.ChatID == "" {
		res.ChatID = chatID
	}
	if res.ChatID != chatID {
		// New machines echo the daemon id. A different id means the machine
		// ignored it (protocol drift) and a timeout can no longer clean it up.
		_ = peer.Notify(context.Background(), link.MethodChatClose, link.ChatCloseParams{ChatID: res.ChatID})
		return "", fmt.Errorf("chat.open: machine returned chat id %q, want %q", res.ChatID, chatID)
	}
	d.chat.mu.Lock()
	if pc, ok := d.chat.takeClosedLocked(res.ChatID); ok {
		d.chat.mu.Unlock()
		return "", fmt.Errorf("chat.open: machine closed the chat before registration: %s: %w", pc.reason, errChatClosedBeforeRegistration)
	}
	if d.chat.chats == nil {
		d.chat.chats = map[string]*chatEntry{}
	}
	d.chat.chats[res.ChatID] = &chatEntry{
		machineID:      machineID,
		cwd:            res.Cwd,
		agentID:        agentID,
		conversationID: conversationID,
		rec:            newChatTurnRecorder(d.chatTurns, conversationID, agentID),
		pump:           make(chan queuedFrame, 256),
		done:           make(chan struct{}),
	}
	d.chat.mu.Unlock()
	logging.Infof("chat: %s opened for agent %s on machine %s", res.ChatID, agentID, machineID)
	return res.ChatID, nil
}

// BindChatSink attaches the web socket to an opened chat and starts the
// chat's writer pump: exactly one goroutine writes the web socket, draining
// the frame queue in seq order. A failed write means the socket is gone
// (or half-dead) — close it so the handler's read wakes up and tears the
// chat down, matching the link's close-on-write-failure contract.
//
// Returns the bound chatEntry so the caller can pass it to CloseChat for
// identity-checked cleanup — the machine's chatID counter resets on
// reconnect, so a stale handler's defer CloseChat must not delete a newer
// entry that reused the same chatID. Returns nil when the chat died before
// the sink was attached; the entry is consumed and closeFn has already run.
func (d *Daemon) BindChatSink(chatID string, write func([]byte) error, closeFn func(string)) *chatEntry {
	d.chat.mu.Lock()
	e, ok := d.chat.chats[chatID]
	if !ok {
		d.chat.mu.Unlock()
		return nil
	}
	e.close = closeFn
	closed := e.closed
	reason := e.closedReason
	if closed {
		// The chat is already gone; consume the entry so the server's
		// entry==nil path terminates instead of entering a read loop whose
		// every frame answers "unknown chat".
		delete(d.chat.chats, chatID)
	}
	d.chat.mu.Unlock()
	if closed {
		// The CLI exited after registration but before the web socket was
		// attached. Close it now, with the machine's reason, instead of
		// leaving the handler reading a dead chat.
		closeFn(reason)
		return nil
	}
	go func() {
		// Re-order buffer: frames arrive in ANY order (the /connect read
		// loop spawns one goroutine per frame); the machine's seq restores
		// the stream. next is the seq expected; pending holds out-of-order
		// arrivals. A gap is almost always a SLOW dispatch goroutine, not
		// a lost frame (frames are only truly lost at teardown) — so a
		// short patience window lets the missing frame catch up and keeps
		// perfect order; only a persisting gap flushes through. The gap
		// timer merely signals the pump — the pump stays the single writer.
		var next int64 = 1
		ordered := true
		pending := map[int64][]byte{}
		const gapPatience = 100 * time.Millisecond
		gapCh := make(chan struct{}, 1)
		gapTimer := time.AfterFunc(gapPatience, func() {
			select {
			case gapCh <- struct{}{}:
			default:
			}
		})
		gapTimer.Stop()
		gapArmed := false
		emit := func(b []byte) bool {
			if err := write(b); err != nil {
				logging.Infof("chat: %s web write: %v — closing the chat socket", chatID, err)
				closeFn("web socket write failed: " + err.Error())
				return false
			}
			return true
		}
		flushThrough := func() bool {
			keys := make([]int64, 0, len(pending))
			for k := range pending {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
			for _, k := range keys {
				if !emit(pending[k]) {
					return false
				}
				next = k + 1
				delete(pending, k)
			}
			return true
		}
		for {
			select {
			case f := <-e.pump:
				if f.seq == 0 {
					// Legacy CLI (no seq): the stream cannot be re-ordered
					// — flush whatever is held and pass frames through.
					if ordered && !flushThrough() {
						return
					}
					ordered = false
					if !emit(f.data) {
						return
					}
					continue
				}
				if !ordered {
					if !emit(f.data) {
						return
					}
					continue
				}
				if f.seq < next {
					continue // late duplicate — its gap already flushed
				}
				pending[f.seq] = f.data
				if len(pending) >= 256 {
					// Pathological: frames genuinely lost — flush through
					// so the stream resumes (order sacrificed only here).
					if !flushThrough() {
						return
					}
					if gapArmed {
						gapTimer.Stop()
						gapArmed = false
					}
					continue
				}
				for {
					b, ok := pending[next]
					if !ok {
						break
					}
					delete(pending, next)
					next++
					if !emit(b) {
						return
					}
				}
				if len(pending) > 0 {
					// A gap opened — give the missing frame a moment.
					if !gapArmed {
						gapTimer.Reset(gapPatience)
						gapArmed = true
					}
				} else if gapArmed {
					gapTimer.Stop()
					gapArmed = false
				}
			case <-gapCh:
				// The gap outlived its patience — flush through it.
				gapArmed = false
				if !flushThrough() {
					return
				}
			case <-e.done:
				gapTimer.Stop()
				return
			}
		}
	}()
	return e
}

// ChatWrite forwards one web frame to the machine's chat channel, with
// ONE piece of normalization: session/new and session/load get the
// machine-resolved absolute cwd (opencode REQUIRES cwd and resolves a
// '~'-shaped value against the process cwd into a doubled path — the web
// must never invent machine-local paths).
func (d *Daemon) ChatWrite(chatID string, frame []byte) error {
	d.chat.mu.Lock()
	e, ok := d.chat.chats[chatID]
	d.chat.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown chat %s", chatID)
	}
	// Turn log (Issue #4): copy the user's turn before forwarding. The frame is
	// untouched — the relay stays pass-through.
	e.rec.observeWebFrame(frame)
	peer := d.MachinePeer(e.machineID)
	if peer == nil {
		return fmt.Errorf("machine offline")
	}
	frame = normalizeChatFrame(frame, e.cwd)
	logChatFrame("web→machine", frame)
	// No artificial deadline: an agent turn takes as long as it takes, and
	// the frame write only fails when the machine link itself dies (the
	// peer's write-failure-closes-the-conn contract) — that is the error
	// the caller should see, not a clock.
	return peer.Call(context.Background(), link.MethodChatFrame, link.ChatFrameParams{
		ChatID: chatID,
		Frame:  append(json.RawMessage(nil), frame...),
	}, nil)
}

// normalizeChatFrame injects the chat directory into session/new, and
// replaces a missing or non-absolute cwd on session/load with it.
func normalizeChatFrame(frame []byte, chatCwd string) []byte {
	var msg struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil || msg.Method == "" {
		return frame
	}
	var params map[string]any
	if len(msg.Params) > 0 {
		_ = json.Unmarshal(msg.Params, &params)
	}
	if params == nil {
		params = map[string]any{}
	}
	switch msg.Method {
	case "session/new":
		params["cwd"] = chatCwd
	case "session/load":
		cwd, _ := params["cwd"].(string)
		if !strings.HasPrefix(cwd, "/") {
			params["cwd"] = chatCwd
		}
	default:
		return frame
	}
	b, err := json.Marshal(params)
	if err != nil {
		return frame
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(frame, &m)
	m["params"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return frame
	}
	return out
}

// logChatFrame logs a chat frame's method. Permission traffic additionally
// logs the params/result — the relay's blindness hurts most exactly there:
// the options the agent offered and the outcome the web sent must be
// visible in OUR logs when an approval misbehaves.
func logChatFrame(dir string, frame []byte) {
	var probe struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
	}
	if err := json.Unmarshal(frame, &probe); err != nil {
		logging.Infof("chat: %s unparseable frame", dir)
		return
	}
	// Per-frame relay traffic is trace noise (one agent reply = dozens of
	// session/update lines) — debug level; the permission params/outcome
	// below are rare and decisive, so they stay at info.
	logging.Debugf("chat: %s %s", dir, probe.Method)
	if probe.Method == "session/request_permission" {
		logging.Infof("chat: %s permission options: %s", dir, probe.Params)
	}
	if probe.Method == "" && len(probe.ID) > 0 && bytes.Contains(probe.Result, []byte("outcome")) {
		logging.Infof("chat: %s permission outcome: %s", dir, probe.Result)
	}
}

// stewardPersonaPrefix returns the platform-owned steward identity (current
// code default + the deployment preset) for every surface that executes a
// steward: chat, goal runs, digest, and processor runs. An empty string for
// non-steward agents keeps their DB persona authoritative.
func stewardPersonaPrefix(agentType string) string {
	if agentType != "steward" {
		return ""
	}
	return service.StewardPromptPrefix()
}

// maxDroppedChatTracking bounds the dead-chat-id counter map (the daemon's
// lifetime is long and every chat id is unique).
const maxDroppedChatTracking = 512

// noteDroppedChatFrame counts frames dropped for a chat id that no longer
// exists, logging the first frame and then every 100th: a torn chat whose
// machine bridge keeps streaming must not become one log line per frame.
func (d *Daemon) noteDroppedChatFrame(chatID string, seq int64) {
	d.chatDropsMu.Lock()
	if d.chatDrops == nil {
		d.chatDrops = map[string]int{}
	}
	if _, tracked := d.chatDrops[chatID]; !tracked && len(d.chatDrops) >= maxDroppedChatTracking {
		d.chatDropsMu.Unlock()
		return
	}
	d.chatDrops[chatID]++
	n := d.chatDrops[chatID]
	d.chatDropsMu.Unlock()
	if n == 1 || n%100 == 0 {
		logging.Infof("chat: %s frame dropped (seq %d) — no live chat for this id (bridge gone or closed); %d frame(s) dropped so far", chatID, seq, n)
	}
}

// MachineChatFrame queues a chat.frame notification (machine → daemon) for
// the chat's writer pump. The frame bytes are COPIED: they slice into the
// peer's read buffer, which is reused once this dispatch returns.
func (d *Daemon) MachineChatFrame(p link.ChatFrameParams) {
	d.chat.mu.Lock()
	e := d.chat.chats[p.ChatID]
	d.chat.mu.Unlock()
	if e == nil {
		// The bridge behind this chat id is already gone (machine reconnected
		// or the web closed it). The frame is dropped — previously in total
		// silence, so a half-torn chat lost its tail with no trace on either
		// side. Reported at bounded volume: the machine-side bridge can keep
		// streaming for a while after teardown.
		d.noteDroppedChatFrame(p.ChatID, p.Seq)
		return
	}
	logChatFrame("machine→web", p.Frame)
	// Turn log (Issue #4): copy the agent's reply chunks (read-only) before the
	// frame goes to the web. Recording failure is WARN-only, never a dropped
	// frame.
	e.rec.observeMachineFrame(p.Frame)
	select {
	case e.pump <- queuedFrame{seq: p.Seq, data: append([]byte(nil), p.Frame...)}:
	case <-e.done:
	}
}

// MachineChatClosed closes the web socket when the CLI exited.
func (d *Daemon) MachineChatClosed(p link.ChatClosedParams) {
	d.chat.mu.Lock()
	e := d.chat.chats[p.ChatID]
	if e == nil {
		d.chat.rememberClosedLocked(p.ChatID, p.Reason)
		d.chat.mu.Unlock()
		logging.Infof("chat: %s closed (machine-side) before registration: %s — cached for the pending open", p.ChatID, p.Reason)
		return
	}
	if e.close == nil {
		// Registered, but the server has not attached the web socket yet.
		// Keep the entry so BindChatSink can close the socket with this
		// reason; deleting it here would make BindChatSink return nil and
		// leave the browser socket open.
		e.closed = true
		e.closedReason = p.Reason
		e.closeOnce.Do(func() { close(e.done) })
		d.chat.mu.Unlock()
		e.rec.flush()
		logging.Infof("chat: %s closed (machine-side) before sink bind: %s", p.ChatID, p.Reason)
		return
	}
	delete(d.chat.chats, p.ChatID)
	d.chat.mu.Unlock()
	e.rec.flush()
	logging.Infof("chat: %s closed (machine-side): %s", p.ChatID, p.Reason)
	e.closeOnce.Do(func() { close(e.done) })
	e.close(p.Reason)
}

// rememberClosedLocked bounds and stores a pre-registration chat.closed.
// Caller holds d.chat.mu.
func (r *chatRelay) rememberClosedLocked(chatID, reason string) {
	now := time.Now()
	if r.pendingClosed == nil {
		r.pendingClosed = map[string]pendingChatClose{}
	}
	for id, pc := range r.pendingClosed {
		if now.Sub(pc.at) > pendingChatCloseTTL {
			delete(r.pendingClosed, id)
		}
	}
	if len(r.pendingClosed) >= maxPendingChatClose {
		// A machine repeatedly closing unknown ids must not grow this map
		// without bound. Drop the oldest entry rather than the new one: the
		// newest close is the one most likely to race a live open.
		var oldestID string
		var oldest time.Time
		for id, pc := range r.pendingClosed {
			if oldestID == "" || pc.at.Before(oldest) {
				oldestID, oldest = id, pc.at
			}
		}
		delete(r.pendingClosed, oldestID)
	}
	r.pendingClosed[chatID] = pendingChatClose{reason: reason, at: now}
}

// takeClosedLocked consumes a cached pre-registration close. Caller holds
// d.chat.mu.
func (r *chatRelay) takeClosedLocked(chatID string) (pendingChatClose, bool) {
	pc, ok := r.pendingClosed[chatID]
	if !ok {
		return pendingChatClose{}, false
	}
	delete(r.pendingClosed, chatID)
	if time.Since(pc.at) > pendingChatCloseTTL {
		return pendingChatClose{}, false
	}
	return pc, true
}

// CloseChat tears the machine chat down (the web socket disconnected).
// The expect parameter is the chatEntry returned by BindChatSink — if the
// entry in the map is a DIFFERENT pointer (the machine's chatID counter
// reset on reconnect and a newer handler reused the same chatID), the
// stale handler's defer is a no-op, mirroring UnregisterMachinePeer's
// identity check.
func (d *Daemon) CloseChat(chatID string, expect *chatEntry) {
	d.chat.mu.Lock()
	cur, ok := d.chat.chats[chatID]
	if !ok || cur != expect {
		d.chat.mu.Unlock()
		return
	}
	delete(d.chat.chats, chatID)
	d.chat.mu.Unlock()
	expect.rec.flush()
	expect.closeOnce.Do(func() { close(expect.done) })
	if peer := d.MachinePeer(expect.machineID); peer != nil {
		_ = peer.Notify(context.Background(), link.MethodChatClose, link.ChatCloseParams{ChatID: chatID})
	}
	logging.Infof("chat: %s closed (web-side)", chatID)
}
