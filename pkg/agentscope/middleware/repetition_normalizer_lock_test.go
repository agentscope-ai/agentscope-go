package middleware

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// actingWithin runs OnActing in a goroutine and fails the test if it does not
// finish within the deadline, so a deadlock fails the test instead of hanging
// the whole suite.
func actingWithin(t *testing.T, m *RepetitionBreakerMiddleware, ctx context.Context, agent, name, input string, deadline time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := &ActingInput{AgentName: agent, ToolCall: message.ToolCallBlock{Type: "tool_call", ID: "tc", Name: name, Input: input}}
		_, _ = m.OnActing(ctx, in, func(_ context.Context, _ *ActingInput) (*tool.ToolResponse, error) {
			return tool.NewTextResponse("ok"), nil
		})
	}()
	select {
	case <-done:
	case <-time.After(deadline):
		t.Fatalf("OnActing for agent %q blocked longer than %v", agent, deadline)
	}
}

// PR #322 review: the normalizer must run OUTSIDE the streak lock — a slow
// callback on one agent may not block another agent's acting or system-prompt
// hooks on the same shared middleware.
func TestRepetitionNormalizerSlowDoesNotBlockOtherAgents(t *testing.T) {
	var enteredOnce sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	m := NewRepetitionBreaker(WithRepetitionNormalizer(func(name, input string) string {
		if name == "slow_tool" {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
		return input
	}))
	ctx, _ := actingCtx(t)

	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		in := &ActingInput{AgentName: "slow-agent", ToolCall: message.ToolCallBlock{Type: "tool_call", ID: "tc", Name: "slow_tool", Input: "{}"}}
		_, _ = m.OnActing(ctx, in, func(_ context.Context, _ *ActingInput) (*tool.ToolResponse, error) {
			return tool.NewTextResponse("ok"), nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow normalizer was never entered")
	}

	// The slow normalizer is still running: another agent must not wait on it.
	actingWithin(t, m, ctx, "fast-agent", "other_tool", `{"q":"x"}`, 5*time.Second)
	promptDone := make(chan string, 1)
	go func() { promptDone <- m.OnSystemPrompt(ctx, "fast-agent", "base") }()
	select {
	case <-promptDone:
	case <-time.After(5 * time.Second):
		t.Fatal("OnSystemPrompt blocked behind the slow normalizer")
	}

	close(release)
	select {
	case <-slowDone:
	case <-time.After(5 * time.Second):
		t.Fatal("slow acting call never finished after release")
	}
}

// PR #322 review: a normalizer that synchronously reads the system prompt used
// to deadlock on the streak mutex held by OnActing. Normalization now happens
// before the lock is taken, so the probe completes.
func TestRepetitionNormalizerReentrantSystemPromptNoDeadlock(t *testing.T) {
	var m *RepetitionBreakerMiddleware
	m = NewRepetitionBreaker(WithRepetitionNormalizer(func(_, input string) string {
		_ = m.OnSystemPrompt(context.Background(), "agent", "probe")
		return input
	}))
	ctx, _ := actingCtx(t)
	actingWithin(t, m, ctx, "agent", "t", "{}", 5*time.Second)
}
