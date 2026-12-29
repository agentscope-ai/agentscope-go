package middleware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/audit"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
)

func replyCtx(replyID string) context.Context {
	return audit.WithReplyID(context.Background(), replyID)
}

func TestCrossReplyPattern_DetectedAcrossReplies(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(4))

	// Two identical calls in reply A: within-reply streak 2, cross 2.
	for call := 0; call < 2; call++ {
		if _, err := runActing(m, replyCtx("A"), "search", `{"q":"x"}`, false); err != nil {
			t.Fatalf("reply A call %d must pass: %v", call+1, err)
		}
	}
	// Two more in reply B: within-reply streak resets, cross reaches 4.
	for call := 0; call < 2; call++ {
		if _, err := runActing(m, replyCtx("B"), "search", `{"q":"x"}`, false); err != nil {
			t.Fatalf("reply B call %d must pass: %v", call+1, err)
		}
	}
	prompt := m.OnSystemPrompt(replyCtx("B"), "agent", "base")
	if !strings.Contains(prompt, "across replies") {
		t.Fatalf("cross-reply hint must appear at the threshold: %q", prompt)
	}
	// Fifth identical call overall (third in reply B): within-reply streak
	// is only 3, but the cross-reply streak is 5 > 4.
	if _, err := runActing(m, replyCtx("B"), "search", `{"q":"x"}`, false); !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("cross-reply spin must abort, got %v", err)
	}
}

func TestCrossReplyPattern_DisabledByDefault(t *testing.T) {
	m := NewRepetitionBreaker()
	for call := 0; call < 2; call++ {
		if _, err := runActing(m, replyCtx("A"), "search", `{"q":"x"}`, false); err != nil {
			t.Fatalf("reply A call %d must pass: %v", call+1, err)
		}
	}
	for call := 0; call < 3; call++ {
		if _, err := runActing(m, replyCtx("B"), "search", `{"q":"x"}`, false); err != nil {
			t.Fatalf("reply B call %d must pass without the opt-in: %v", call+1, err)
		}
	}
	prompt := m.OnSystemPrompt(replyCtx("B"), "agent", "base")
	if strings.Contains(prompt, "across replies") {
		t.Fatalf("cross-reply hint must stay off by default: %q", prompt)
	}
}

func TestCrossReplyPattern_HintInFreshReply(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(2))
	for _, rid := range []string{"A", "B"} {
		if _, err := runActing(m, replyCtx(rid), "search", `{}`, false); err != nil {
			t.Fatal(err)
		}
	}
	// A brand-new reply has no within-reply streak, but the cross-reply
	// hint must still surface for the agent.
	prompt := m.OnSystemPrompt(replyCtx("C"), "agent", "base")
	if !strings.Contains(prompt, "across replies") {
		t.Fatalf("cross-reply hint must be keyed by agent only: %q", prompt)
	}
}

func TestCrossReplyPattern_DifferentCallResets(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(3))
	sequence := []struct{ reply, input string }{
		{"r1", `{"q":"x"}`}, {"r2", `{"q":"x"}`},
		{"r3", `{"q":"other"}`},
		{"r4", `{"q":"x"}`}, {"r5", `{"q":"x"}`}, {"r6", `{"q":"x"}`},
	}
	for index, step := range sequence {
		if _, err := runActing(m, replyCtx(step.reply), "search", step.input, false); err != nil {
			t.Fatalf("call %d (%s) must pass, cross streak was reset: %v", index+1, step.reply, err)
		}
	}
	prompt := m.OnSystemPrompt(replyCtx("r6"), "agent", "base")
	if !strings.Contains(prompt, "across replies") {
		t.Fatalf("hint expected once the streak rebuilds to 3: %q", prompt)
	}
	if _, err := runActing(m, replyCtx("r7"), "search", `{"q":"x"}`, false); !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("fourth consecutive identical call across replies must abort, got %v", err)
	}
}

func TestCrossReplyPattern_FailureResets(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(3))
	steps := []struct {
		reply string
		fail  bool
	}{
		{"r1", false}, {"r2", false},
		{"r3", true},
		{"r4", false}, {"r5", false},
	}
	for index, step := range steps {
		_, err := runActing(m, replyCtx(step.reply), "search", `{}`, step.fail)
		if errors.Is(err, agenterrors.ErrToolRepetition) {
			t.Fatalf("call %d must not abort: the failure reset the cross streak", index+1)
		}
	}
}

func TestCrossReplyPattern_AllowlistExempt(t *testing.T) {
	m := NewRepetitionBreaker(
		WithRepetitionCrossReplyThreshold(2),
		WithRepetitionAllowlist("poll"),
	)
	for call := 0; call < 10; call++ {
		if _, err := runActing(m, replyCtx(fmt.Sprintf("r%d", call)), "poll", `{}`, false); err != nil {
			t.Fatalf("allowlisted call %d must pass: %v", call+1, err)
		}
	}
}

func TestCrossReplyPattern_OnReplyDoesNotReset(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(3))
	passthrough := func(ctx context.Context, input ReplyInput) <-chan event.Event {
		ch := make(chan event.Event)
		close(ch)
		return ch
	}
	// Standalone use without reply IDs: OnReply resets the within-reply
	// fallback streak each time, but the cross-reply streak persists.
	for call := 1; call <= 3; call++ {
		for range m.OnReply(context.Background(), ReplyInput{AgentName: "agent"}, passthrough) {
		}
		if _, err := runActing(m, context.Background(), "search", `{}`, false); err != nil {
			t.Fatalf("call %d must pass: %v", call, err)
		}
	}
	for range m.OnReply(context.Background(), ReplyInput{AgentName: "agent"}, passthrough) {
	}
	if _, err := runActing(m, context.Background(), "search", `{}`, false); !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("fourth identical call across OnReply resets must abort, got %v", err)
	}
}

func TestCrossReplyPattern_CustomHint(t *testing.T) {
	m := NewRepetitionBreaker(
		WithRepetitionCrossReplyThreshold(1),
		WithRepetitionCrossReplyHint("custom cross-reply hint"),
	)
	if _, err := runActing(m, replyCtx("A"), "search", `{}`, false); err != nil {
		t.Fatal(err)
	}
	prompt := m.OnSystemPrompt(replyCtx("B"), "agent", "base")
	if !strings.Contains(prompt, "custom cross-reply hint") {
		t.Fatalf("custom hint missing: %q", prompt)
	}
}

func TestCrossReplyPattern_ConcurrentReplies(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionCrossReplyThreshold(50))
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			ctx := replyCtx(fmt.Sprintf("reply-%d", worker))
			for iter := 0; iter < 50; iter++ {
				_, _ = runActing(m, ctx, "search", `{"q":"x"}`, iter%5 == 0)
				_ = m.OnSystemPrompt(ctx, "agent", "base")
			}
		}(worker)
	}
	wg.Wait()
}
