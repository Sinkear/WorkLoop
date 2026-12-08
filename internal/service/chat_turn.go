package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/store"
)

// ChatTurnService is the server-side, replayable log of one chat
// conversation's turns (Issue #4, defect 1).
//
// Why a second store next to chat_conversation.messages: that column is an
// opaque JSON array owned by the web client — the server cannot read it, so a
// reopened page, a new ACP session or "come back tomorrow" started with no
// context at all, and every turn re-established what the previous one already
// agreed. chat_turn is the server's own copy: one row per completed turn
// (user / assistant), ordered by a per-conversation seq, with exactly ONE
// role='summary' row carrying the bounded digest of the turns that fell out of
// the window. The runtime never depends on the client blob to resume a
// conversation.
type ChatTurnService struct{ st *store.Store }

// Turn roles. "summary" is service-owned: Append refuses it (only the overflow
// fold writes it), so a caller cannot inject a second summary row.
const (
	ChatTurnRoleUser      = "user"
	ChatTurnRoleAssistant = "assistant"
	ChatTurnRoleSystem    = "system"
	ChatTurnRoleSummary   = "summary"
)

// chatTurnWindow is how many detail turns stay replayable per conversation.
// Older turns are folded into the single summary row (bounded window +
// rolling summary, per the Issue's accepted design).
const chatTurnWindow = 200

// chatTurnTextMaxBytes caps one stored turn. A tool-heavy reply can be
// megabytes; the replayable log keeps the tail (the conclusion), which is what
// a later turn needs, and drops the middle rather than the DB growing without
// bound.
const chatTurnTextMaxBytes = 16 << 10

// chatTurnSummaryMaxBytes caps the summary row (4 KiB, tail kept).
const chatTurnSummaryMaxBytes = 4 << 10

// chatTurnSummaryLineMax caps one folded line inside the summary.
const chatTurnSummaryLineMax = 160

