package loop

import (
	"context"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// A non-positive MaxIters must fail fast with a clear error instead of
// silently producing an empty reply (upstream Python #3781, board #239 item 5).
func TestLoopRejectsNonPositiveMaxIters(t *testing.T) {
	for _, n := range []int{0, -1, -25} {
		mc := &mockModelCaller{}
		l := New(WithModelCaller(mc), WithMaxIters(n))
		resp, err := l.RunSync(context.Background(), "hello")
		if err == nil {
			t.Fatalf("MaxIters=%d: expected error, got resp %+v", n, resp)
		}
		if !strings.Contains(err.Error(), "MaxIters must be positive") {
			t.Fatalf("MaxIters=%d: unexpected error %v", n, err)
		}
		if mc.callCount != 0 {
			t.Fatalf("MaxIters=%d: model called %d times, want 0", n, mc.callCount)
		}
	}
}

func TestLoopRunEmitsErrorForNonPositiveMaxIters(t *testing.T) {
	mc := &mockModelCaller{}
	l := New(WithModelCaller(mc), WithMaxIters(0))
	var events []event.Event
	for ev := range l.Run(context.Background(), "hello") {
		events = append(events, ev)
	}
	if len(events) != 1 {
		t.Fatalf("MaxIters=0: want only loop.error, got %v", events)
	}
	if ce, ok := events[0].(event.CustomEvent); !ok || ce.Name != "loop.error" {
		t.Fatalf("MaxIters=0: want loop.error, got %#v", events[0])
	}
	if mc.callCount != 0 {
		t.Fatalf("model called %d times, want 0", mc.callCount)
	}
}

// A positive MaxIters still runs normally (regression guard for the new check).
func TestLoopPositiveMaxItersStillRuns(t *testing.T) {
	mc := &mockModelCaller{responses: []*model.ChatResponse{{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}},
		IsLast:  true,
	}}}
	l := New(WithModelCaller(mc), WithMaxIters(1))
	resp, err := l.RunSync(context.Background(), "hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected a final response")
	}
}
