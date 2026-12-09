package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/service"
)

// chatOpenCall is one chat.open the fake machine received.
type chatOpenCall struct {
	params link.ChatOpenParams
	closed bool // the fake machine closed this chat before answering
}

// fakeChatMachine registers a machine peer whose chat.open behaviour is driven
// by answer(callIndex, params). It returns the recorder of every call so tests
// can assert the retry budget and that each attempt minted a fresh chat id.
func fakeChatMachine(t *testing.T, d *Daemon, machineID string,
	answer func(callIndex int, p link.ChatOpenParams) (link.ChatOpenResult, *link.RPCError)) *[]chatOpenCall {
	t.Helper()
	var calls []chatOpenCall
	var counter int32
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	registered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		peer := link.NewPeer(conn)
		peer.Handle(link.MethodChatOpen, func(_ context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var params link.ChatOpenParams
			if err := json.Unmarshal(raw, &params); err != nil {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: err.Error()}
			}
			idx := int(atomic.AddInt32(&counter, 1)) - 1
			res, rpcErr := answer(idx, params)
			calls = append(calls, chatOpenCall{params: params})
			return res, rpcErr
		})
		close(registered)
	}))
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		srv.Close()
		t.Fatalf("dial fake machine: %v", err)
	}
	<-registered
	d.RegisterMachinePeer(machineID, link.NewPeer(conn))
	t.Cleanup(func() {
		if p := d.MachinePeer(machineID); p != nil {
			p.Close()
		}
		conn.Close()
		srv.CloseClientConnections()
		srv.Close()
	})
	return &calls
}

func newChatOpenDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	d, _, agentSvc := newSkillPushDaemon(t)
	ctx := context.Background()
	rt, err := service.NewRuntimeService(d.st).Create(ctx, service.Runtime{Name: "opencode@m1", MachineID: "m1"})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	ag, err := agentSvc.Create(ctx, service.Agent{Name: "chat-reopen-agent", RuntimeID: rt.ID})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return d, ag.ID
}

func waitChatPeer(t *testing.T, d *Daemon, machineID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for d.MachinePeer(machineID) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("machine %q peer never registered", machineID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestOpenChatReopensOnceAfterPreRegistrationClose is the regression for the
// Issue's one-shot session: the CLI closing before registration used to fail
// the whole turn. The same agent/conversation must get one fresh open, and the
// chat that ends up registered must belong to that conversation (so the next
// turn is a continuation, not a blank session).
func TestOpenChatReopensOnceAfterPreRegistrationClose(t *testing.T) {
	d, agentID := newChatOpenDaemon(t)
	calls := fakeChatMachine(t, d, "m1", func(idx int, p link.ChatOpenParams) (link.ChatOpenResult, *link.RPCError) {
		if idx == 0 {
			// The machine's stdout bridge deposits the close first, then the
			// chat.open response arrives — the exact race in daemon.log.
			d.MachineChatClosed(link.ChatClosedParams{ChatID: p.ChatID, Reason: "CLI stdout closed"})
		}
		return link.ChatOpenResult{ChatID: p.ChatID, Cwd: "/tmp/chat"}, nil
	})
	waitChatPeer(t, d, "m1")

	// The conversation already has history: the retried chat must be born with
	// the continuation brief, not just a fresh empty session.
	if _, err := d.chatTurns.Append(context.Background(), service.ChatTurn{
		ConversationID: "conv-reopen", AgentID: agentID,
		Role: service.ChatTurnRoleUser, Text: "上一轮已确认：产品是 workloop",
	}); err != nil {
		t.Fatalf("seed turn: %v", err)
	}

	got, err := d.OpenChatForAgent(context.Background(), agentID, "conv-reopen")
	if err != nil {
		t.Fatalf("OpenChatForAgent: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("chat.open calls = %d, want 2 (one retry)", len(*calls))
	}
	first, second := (*calls)[0].params, (*calls)[1].params
	if first.ChatID == second.ChatID {
		t.Fatalf("retry reused the dead chat id %q", second.ChatID)
	}
	if second.ConversationID != "conv-reopen" || second.AgentID != agentID {
		t.Fatalf("retry params = %+v, want same agent/conversation", second)
	}
	for _, want := range []string{"Conversation Continuity", "产品是 workloop"} {
		if !strings.Contains(second.ChatBrief, want) {
			t.Fatalf("retried session brief missing %q:\n%s", want, second.ChatBrief)
		}
	}
	if got != second.ChatID {
		t.Fatalf("returned chat id = %q, want the retried one %q", got, second.ChatID)
	}
	d.chat.mu.Lock()
	e := d.chat.chats[got]
	d.chat.mu.Unlock()
	if e == nil {
		t.Fatalf("retried chat %q was not registered", got)
	}
	if e.conversationID != "conv-reopen" || e.agentID != agentID {
		t.Fatalf("registered entry = {agent:%q conv:%q}, want the conversation anchor", e.agentID, e.conversationID)
	}
}

// TestOpenChatRetryBudgetIsOne: a machine that keeps closing before
// registration is a broken CLI, not a race — surface the error after exactly
// one retry instead of looping.
func TestOpenChatRetryBudgetIsOne(t *testing.T) {
	d, agentID := newChatOpenDaemon(t)
	calls := fakeChatMachine(t, d, "m1", func(_ int, p link.ChatOpenParams) (link.ChatOpenResult, *link.RPCError) {
		d.MachineChatClosed(link.ChatClosedParams{ChatID: p.ChatID, Reason: "CLI stdout closed"})
		return link.ChatOpenResult{ChatID: p.ChatID}, nil
	})
	waitChatPeer(t, d, "m1")

	_, err := d.OpenChatForAgent(context.Background(), agentID, "conv-budget")
	if err == nil {
		t.Fatal("expected an error when every open closes before registration")
	}
	if !errors.Is(err, errChatClosedBeforeRegistration) {
		t.Fatalf("error = %v, want the pre-registration sentinel", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("chat.open calls = %d, want 2 (initial + one retry)", len(*calls))
	}
}

// TestOpenChatDoesNotRetryOtherFailures: unrelated failures must surface
// immediately — the retry must not mask a real chat.open error.
func TestOpenChatDoesNotRetryOtherFailures(t *testing.T) {
	d, agentID := newChatOpenDaemon(t)
	calls := fakeChatMachine(t, d, "m1", func(_ int, _ link.ChatOpenParams) (link.ChatOpenResult, *link.RPCError) {
		return link.ChatOpenResult{}, &link.RPCError{Code: link.CodeInternal, Message: "spawn failed"}
	})
	waitChatPeer(t, d, "m1")

	if _, err := d.OpenChatForAgent(context.Background(), agentID, "conv-other"); err == nil {
		t.Fatal("expected the chat.open error")
	}
	if len(*calls) != 1 {
		t.Fatalf("chat.open calls = %d, want 1 (no retry for other errors)", len(*calls))
	}
}