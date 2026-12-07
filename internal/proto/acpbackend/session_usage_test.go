package acpbackend

import (
	"context"
	"sync"
	"testing"

	"github.com/Sinkear/workloop/internal/acp"
	"github.com/Sinkear/workloop/internal/proto"
)

func TestSessionUsageUpdateConcurrentForwarderReplacement(t *testing.T) {
	s := &session{}
	updates := 256
	replacements := 64
	events := make(chan usageEvent, updates)
	received := 0

	var producers sync.WaitGroup
	producers.Add(1)
	go func() {
		defer producers.Done()
		for i := 0; i < updates; i++ {
			s.OnUsageUpdate(i, 1000, &acp.Cost{Amount: 1, Currency: "USD"})
		}
	}()

	var replacementsWG sync.WaitGroup
	replacementsWG.Add(1)
	go func() {
		defer replacementsWG.Done()
		for i := 0; i < replacements; i++ {
			forwarder := &usageRecorder{events: events}
			s.curMu.Lock()
			s.current = &eventForwarder{delegate: forwarder}
			s.curMu.Unlock()
		}
	}()

	producers.Wait()
	replacementsWG.Wait()
	s.curMu.Lock()
	s.current = nil
	s.curMu.Unlock()
	close(events)
	for range events {
		received++
	}
	if received > updates {
		t.Fatalf("usage recorder received %d events, max %d", received, updates)
	}
}

type usageRecorder struct {
	events chan<- usageEvent
}

func (r *usageRecorder) push(event usageEvent) {
	r.events <- event
}

func (r *usageRecorder) OnAgentMessage(string) {}

func (r *usageRecorder) LoadSession(context.Context, string) error          { return nil }
func (r *usageRecorder) Prompt(context.Context, string) (*proto.Run, error) { return nil, nil }
func (r *usageRecorder) Cancel(context.Context) error                       { return nil }
func (r *usageRecorder) SessionID() string                                  { return "" }
func (r *usageRecorder) Close() error                                       { return nil }
