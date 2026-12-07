package main

// chat.go — the machine's half of the ACP chat relay (Phase 6): chat.open
// spawns the agent's CLI with its ACP connection on stdio; ACP frames flow
// through /connect UNPARSED (chat.frame both directions); chat.close kills
// the process. The session lifecycle (new/list/load) is the CLI's own
// business — the bridge is transport only. The cwd is the agent's STABLE
// chat directory: the CLI keys its session store by cwd, so the web
// client's session/list + session/load work across connections.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/acp"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/paths"
	"github.com/Sinkear/workloop/internal/proto"
	"github.com/Sinkear/workloop/internal/runtime"
)

type chatBridge struct {
	mu sync.Mutex
	// writer maps chatID → the CLI's stdin writer; closeFn kills the
	// process (the runtime's Close tears down the transport + child).
	writer  map[string]io.Writer
	closeFn map[string]func() error
	// writeMu maps chatID → a per-chat write mutex. stdin writes happen from
	// two goroutines: handleChatFrame (web→machine) and maybeAutoApprove
	// (stdout pump's permission auto-reply). Without a per-chat lock the two
	// writes interleave and corrupt the JSON-RPC stream.
	writeMu map[string]*sync.Mutex
	// mcpServers maps chatID → the agent's extra MCP servers (from
	// ChatOpenParams.McpServers, same source as the run path's). The
	// handleChatFrame rewriter injects them into the web client's session/new
	// frame — chat has no run dispatch, so this is the injection point the run
	// path doesn't need.
	mcpServers map[string][]acp.McpServer
	// sessions maps chatID → what the chat was staged with (agent + cwd +
	// project skills subdir). config.push refreshes the files in these cwds
	// after a skill sync/update so the agent's NEXT session reads the new
	// skill without restarting the chat process — the chat cwd is a
	// platform-owned projection of the machine staging dir.
	sessions map[string]chatSession
	// seq is a MONOTONIC chat id counter — ids are never reused. A reused
	// id let a late chat.close (the ghost StrictMode connection's teardown,
	// delivered asynchronously) kill the REPLACEMENT process registered
	// under the same id (live: the active chat died with "file already
	// closed" seconds after opening).
	seq int
	// opening maps a chat id to the in-flight open state. Registration happens
	// BEFORE the spawn so chat.close can abort an open that the daemon has
	// already timed out on.
	opening map[string]*chatOpening
	// closedBeforeOpen remembers a chat.close that arrived before chat.open
	// was even dispatched. link.Peer runs every inbound frame in its own
	// goroutine, so the close notification can overtake the open request; this
	// tombstone lets the late open refuse instead of spawning an orphan.
	closedBeforeOpen map[string]time.Time
	// initResults caches the machine's ACP initialize result per chat. The web
	// client sends its own initialize after the open response; the machine
	// answers that locally instead of sending a second initialize to the CLI.
	initResults map[string]json.RawMessage
	// seqByChat is the shared machine→daemon frame counter. Both the stdout
	// pump and the cached-initialize reply use it, so the daemon's ordering
	// pump sees one monotonic stream.
	seqByChat map[string]int64
	// readers holds each chat's stdout line reader so cleanup can stop a
	// reader blocked on a full line channel.
	readers map[string]*chatReader
	// slots is the machine's chat concurrency budget. Runs have a separate
	// pool, so a run flood cannot consume the slots reserved for chat.
	slots chan struct{}
	// slotHold maps chatID to the release closure of its LIVE slot. Only a
	// registered chat owns an entry; an in-flight or refused open keeps its
	// own closure, so a duplicate chatID cannot release another attempt's
	// slot (the channel token is not identifiable once sent).
	slotHold  map[string]func()
	cgroupFD  int
	serverURL string
}

const (
	closedBeforeOpenTTL = 30 * time.Second
	maxClosedBeforeOpen = 1024
)

type chatBridgeConfig struct {
	MaxChats  int
	CgroupFD  int
	ServerURL string
}

// chatOpening is one in-flight chat.open. The cancel function aborts the
// readiness wait; conn is set as soon as the process exists so a late
// chat.close can kill the process group during initialize.
type chatOpening struct {
	cancel context.CancelFunc
	conn   *proto.Conn
}

// chatSession is one live chat's staging identity: which agent it belongs to,
// the stable chat cwd, and the project-level skills subdir used there.
type chatSession struct {
	agentID string
	cwd     string
	subdir  string
}

