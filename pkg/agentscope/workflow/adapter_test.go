package workflow

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// stubChatModel returns a canned final answer and records the last user text.
type stubChatModel struct {
	answer    string
	calls     atomic.Int64
	lastInput atomic.Value
}

func (m *stubChatModel) Chat(_ context.Context, msgs []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.calls.Add(1)
	if len(msgs) > 0 {
		if text := msgs[len(msgs)-1].GetTextContent("\n"); text != nil {
			m.lastInput.Store(*text)
		}
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: m.answer}},
		IsLast:  true,
	}, nil
}

func (m *stubChatModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *stubChatModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }

// TestWorkflowUnifiedAgentRegistration is the B5-9 regression: the main agent
// type (*agent.UnifiedAgent) can be registered through the adapter and called
// from a script.
func TestWorkflowUnifiedAgentRegistration(t *testing.T) {
	m := &stubChatModel{answer: "unified-answer"}
	ua := agent.NewUnifiedAgent("uni", "you are helpful", m)
	engine := NewEngine(NewMemoryStore())
	engine.Register("uni", NewUnifiedAgentAdapter(ua))
	run, err := engine.Run(context.Background(), `ask("uni", "hi").output`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != RunCompleted {
		t.Fatalf("status = %s (error=%s)", run.Status, run.Error)
	}
	if got := resultString(t, run); got != "unified-answer" {
		t.Fatalf("result = %q, want unified-answer", got)
	}
	if got, _ := m.lastInput.Load().(string); got != "hi" {
		t.Fatalf("model saw input %q, want hi", got)
	}
}

// TestWorkflowUnifiedAgentFanout checks adapters participate in fanout with
// registered names like any other agent.
func TestWorkflowUnifiedAgentFanout(t *testing.T) {
	ua1 := agent.NewUnifiedAgent("u1", "p", &stubChatModel{answer: "a1"})
	ua2 := agent.NewUnifiedAgent("u2", "p", &stubChatModel{answer: "a2"})
	engine := NewEngine(NewMemoryStore())
	engine.Register("first", NewUnifiedAgentAdapter(ua1))
	engine.Register("second", NewUnifiedAgentAdapter(ua2))
	run, err := engine.Run(context.Background(),
		`fanout("t", ["first", "second"]).map(x => x.name + "=" + x.output).join("|")`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := resultString(t, run); got != "first=a1|second=a2" {
		t.Fatalf("result = %q, want first=a1|second=a2", got)
	}
}

func TestUnifiedAgentAdapterReplyArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []any
		want    string
		wantErr string
	}{
		{"string", []any{"plain text"}, "plain text", ""},
		{"msg", []any{message.UserMsg("user", "msg text")}, "msg text", ""},
		{"non-string", []any{42}, "42", ""},
		// No arguments means empty input, which UnifiedAgent rejects.
		{"no args", nil, "", "empty input"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &stubChatModel{answer: "ok"}
			adapter := NewUnifiedAgentAdapter(agent.NewUnifiedAgent("a", "p", m))
			out, err := adapter.Reply(context.Background(), tc.args...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Reply: %v", err)
			}
			if out == nil {
				t.Fatal("nil reply")
			}
			if got, _ := m.lastInput.Load().(string); got != tc.want {
				t.Fatalf("model saw input %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnifiedAgentAdapterNilAgent(t *testing.T) {
	adapter := NewUnifiedAgentAdapter(nil)
	if _, err := adapter.Reply(context.Background(), "x"); err == nil {
		t.Fatal("expected an error from a nil wrapped agent")
	}
	if err := adapter.Observe(context.Background(), nil); err == nil {
		t.Fatal("expected an error from a nil wrapped agent")
	}
}

func TestUnifiedAgentAdapterSurface(t *testing.T) {
	var _ agent.Agent = (*UnifiedAgentAdapter)(nil)
	ua := agent.NewUnifiedAgent("a", "p", &stubChatModel{answer: "ok"})
	adapter := NewUnifiedAgentAdapter(ua)
	id := adapter.ID()
	if id == "" || adapter.ID() != id {
		t.Fatalf("ID must be non-empty and stable, got %q", id)
	}
	if err := adapter.Observe(context.Background(), []*message.Msg{message.UserMsg("u", "note")}); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if err := adapter.Interrupt(context.Background(), nil); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	adapter.SetConsoleOutputEnabled(false)
}

// TestUnifiedAgentAdapterPropagatesReplyError keeps agent failures visible to
// the script as ask().error.
func TestUnifiedAgentAdapterPropagatesReplyError(t *testing.T) {
	m := &stubChatModel{answer: "ok"}
	adapter := NewUnifiedAgentAdapter(agent.NewUnifiedAgent("a", "p", m))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := adapter.Reply(ctx, "x")
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
}