// ChatTurn is one replayable turn.
type ChatTurn struct {
	ConversationID string `json:"conversation_id"`
	Seq            int64  `json:"seq"`
	AgentID        string `json:"agent_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	Role           string `json:"role"`
	Text           string `json:"text"`
	CreatedAt      int64  `json:"created_at"`
}

// ChatTurnReplay is the prompt-assembly view of a conversation: the rolling
// summary (may be empty), the bounded window in seq order, and the most recent
// ACP session id seen for the requested agent ("" when none). SessionID is the
// "resume if you can" anchor; Summary+Turns are the "inject if you cannot"
// fallback.
type ChatTurnReplay struct {
	ConversationID string     `json:"conversation_id"`
	Summary        string     `json:"summary,omitempty"`
	Turns          []ChatTurn `json:"turns"`
	SessionID      string     `json:"session_id,omitempty"`
	Total          int        `json:"total"`
}

// appendMu serializes seq allocation + overflow folding inside this process.
// The daemon and the HTTP server share one process (and one SQLite file, whose
// writers are already serialized), so a process-local lock is enough to make
// "read max seq → insert" atomic and keeps two concurrent writers from each
// folding half of the overflow.
var appendMu sync.Mutex

func NewChatTurnService(st *store.Store) *ChatTurnService {
	return &ChatTurnService{st: st}
}

// Append stores one completed turn and folds the overflow into the summary row
// in the SAME transaction, returning the seq it was assigned.
func (s *ChatTurnService) Append(ctx context.Context, t ChatTurn) (int64, error) {
	t.ConversationID = strings.TrimSpace(t.ConversationID)
	if t.ConversationID == "" {
		return 0, fmt.Errorf("chat turn: conversation_id is required")
	}
	switch t.Role {
	case ChatTurnRoleUser, ChatTurnRoleAssistant, ChatTurnRoleSystem:
	case ChatTurnRoleSummary:
		return 0, fmt.Errorf("chat turn: role %q is service-owned", t.Role)
	case "":
		return 0, fmt.Errorf("chat turn: role is required")
	default:
		return 0, fmt.Errorf("chat turn: unknown role %q", t.Role)
	}
	t.Text = trimTail(strings.TrimSpace(t.Text), chatTurnTextMaxBytes)
	if t.Text == "" {
		return 0, fmt.Errorf("chat turn: text is required")
	}
	if t.CreatedAt <= 0 {
		t.CreatedAt = time.Now().UnixMilli()
	}
	appendMu.Lock()
	defer appendMu.Unlock()
	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("chat turn: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var next int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq),0)+1 FROM chat_turn WHERE conversation_id=?`,
		t.ConversationID).Scan(&next); err != nil {
		return 0, fmt.Errorf("chat turn: next seq: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chat_turn (conversation_id,seq,agent_id,session_id,role,text,created_at)
		 VALUES (?,?,?,?,?,?,?)`,
		t.ConversationID, next, t.AgentID, t.SessionID, t.Role, t.Text, t.CreatedAt); err != nil {
		return 0, fmt.Errorf("chat turn: insert: %w", err)
	}
	if err := foldOverflow(ctx, tx, t.ConversationID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("chat turn: commit: %w", err)
	}
	return next, nil
}

// foldOverflow moves the turns that fell out of the window into the single
// summary row: the oldest overflow rows are rendered as compact lines, appended
// to the existing summary (tail kept, 4 KiB cap), and deleted. Deterministic —
// no extra model call, so replay cost stays flat.
func foldOverflow(ctx context.Context, tx *sql.Tx, conversationID string) error {
	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM chat_turn WHERE conversation_id=? AND seq>0`,
		conversationID).Scan(&count); err != nil {
		return fmt.Errorf("chat turn: count window: %w", err)
	}
	overflow := count - chatTurnWindow
	if overflow <= 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT seq,role,agent_id,text FROM chat_turn
		  WHERE conversation_id=? AND seq>0 ORDER BY seq ASC LIMIT ?`,
		conversationID, overflow)
	if err != nil {
		return fmt.Errorf("chat turn: select overflow: %w", err)
	}
	var (
		lines   []string
		folded  []int64
		lastSeq int64
	)
	for rows.Next() {
		var seq int64
		var role, agentID, text string
		if err := rows.Scan(&seq, &role, &agentID, &text); err != nil {
			_ = rows.Close()
			return fmt.Errorf("chat turn: scan overflow: %w", err)
		}
		lines = append(lines, summaryLine(role, agentID, text))
		folded = append(folded, seq)
		lastSeq = seq
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("chat turn: iterate overflow: %w", err)
	}
	_ = rows.Close()
	if len(folded) == 0 {
		return nil
	}
	var previous string
	err = tx.QueryRowContext(ctx,
		`SELECT text FROM chat_turn WHERE conversation_id=? AND seq=0`,
		conversationID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("chat turn: read summary: %w", err)
	}
	summary := strings.TrimSpace(previous)
	if summary != "" {
		lines = append([]string{summary}, lines...)
	}
	combined := trimTail(strings.Join(lines, "\n"), chatTurnSummaryMaxBytes)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chat_turn (conversation_id,seq,agent_id,session_id,role,text,created_at)
		 VALUES (?,0,'','',?,?,?)
		 ON CONFLICT(conversation_id,seq) DO UPDATE SET text=excluded.text, created_at=excluded.created_at`,
		conversationID, ChatTurnRoleSummary, combined, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("chat turn: write summary: %w", err)
	}
	for _, seq := range folded {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM chat_turn WHERE conversation_id=? AND seq=?`,
			conversationID, seq); err != nil {
			return fmt.Errorf("chat turn: drop folded seq %d: %w", seq, err)
		}
	}
	_ = lastSeq
	return nil
}

// summaryLine renders one folded turn as a single bounded line.
func summaryLine(role, agentID, text string) string {
	who := role
	if role == ChatTurnRoleAssistant && agentID != "" {
		who = "agent:" + agentID
	}
	text = strings.Join(strings.Fields(text), " ")
	return who + ": " + truncate(text, chatTurnSummaryLineMax)
}

// Replay returns the prompt-assembly view: summary + the newest `limit` turns
// (default/maximum: the whole window). agentID scopes only the SessionID
// anchor — the summary and window are conversation-wide, because a multi-agent
// conversation is one shared context.
func (s *ChatTurnService) Replay(ctx context.Context, conversationID, agentID string, limit int) (*ChatTurnReplay, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, fmt.Errorf("chat turn: conversation_id is required")
	}
	if limit <= 0 || limit > chatTurnWindow {
		limit = chatTurnWindow
	}
	out := &ChatTurnReplay{ConversationID: conversationID, Turns: []ChatTurn{}}
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT text FROM chat_turn WHERE conversation_id=? AND seq=0`,
		conversationID).Scan(&out.Summary); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("chat turn: replay summary: %w", err)
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT conversation_id,seq,agent_id,session_id,role,text,created_at
		   FROM chat_turn WHERE conversation_id=? AND seq>0
		  ORDER BY seq DESC LIMIT ?`, conversationID, limit)
	if err != nil {
		return nil, fmt.Errorf("chat turn: replay turns: %w", err)
	}
	for rows.Next() {
		var t ChatTurn
		if err := rows.Scan(&t.ConversationID, &t.Seq, &t.AgentID, &t.SessionID, &t.Role, &t.Text, &t.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("chat turn: scan replay turn: %w", err)
		}
		out.Turns = append(out.Turns, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("chat turn: iterate replay: %w", err)
	}
	_ = rows.Close()
	// DESC scan → restore ascending order for prompt assembly.
	for i, j := 0, len(out.Turns)-1; i < j; i, j = i+1, j-1 {
		out.Turns[i], out.Turns[j] = out.Turns[j], out.Turns[i]
	}
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM chat_turn WHERE conversation_id=? AND seq>0`,
		conversationID).Scan(&out.Total); err != nil {
		return nil, fmt.Errorf("chat turn: count turns: %w", err)
	}
	out.SessionID = s.ResumeSession(ctx, conversationID, agentID)
	return out, nil
}

// ResumeSession returns the newest non-empty ACP session id recorded for
// (conversation, agent) — the anchor a continuation may try to LOAD before
// falling back to summary injection. Empty means "no resumable session".
func (s *ChatTurnService) ResumeSession(ctx context.Context, conversationID, agentID string) string {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return ""
	}
	var sessionID string
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT session_id FROM chat_turn
		  WHERE conversation_id=? AND agent_id=? AND session_id<>''
		  ORDER BY seq DESC LIMIT 1`, conversationID, agentID).Scan(&sessionID)
	if err != nil {
		return ""
	}
	return sessionID
}

// DeleteConversation clears the replay log (the conversation itself was
// deleted, so its turns must not resurface through a replay endpoint).
func (s *ChatTurnService) DeleteConversation(ctx context.Context, conversationID string) error {
	if strings.TrimSpace(conversationID) == "" {
		return ErrNotFound
	}
	if _, err := s.st.DB().ExecContext(ctx,
		`DELETE FROM chat_turn WHERE conversation_id=?`, conversationID); err != nil {
		return fmt.Errorf("chat turn: delete conversation: %w", err)
	}
	return nil
}

// trimTail keeps the last max bytes of s on a rune boundary.
func trimTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return s[cut:]
}

// truncate keeps the first n runes of s.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