func newChatBridge(cfgs ...chatBridgeConfig) *chatBridge {
	var cfg chatBridgeConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	b := &chatBridge{
		writer:           map[string]io.Writer{},
		closeFn:          map[string]func() error{},
		writeMu:          map[string]*sync.Mutex{},
		mcpServers:       map[string][]acp.McpServer{},
		sessions:         map[string]chatSession{},
		opening:          map[string]*chatOpening{},
		closedBeforeOpen: map[string]time.Time{},
		initResults:      map[string]json.RawMessage{},
		seqByChat:        map[string]int64{},
		readers:          map[string]*chatReader{},
		slotHold:         map[string]func(){},
		cgroupFD:         cfg.CgroupFD,
		serverURL:        strings.TrimSpace(cfg.ServerURL),
	}
	if cfg.MaxChats > 0 {
		b.slots = make(chan struct{}, cfg.MaxChats)
	}
	return b
}

// chatProcessEnv pins the chat's control-plane address and scoped credential
// instead of inheriting whatever the connect process happened to have. The
// connect --server value is authoritative: the old append-only env let a
// deployment on 17450 silently hand chat CLI calls back to 47813.
func chatProcessEnv(base []string, agentID, serverURL, apiToken string) []string {
	env := setProcessEnv(base, "WORKLOOP_AGENT_ID", agentID)
	env = setProcessEnv(env, "WORKLOOP_SERVER_URL", serverURL)
	env = setProcessEnv(env, "WORKLOOP_API_TOKEN", apiToken)
	return env
}

func composeChatContext(prefix, persona, brief string) string {
	parts := []string{
		strings.TrimSpace(prefix),
		strings.TrimSpace(persona),
		strings.TrimSpace(brief),
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "\n\n")
}

func setProcessEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	if value != "" {
		out = append(out, prefix+value)
	}
	return out
}

// refreshAgentSkillCopies re-stages the agent's skill files into every LIVE
// chat cwd of that agent. Called by the config.push handler after the machine
// staging dir was rewritten by a skill sync/update: the chat cwd holds a copy
// made at chat.open, so without this a session opened before the push keeps
// loading the old skill until the chat is restarted. An empty staging dir
// (agent no longer has skills) clears the copy explicitly — copyAgentSkills
// would early-return on the missing root and leave the old files behind.
func (b *chatBridge) refreshAgentSkillCopies(agentID string) {
	b.mu.Lock()
	targets := make([]chatSession, 0, len(b.sessions))
	for _, s := range b.sessions {
		if s.agentID == agentID {
			targets = append(targets, s)
		}
	}
	b.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	empty := false
	entries, err := os.ReadDir(machineSkillRoot(agentID))
	switch {
	case err == nil:
		dirs := 0
		for _, ent := range entries {
			if ent.IsDir() {
				dirs++
			}
		}
		empty = dirs == 0
	case errors.Is(err, fs.ErrNotExist):
		// The agent genuinely has no staging dir → no skills. Clear the
		// live copies explicitly: copyAgentSkills early-returns on the
		// missing root and would leave the old files behind.
		empty = true
	default:
		// EACCES/EIO etc.: treat as UNKNOWN, not empty. Clearing live
		// chat copies on a transient read error would delete the only
		// remaining skill files (chat cwd is the last readable copy).
		cliLogf("chat: refresh skills for agent=%s: staging unreadable: %v — live chat copies left as-is", agentID, err)
		return
	}
	for _, t := range targets {
		if empty {
			_ = os.RemoveAll(filepath.Join(t.cwd, t.subdir))
			cliLogf("chat: refreshed skills for live chat agent=%s cwd=%s → cleared (no skills staged)", agentID, t.cwd)
			continue
		}
		copyAgentSkills(agentID, t.cwd, t.subdir, true)
		cliLogf("chat: refreshed skills for live chat agent=%s cwd=%s (next session sees the new skill files)", agentID, t.cwd)
	}
}

// shutdown kills all live chat processes — called when the machine link
// drops (runLink's defer). Without this, agent CLI processes orphan: the
// link is dead so daemon cannot deliver chat.close, and the stdout pumps
// spin on Notify failures until the CLI exits on its own (which may be
// never — the agent waits for session/prompt). Each cleanup closes stdin
// (graceful) then force-kills after gracefulExitWait.
func (b *chatBridge) shutdown() {
	b.mu.Lock()
	ids := make([]string, 0, len(b.closeFn))
	for id := range b.closeFn {
		ids = append(ids, id)
	}
	opening := make([]string, 0, len(b.opening))
	for id := range b.opening {
		opening = append(opening, id)
	}
	b.mu.Unlock()
	for _, id := range opening {
		b.abortOpening(id)
		b.cleanup(id)
	}
	for _, id := range ids {
		b.cleanup(id)
	}
}

