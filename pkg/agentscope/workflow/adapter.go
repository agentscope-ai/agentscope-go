package workflow

import (
	"context"
	"fmt"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// UnifiedAgentAdapter adapts *agent.UnifiedAgent to the agent.Agent interface
// so the main agent type can be registered with an Engine.
//
// UnifiedAgent.Reply takes a concrete string; the adapter derives that string
// from the first variadic argument: a string is used as-is, a *message.Msg
// contributes its text content, any other value is formatted with fmt.Sprint.
// No arguments means empty input, which UnifiedAgent rejects.
//
// Interrupt is a no-op (cancellation reaches the agent through ctx, matching
// AgentBase's default) and SetConsoleOutputEnabled is a no-op because
// UnifiedAgent has no console toggle.
type UnifiedAgentAdapter struct {
	inner *agent.UnifiedAgent
	id    string
}

var _ agent.Agent = (*UnifiedAgentAdapter)(nil)

// NewUnifiedAgentAdapter wraps a for registration via Engine.Register. The
// wrapper gets a fresh, stable ID. A nil a yields an adapter whose Reply and
// Observe return an error instead of panicking.
//
// The same *UnifiedAgent must not be used by two concurrent runs: they share
// its conversation state and would mix their answers. Use a separate agent
// (and adapter) per concurrent run.
func NewUnifiedAgentAdapter(a *agent.UnifiedAgent) *UnifiedAgentAdapter {
	return &UnifiedAgentAdapter{inner: a, id: agentscope.GenerateID()}
}

// ID returns the adapter's identifier.
func (u *UnifiedAgentAdapter) ID() string { return u.id }

// Reply forwards to the wrapped UnifiedAgent.Reply with the input derived from
// the first argument.
func (u *UnifiedAgentAdapter) Reply(ctx context.Context, args ...any) (*message.Msg, error) {
	if u.inner == nil {
		return nil, fmt.Errorf("workflow: nil UnifiedAgent")
	}
	var input string
	if len(args) > 0 {
		switch v := args[0].(type) {
		case string:
			input = v
		case *message.Msg:
			if v != nil {
				if text := v.GetTextContent("\n"); text != nil {
					input = *text
				}
			}
		default:
			input = fmt.Sprint(v)
		}
	}
	return u.inner.Reply(ctx, input)
}

// Observe forwards to the wrapped UnifiedAgent.Observe.
func (u *UnifiedAgentAdapter) Observe(ctx context.Context, msgs []*message.Msg) error {
	if u.inner == nil {
		return fmt.Errorf("workflow: nil UnifiedAgent")
	}
	return u.inner.Observe(ctx, msgs)
}

// Interrupt is a no-op; cancellation propagates through ctx.
func (u *UnifiedAgentAdapter) Interrupt(context.Context, *message.Msg) error { return nil }

// SetConsoleOutputEnabled is a no-op; UnifiedAgent has no console toggle.
func (u *UnifiedAgentAdapter) SetConsoleOutputEnabled(bool) {}