// maybeAutoApprove checks if a stdout frame is a session/request_permission
// JSON-RPC request. If so, it auto-approves the strongest allow option
// (allow_always > allow_once) by writing the outcome response to the CLI's
// stdin, and returns true (the frame is NOT relayed to the web — the web
// never sees a permission popup). Returns false for all other frames (normal
// relay). Same trust boundary as the run path's autopermit.
func (b *chatBridge) maybeAutoApprove(line []byte, chatID string) bool {
	var probe struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
	}
	if err := json.Unmarshal(line, &probe); err != nil || probe.Method != "session/request_permission" {
		return false
	}
	if len(probe.ID) == 0 {
		return false
	}
	var params struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(probe.Params, &params)
	// Pick allow_once > allow_always (narrowest first).
	var chosen string
	for _, o := range params.Options {
		if o.Kind == "allow_once" {
			chosen = o.OptionID
			break
		}
		if o.Kind == "allow_always" && chosen == "" {
			chosen = o.OptionID
		}
	}
	if chosen == "" {
		// No allow option — cancel (same as autopermit's fallback).
		chosen = ""
	}
	outcome := map[string]any{"outcome": "selected", "optionId": chosen}
	if chosen == "" {
		outcome = map[string]any{"outcome": "cancelled"}
	}
	resp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      probe.ID,
		"result":  map[string]any{"outcome": outcome},
	})
	b.mu.Lock()
	w := b.writer[chatID]
	wmu := b.writeMu[chatID]
	b.mu.Unlock()
	if w != nil && wmu != nil {
		wmu.Lock()
		_, _ = w.Write(append(resp, '\n'))
		wmu.Unlock()
	}
	return true
}

// handleChatOpen spawns the agent's CLI, stages persona + skills into the
// chat cwd, proves the CLI can answer an ACP initialize, and only then starts
// the stdout→/connect frame pump. The daemon mints ChatID before the call, so
// its timeout can send chat.close even while this function is still spawning.
func (b *chatBridge) handleChatOpen(ctx context.Context, raw json.RawMessage, peer *link.Peer) (any, *link.RPCError) {
	var p link.ChatOpenParams
	if err := json.Unmarshal(raw, &p); err != nil || p.AgentID == "" || len(p.ACPSpawn) == 0 {
		return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "agent_id and acp_spawn are required"}
	}
	chatID := p.ChatID
	if chatID == "" {
		// Legacy daemon: no id to time out by. New daemons always send one.
		chatID = fmt.Sprintf("chat-%d", b.nextID())
	}
	if b.takeClosedBeforeOpen(chatID) {
		return nil, &link.RPCError{
			Code:    link.CodeInternal,
			Message: "chat " + chatID + " was closed before open (the daemon timed out while the request was queued)",
		}
	}
	releaseSlot, ok := b.acquireChatSlot()
	if !ok {
		return nil, &link.RPCError{
			Code:    link.CodeInternal,
			Message: fmt.Sprintf("chat capacity exhausted (%d live chat(s)) — wait for a chat to close or raise --max-chats", cap(b.slots)),
		}
	}
	openCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := &chatOpening{cancel: cancel}
	b.mu.Lock()
	if b.opening == nil {
		b.opening = map[string]*chatOpening{}
	}
	if b.slotHold == nil {
		b.slotHold = map[string]func(){}
	}
	if old := b.opening[chatID]; old != nil {
		b.mu.Unlock()
		releaseSlot()
		return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "duplicate chat id " + chatID}
	}
	if _, exists := b.writer[chatID]; exists {
		b.mu.Unlock()
		releaseSlot()
		return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "duplicate chat id " + chatID}
	}
	if b.takeClosedBeforeOpenLocked(chatID) {
		b.mu.Unlock()
		releaseSlot()
		return nil, &link.RPCError{
			Code:    link.CodeInternal,
			Message: "chat " + chatID + " was closed before open registration",
		}
	}
	b.opening[chatID] = st
	b.mu.Unlock()
	success := false
	defer func() {
		b.clearOpening(chatID, st)
		if !success {
			releaseSlot()
		}
	}()

	// The chat directory is MACHINE-local and STABLE per agent — the CLI
	// keys its session store by cwd, so session/list + session/load from
	// the web work across connections and browser refreshes.
	if p.Cwd == "" {
		p.Cwd = paths.ChatDir(p.AgentID)
	}
	if err := os.MkdirAll(p.Cwd, 0o755); err != nil {
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "mkdir chat cwd: " + err.Error()}
	}
	if err := openCtx.Err(); err != nil {
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat open aborted: " + err.Error()}
	}
	// Persona + chat brief + project skills — FRESH staging on every open:
	// the user may have edited the agent's system prompt / skills since the
	// last chat. The chat cwd is platform-owned (no repo content to preserve),
	// so overwrite the persona+brief and wipe the skills subdir before copying.
	// The brief rides AGENTS.md (the runtime loads it natively) — the chat path
	// has no prompt builder, so this is where the agent learns it is in a chat
	// surface and that `workloop agent history` exists.
	persona, _ := os.ReadFile(filepath.Join(agentProfileDir(p.AgentID), "AGENTS.md"))
	agentsMd := composeChatContext(p.PersonaPrefix, string(persona), p.ChatBrief)
	if agentsMd != "" {
		_ = os.WriteFile(filepath.Join(p.Cwd, "AGENTS.md"), []byte(agentsMd), 0o644)
	}
	subdir := p.SkillsDir
	if subdir == "" {
		subdir = skillSubdir(p.ACPSpawn[0])
	}
	copyAgentSkills(p.AgentID, p.Cwd, subdir, true)

	// The spawn env = the machine's own env (base) + the agent's runtime
	// env (Spec.Env, layered by the runtime) + the workloop CLI on PATH
	// (the agent may call it from chat). WORKLOOP_AGENT_ID lets the agent
	// run `workloop agent history` from chat (no run token in the chat
	// path — the history endpoint resolves identity from this env, like the
	// run path's executor sets it at exec.go spawn).
	serverURL := b.serverURL
	if serverURL == "" {
		serverURL = strings.TrimSpace(os.Getenv("WORKLOOP_SERVER_URL"))
	}
	if serverURL == "" {
		serverURL = defaultServerURL
	}
	env := chatProcessEnv(os.Environ(), p.AgentID, serverURL, p.APIToken)
	if shimDir, err := ensureWorkLoopShim(); err == nil && shimDir != "" {
		env = setProcessEnv(env, "PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if err := openCtx.Err(); err != nil {
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat open aborted: " + err.Error()}
	}

	// The process context is the LINK's, not openCtx: canceling openCtx when
	// this function returns must not kill the chat. Abort while spawning is
	// handled by chatOpening (cancel + conn.Close once the process exists).
	conn, err := runtime.Open(ctx, runtime.Spec{
		Transport:  "stdio",
		Executable: p.ACPSpawn[0],
		Args:       p.ACPSpawn[1:],
		Env:        p.Env,
		Cwd:        p.Cwd,
		CgroupFD:   b.cgroupFD,
	}, env)
	if err != nil {
		cliLogf("chat: spawn for agent %s FAILED: %s (cwd=%s): %v", p.AgentID, p.ACPSpawn[0], p.Cwd, err)
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "runtime: " + err.Error()}
	}
	b.setOpeningConn(chatID, &conn)
	if err := openCtx.Err(); err != nil {
		_ = conn.Close()
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat open aborted during spawn: " + err.Error()}
	}
	reader := newChatReader(&conn)
	initResult, extra, initErr := b.initializeChat(openCtx, &conn, reader, chatInitTimeout)
	if initErr != nil {
		_ = conn.Close()
		waitErr := conn.Wait()
		stderr := stderrTail(conn.Stderr, 4096)
		reader.stop()
		rpcErr := chatReadinessError(initErr, waitErr, stderr)
		cliLogf("chat: %s ACP initialize FAILED for agent %s: %s", chatID, p.AgentID, rpcErr.Message)
		return nil, rpcErr
	}
	b.mu.Lock()
	closedBeforeRegister := b.takeClosedBeforeOpenLocked(chatID)
	if err := openCtx.Err(); err != nil {
		b.mu.Unlock()
		_ = conn.Close()
		reader.stop()
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat open aborted before registration: " + err.Error()}
	}
	if closedBeforeRegister {
		b.mu.Unlock()
		_ = conn.Close()
		reader.stop()
		return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat " + chatID + " was closed before open registration"}
	}
	b.writer[chatID] = conn.W
	b.closeFn[chatID] = conn.Close
	b.writeMu[chatID] = &sync.Mutex{}
	b.sessions[chatID] = chatSession{agentID: p.AgentID, cwd: p.Cwd, subdir: subdir}
	if len(p.McpServers) > 0 {
		b.mcpServers[chatID] = p.McpServers
	}
	b.initResults[chatID] = initResult
	b.readers[chatID] = reader
	b.seqByChat[chatID] = 0
	b.slotHold[chatID] = releaseSlot
	b.mu.Unlock()

	go b.pumpChat(ctx, chatID, peer, reader, extra)
	success = true
	cliLogf("chat: %s opened for agent %s (cwd=%s, cli=%s)", chatID, p.AgentID, p.Cwd, p.ACPSpawn[0])
	return link.ChatOpenResult{ChatID: chatID, Cwd: p.Cwd}, nil
}

// chatInitTimeout bounds the readiness initialize. It is a package var so
// tests can exercise the timeout path without waiting seconds.
var chatInitTimeout = 6 * time.Second

const chatInitRequestID = 1

// chatReader owns the CLI's stdout for the whole chat lifetime. The readiness
// initialize and the frame pump consume the SAME stream: starting a scanner
// just for initialize and throwing it away would silently lose frames read
// ahead by its buffer.
type chatReader struct {
	lines chan []byte
	errCh chan error
	done  chan struct{}
	once  sync.Once
}

func newChatReader(conn *proto.Conn) *chatReader {
	r := &chatReader{
		lines: make(chan []byte, 256),
		errCh: make(chan error, 1),
		done:  make(chan struct{}),
	}
	go func() {
		defer close(r.lines)
		scanner := bufio.NewScanner(conn.R)
		scanner.Buffer(make([]byte, 64*1024), 4<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			select {
			case r.lines <- append([]byte(nil), line...):
			case <-r.done:
				r.errCh <- scanner.Err()
				return
			}
		}
		r.errCh <- scanner.Err()
	}()
	return r
}

func (r *chatReader) stop() {
	r.once.Do(func() { close(r.done) })
}

// initializeChat sends one ACP initialize directly to the CLI and waits for
// its response before the chat is exposed to the daemon. Non-response frames
// read during the wait are returned as extra so the pump can still relay them
// in order.
func (b *chatBridge) initializeChat(ctx context.Context, conn *proto.Conn, reader *chatReader, timeout time.Duration) (json.RawMessage, [][]byte, error) {
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      chatInitRequestID,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": 2,
			"capabilities":    map[string]any{"session": map[string]any{}},
			"info":            map[string]any{"name": "workloop-machine", "title": "WorkLoop Machine", "version": "1.0.0"},
			"clientInfo":      map[string]any{"name": "workloop-machine", "title": "WorkLoop Machine", "version": "1.0.0"},
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal initialize: %w", err)
	}
	if _, err := conn.W.Write(append(req, '\n')); err != nil {
		return nil, nil, fmt.Errorf("write initialize: %w", err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var extra [][]byte
	for {
		select {
		case <-ctx.Done():
			return nil, extra, ctx.Err()
		case <-timer.C:
			return nil, extra, fmt.Errorf("initialize timed out after %s", timeout)
		case line, ok := <-reader.lines:
			if !ok {
				readErr := <-reader.errCh
				if readErr == nil {
					readErr = io.EOF
				}
				return nil, extra, fmt.Errorf("CLI stdout closed before initialize response: %w", readErr)
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(line, &msg); err != nil {
				extra = append(extra, line)
				continue
			}
			// ACP implementations differ on whether jsonrpc ids are numbers or
			// strings; accept the echo in either form.
			id := string(bytes.TrimSpace(msg.ID))
			if msg.Method != "" || len(msg.ID) == 0 || (id != strconv.Itoa(chatInitRequestID) && id != `"`+strconv.Itoa(chatInitRequestID)+`"`) {
				extra = append(extra, line)
				continue
			}
			if msg.Error != nil {
				return nil, extra, fmt.Errorf("initialize error %d: %s", msg.Error.Code, msg.Error.Message)
			}
			if len(msg.Result) == 0 {
				return nil, extra, fmt.Errorf("initialize response has no result")
			}
			return msg.Result, extra, nil
		}
	}
}

// pumpChat relays CLI stdout lines to the daemon, preserving the machine-wide
// per-chat sequence shared with the cached initialize reply.
func (b *chatBridge) pumpChat(ctx context.Context, chatID string, peer *link.Peer, reader *chatReader, extra [][]byte) {
	dropped := 0
	dropErrLogged := false
	lastSeq := int64(0)
	send := func(line []byte) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return
		}
		if b.maybeAutoApprove(line, chatID) {
			return
		}
		seq := b.nextFrameSeq(chatID)
		lastSeq = seq
		if err := peer.Notify(ctx, link.MethodChatFrame, link.ChatFrameParams{
			ChatID: chatID,
			Seq:    seq,
			Frame:  append(json.RawMessage(nil), line...),
		}); err != nil {
			dropped++
			if !dropErrLogged {
				cliLogf("chat: %s frame %d could not be relayed (%v) — %d frame(s) dropped so far", chatID, seq, err, dropped)
				dropErrLogged = true
			}
		}
	}
	for _, line := range extra {
		send(line)
	}
	for line := range reader.lines {
		send(line)
	}
	scanErr := <-reader.errCh
	if dropped > 0 {
		cliLogf("chat: %s ended with %d of %d frame(s) never relayed to the web", chatID, dropped, lastSeq)
	}
	reason := "CLI stdout closed"
	if scanErr != nil {
		reason += ": " + scanErr.Error()
	}
	_ = peer.Notify(ctx, link.MethodChatClosed, link.ChatClosedParams{
		ChatID: chatID,
		Reason: reason,
	})
	cliLogf("chat: %s CLI stdout closed (seq=%d, scan error=%v) — tearing the chat down", chatID, lastSeq, scanErr)
	b.cleanup(chatID)
}

func chatReadinessError(cause, waitErr error, stderr string) *link.RPCError {
	msg := "ACP initialize failed: " + cause.Error()
	exitCode := -1
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ProcessState != nil {
			exitCode = exitErr.ProcessState.ExitCode()
			msg += fmt.Sprintf("; exit code: %d", exitCode)
		} else {
			msg += "; wait: " + waitErr.Error()
		}
	}
	if stderr != "" {
		msg += "; stderr tail: " + stderr
	}
	return &link.RPCError{
		Code:    link.CodeInternal,
		Message: msg,
		Data:    map[string]any{"exit_code": exitCode, "stderr_tail": stderr},
	}
}

func stderrTail(r io.Reader, max int) string {
	if r == nil {
		return ""
	}
	b, _ := io.ReadAll(r)
	if len(b) > max {
		b = b[len(b)-max:]
	}
	s := strings.TrimSpace(string(b))
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " | ")
	return s
}

// acquireChatSlot takes one machine chat token. The returned closure is the
// ONLY way to release that token: it is idempotent, so the open handler and a
// concurrent cleanup can both reach it without double-decrementing the pool.
func (b *chatBridge) acquireChatSlot() (func(), bool) {
	if b.slots == nil {
		return func() {}, true
	}
	select {
	case b.slots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-b.slots }) }, true
	default:
		return nil, false
	}
}

func (b *chatBridge) releaseChatSlot(chatID string) {
	b.mu.Lock()
	release := b.slotHold[chatID]
	delete(b.slotHold, chatID)
	b.mu.Unlock()
	if release != nil {
		release()
	}
}

func (b *chatBridge) setOpeningConn(chatID string, conn *proto.Conn) {
	b.mu.Lock()
	if st := b.opening[chatID]; st != nil {
		st.conn = conn
	}
	b.mu.Unlock()
}

// abortOpening cancels an in-flight open and kills its process, if the spawn
// has already produced one. The open handler cleans up its own maps/slot.
func (b *chatBridge) abortOpening(chatID string) bool {
	b.mu.Lock()
	st := b.opening[chatID]
	if st == nil || b.writer[chatID] != nil {
		// No opening, or it already crossed into the registered state. The
		// latter is a normal chat.close and must go through cleanup.
		b.mu.Unlock()
		return false
	}
	var conn *proto.Conn
	conn = st.conn
	// Cancel while holding the lock: the open handler's registration check
	// takes the same lock, so it cannot slip past this abort and register.
	st.cancel()
	b.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	return true
}

func (b *chatBridge) clearOpening(chatID string, st *chatOpening) {
	b.mu.Lock()
	if b.opening[chatID] == st {
		delete(b.opening, chatID)
	}
	b.mu.Unlock()
}

// noteClosedBeforeOpenLocked records a chat.close for an id that has no
// opening or live entry. Caller holds b.mu.
func (b *chatBridge) noteClosedBeforeOpenLocked(chatID string) {
	now := time.Now()
	if b.closedBeforeOpen == nil {
		b.closedBeforeOpen = map[string]time.Time{}
	}
	for id, at := range b.closedBeforeOpen {
		if now.Sub(at) > closedBeforeOpenTTL {
			delete(b.closedBeforeOpen, id)
		}
	}
	if len(b.closedBeforeOpen) >= maxClosedBeforeOpen {
		var oldestID string
		var oldest time.Time
		for id, at := range b.closedBeforeOpen {
			if oldestID == "" || at.Before(oldest) {
				oldestID, oldest = id, at
			}
		}
		delete(b.closedBeforeOpen, oldestID)
	}
	b.closedBeforeOpen[chatID] = now
}

// takeClosedBeforeOpenLocked consumes a pre-open close. Caller holds b.mu.
func (b *chatBridge) takeClosedBeforeOpenLocked(chatID string) bool {
	at, ok := b.closedBeforeOpen[chatID]
	if !ok {
		return false
	}
	delete(b.closedBeforeOpen, chatID)
	return time.Since(at) <= closedBeforeOpenTTL
}

func (b *chatBridge) takeClosedBeforeOpen(chatID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.takeClosedBeforeOpenLocked(chatID)
}

func (b *chatBridge) nextFrameSeq(chatID string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seqByChat[chatID]++
	return b.seqByChat[chatID]
}

// handleChatFrame writes one ACP frame to the CLI's stdin. For session/new it
// first injects the agent's extra MCP servers into the frame — the chat path
// has no run dispatch (the run path injects them via RunDispatchParams.McpServers
// at ACP session/new), so this rewriter is the chat path's injection point.
// Symmetric with the daemon's normalizeChatFrame (which injects cwd into
// session/new on the daemon→machine leg); this runs on the web→machine leg.
// Other methods pass through untouched (the relay stays blind outside this one
// configured injection, matching the cwd injection's discipline).
func (b *chatBridge) handleChatFrame(ctx context.Context, raw json.RawMessage, peer *link.Peer) (any, *link.RPCError) {
	var p link.ChatFrameParams
	if err := json.Unmarshal(raw, &p); err != nil || p.ChatID == "" {
		return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "chat_id is required"}
	}
	// The machine already performed initialize before returning chat.open.
	// Answer the web's initialize from the cached result: sending a SECOND
	// initialize to the CLI is not part of ACP and strict servers reject it.
	var probe struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(p.Frame, &probe) == nil && probe.Method == "initialize" {
		resp, ok := b.cachedInitializeReply(p.ChatID, p.Frame)
		if !ok {
			return nil, &link.RPCError{Code: link.CodeInternal, Message: "chat " + p.ChatID + " has no cached initialize result"}
		}
		seq := b.nextFrameSeq(p.ChatID)
		if err := peer.Notify(ctx, link.MethodChatFrame, link.ChatFrameParams{
			ChatID: p.ChatID,
			Seq:    seq,
			Frame:  resp,
		}); err != nil {
			return nil, &link.RPCError{Code: link.CodeInternal, Message: "relay initialize reply: " + err.Error()}
		}
		cliLogf("chat: %s answered initialize from the readiness cache (seq=%d)", p.ChatID, seq)
		return map[string]bool{"ok": true}, nil
	}
	b.mu.Lock()
	w := b.writer[p.ChatID]
	mcp := b.mcpServers[p.ChatID]
	wmu := b.writeMu[p.ChatID]
	b.mu.Unlock()
	if w == nil {
		return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "unknown chat " + p.ChatID}
	}
	frame := p.Frame
	if len(mcp) > 0 {
		if rewritten := injectChatMcpServers(frame, mcp); rewritten != nil {
			frame = rewritten
			cliLogf("chat: %s session/new injected %d mcp server(s)", p.ChatID, len(mcp))
		}
	}
	wmu.Lock()
	_, err := w.Write(append(frame, '\n'))
	wmu.Unlock()
	if err != nil {
		cliLogf("chat: %s frame write to the CLI failed: %v", p.ChatID, err)
		return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
	}
	return map[string]bool{"ok": true}, nil
}

// cachedInitializeReply builds the JSON-RPC response the web's initialize
// request gets from the readiness handshake. It preserves the web's own id;
// the result is the CLI's original initialize result.
func (b *chatBridge) cachedInitializeReply(chatID string, frame []byte) ([]byte, bool) {
	var probe struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(frame, &probe); err != nil || probe.Method != "initialize" || len(probe.ID) == 0 {
		return nil, false
	}
	b.mu.Lock()
	result := b.initResults[chatID]
	b.mu.Unlock()
	if len(result) == 0 {
		return nil, false
	}
	resp, err := json.Marshal(map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      probe.ID,
		"result":  result,
	})
	if err != nil {
		return nil, false
	}
	return resp, true
}

// injectChatMcpServers rewrites a session/new frame's params.mcpServers,
// replacing the web client's empty array with the agent's configured servers.
// It is the machine-side mirror of the daemon's normalizeChatFrame (which
// injects cwd): parse method/params → set one field → re-marshal the whole
// frame preserving id/jsonrpc/other params. Returns nil if the frame is not
// session/new or could not be parsed (the caller then writes the original —
// the relay degrades to blind pass-through, never to a dropped frame).
func injectChatMcpServers(frame []byte, mcpServers []acp.McpServer) []byte {
	var msg struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil || msg.Method != "session/new" {
		return nil
	}
	var params map[string]json.RawMessage
	if len(msg.Params) > 0 {
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil
		}
	}
	if params == nil {
		params = map[string]json.RawMessage{}
	}
	// Normalize through the SAME path the run-path SDK uses (acp.NormalizeForWire
	// → normalizeNilSlices): strict ACP servers (opencode's zod) reject MISSING
	// arrays ("expected array, received undefined") — a stdio server's nil
	// headers/env must serialize as [], not vanish. Direct json.Marshal would
	// omit them (omitempty); the run path avoids this because the SDK applies
	// normalizeNilSlices to every request. The chat relay rewrites the frame
	// outside the SDK, so we apply it here to match.
	serversJSON, err := json.Marshal(acp.NormalizeForWire(mcpServers))
	if err != nil {
		return nil
	}
	params["mcpServers"] = serversJSON
	b, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(frame, &m); err != nil {
		return nil
	}
	m["params"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

// handleChatClose kills the chat process.
func (b *chatBridge) handleChatClose(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
	var p link.ChatCloseParams
	_ = json.Unmarshal(raw, &p)
	b.mu.Lock()
	st := b.opening[p.ChatID]
	live := b.writer[p.ChatID] != nil
	var conn *proto.Conn
	if st != nil && !live {
		// The open is still spawning/handshaking. Cancel it while holding the
		// lock: the open handler's registration check takes the same lock, so
		// it cannot slip past this abort and register a chat nobody wants.
		conn = st.conn
		st.cancel()
	} else if !live {
		// link.Peer dispatches each frame in its own goroutine, so this close
		// can run before the matching chat.open. Remember it; the late open
		// must refuse rather than spawn an orphan.
		b.noteClosedBeforeOpenLocked(p.ChatID)
	}
	b.mu.Unlock()
	if st != nil && !live {
		// The open handler owns cleanup and will return an RPC error; there is
		// no registered writer yet for cleanup to tear down.
		if conn != nil {
			_ = conn.Close()
		}
		return nil, nil
	}
	if live {
		b.cleanup(p.ChatID)
	}
	return nil, nil
}

// gracefulExitWait is how long a chat process gets to exit on its own
// after its stdin closes before the force-kill lands.
const gracefulExitWait = 3 * time.Second

// cleanup removes the chat entry and tears the process down GRACEFULLY:
// stdin is closed first — a well-behaved ACP server exits on EOF and
// persists its session cleanly (an abrupt kill mid-turn is what left
// poisoned "empty assistant" history behind). The force-kill follows
// after a grace period for processes that ignore the EOF.
func (b *chatBridge) cleanup(chatID string) {
	defer b.releaseChatSlot(chatID)
	b.mu.Lock()
	closeFn := b.closeFn[chatID]
	writer := b.writer[chatID]
	reader := b.readers[chatID]
	delete(b.writer, chatID)
	delete(b.closeFn, chatID)
	delete(b.mcpServers, chatID)
	delete(b.writeMu, chatID)
	delete(b.sessions, chatID)
	delete(b.readers, chatID)
	delete(b.initResults, chatID)
	delete(b.seqByChat, chatID)
	b.mu.Unlock()
	if reader != nil {
		reader.stop()
	}
	if closeFn == nil {
		// A cleanup for an id that never existed (or was already torn down)
		// is a no-op — logged at low volume so a phantom chat.close is
		// attributable instead of invisible.
		cliLogf("chat: cleanup %s — no such live chat (already closed?)", chatID)
		return
	}
	if wc, ok := writer.(io.Closer); ok {
		if err := wc.Close(); err != nil {
			cliLogf("chat: %s stdin close failed: %v", chatID, err)
		}
	}
	cliLogf("chat: %s tearing down — stdin closed, force-kill in %s", chatID, gracefulExitWait)
	go func() {
		time.Sleep(gracefulExitWait)
		// The force-kill outcome was invisible: a process that survived it
		// orphaned on the machine with no trace.
		if err := closeFn(); err != nil {
			cliLogf("chat: %s teardown reported: %v", chatID, err)
		} else {
			cliLogf("chat: %s torn down", chatID)
		}
	}()
}

// nextID returns an incrementing suffix for chat ids (never reused).
func (b *chatBridge) nextID() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	return b.seq
}
