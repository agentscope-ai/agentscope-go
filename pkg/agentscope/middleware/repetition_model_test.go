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
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// assertSpinBoundary verifies the hint/abort boundary for identical
// successful calls: calls 1..threshold pass, the hint appears at the
// threshold, and call threshold+1 aborts with ErrToolRepetition.
func assertSpinBoundary(t *testing.T, m *RepetitionBreakerMiddleware, ctx context.Context, threshold int) {
	t.Helper()
	for call := 1; call <= threshold; call++ {
		if _, err := runActing(m, ctx, "search", `{"q":"x"}`, false); err != nil {
			t.Fatalf("call %d below threshold %d must pass, got %v", call, threshold, err)
		}
	}
	prompt := m.OnSystemPrompt(ctx, "agent", "base")
	if !strings.Contains(prompt, "different approach") {
		t.Fatalf("hint must appear at threshold %d: %q", threshold, prompt)
	}
	if _, err := runActing(m, ctx, "search", `{"q":"x"}`, false); !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("call past threshold %d must abort, got %v", threshold, err)
	}
}

func TestRepetitionModelThresholds_PerModelOverride(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string]int
		ctxModel  string
		want      int
	}{
		{"lower override", map[string]int{"mini": 2}, "mini", 2},
		{"higher override", map[string]int{"pro": 5}, "pro", 5},
		{"unknown model keeps default", map[string]int{"mini": 2}, "other", 3},
		{"no model name keeps default", map[string]int{"mini": 2}, "", 3},
		{"no overrides ignores ctx model", nil, "mini", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []RepetitionBreakerOption
			if tc.overrides != nil {
				opts = append(opts, WithRepetitionModelThresholds(tc.overrides))
			}
			m := NewRepetitionBreaker(opts...)
			ctx := WithRepetitionModelName(context.Background(), tc.ctxModel)
			assertSpinBoundary(t, m, ctx, tc.want)
		})
	}
}

func TestRepetitionModelErrorThresholds_PerModelOverride(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionModelErrorThresholds(map[string]int{"mini": 2}))
	ctx := WithRepetitionModelName(context.Background(), "mini")

	for call := 1; call <= 2; call++ {
		_, err := runActing(m, ctx, "fetch", `{}`, true)
		if errors.Is(err, agenterrors.ErrToolRepetition) {
			t.Fatalf("failing call %d at/below error threshold must pass through", call)
		}
	}
	prompt := m.OnSystemPrompt(ctx, "agent", "base")
	if !strings.Contains(prompt, "failed repeatedly") {
		t.Fatalf("error hint must appear at the model error threshold: %q", prompt)
	}
	if _, err := runActing(m, ctx, "fetch", `{}`, true); !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("failing call past the model error threshold must abort, got %v", err)
	}

	// The success dimension keeps the global default for the same model.
	successCtx := WithRepetitionModelName(context.Background(), "mini")
	other := NewRepetitionBreaker(WithRepetitionModelErrorThresholds(map[string]int{"mini": 2}))
	assertSpinBoundary(t, other, successCtx, 3)
}

func TestRepetitionModelName_ContextRoundTrip(t *testing.T) {
	base := context.Background()
	if got := RepetitionModelNameFromCtx(base); got != "" {
		t.Fatalf("empty ctx must yield empty name, got %q", got)
	}
	if ctx := WithRepetitionModelName(base, ""); RepetitionModelNameFromCtx(ctx) != "" {
		t.Fatal("empty name must leave ctx unchanged")
	}
	ctx := WithRepetitionModelName(base, "gpt-test")
	if got := RepetitionModelNameFromCtx(ctx); got != "gpt-test" {
		t.Fatalf("round trip failed, got %q", got)
	}
}

func TestRepetitionModelObservedFromModelCall(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionModelThresholds(map[string]int{"mini": 2}))
	ctx := audit.WithReplyID(context.Background(), "reply-1")

	wantResp := &model.ChatResponse{}
	next := func(_ context.Context, _ *ModelCallInput) (*model.ChatResponse, error) {
		return wantResp, nil
	}
	resp, err := m.OnModelCall(ctx, &ModelCallInput{AgentName: "agent", ModelName: "mini"}, next)
	if err != nil || resp != wantResp {
		t.Fatalf("OnModelCall must pass through unchanged, got resp=%v err=%v", resp, err)
	}

	// No ctx model name: the observed name resolves the override.
	assertSpinBoundary(t, m, ctx, 2)

	// A different reply without an observed name falls back to the default.
	otherCtx := audit.WithReplyID(context.Background(), "reply-2")
	assertSpinBoundary(t, m, otherCtx, 3)
}

func TestRepetitionModelName_ContextWinsOverObserved(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionModelThresholds(map[string]int{"mini": 2, "pro": 5}))
	ctx := audit.WithReplyID(context.Background(), "reply-1")
	next := func(_ context.Context, _ *ModelCallInput) (*model.ChatResponse, error) {
		return &model.ChatResponse{}, nil
	}
	if _, err := m.OnModelCall(ctx, &ModelCallInput{AgentName: "agent", ModelName: "pro"}, next); err != nil {
		t.Fatal(err)
	}
	assertSpinBoundary(t, m, WithRepetitionModelName(ctx, "mini"), 2)
}

func TestRepetitionModelThresholds_NonPositiveIgnored(t *testing.T) {
	m := NewRepetitionBreaker(
		WithRepetitionModelThresholds(map[string]int{"mini": 0, "neg": -1}),
		WithRepetitionModelErrorThresholds(map[string]int{"mini": 0}),
	)
	ctx := WithRepetitionModelName(context.Background(), "mini")
	assertSpinBoundary(t, m, ctx, 3)
}

func TestRepetitionModelThresholds_MapCopied(t *testing.T) {
	overrides := map[string]int{"mini": 2}
	m := NewRepetitionBreaker(WithRepetitionModelThresholds(overrides))
	overrides["mini"] = 99
	ctx := WithRepetitionModelName(context.Background(), "mini")
	assertSpinBoundary(t, m, ctx, 2)
}

func TestRepetitionModelNames_BoundedMap(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionModelThresholds(map[string]int{"mini": 2}))
	next := func(_ context.Context, _ *ModelCallInput) (*model.ChatResponse, error) {
		return &model.ChatResponse{}, nil
	}
	for index := 0; index <= streakMapLimit; index++ {
		ctx := audit.WithReplyID(context.Background(), fmt.Sprintf("reply-%d", index))
		if _, err := m.OnModelCall(ctx, &ModelCallInput{AgentName: "agent", ModelName: "mini"}, next); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	size := len(m.modelNames)
	m.mu.Unlock()
	if size > streakMapLimit {
		t.Fatalf("modelNames map must stay bounded, got %d entries", size)
	}
}

func TestRepetitionModelThresholds_ConcurrentHooks(t *testing.T) {
	m := NewRepetitionBreaker(
		WithRepetitionModelThresholds(map[string]int{"mini": 2}),
		WithRepetitionModelErrorThresholds(map[string]int{"mini": 2}),
	)
	next := func(_ context.Context, _ *ModelCallInput) (*model.ChatResponse, error) {
		return &model.ChatResponse{}, nil
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			ctx := WithRepetitionModelName(audit.WithReplyID(context.Background(), fmt.Sprintf("reply-%d", worker)), "mini")
			for iter := 0; iter < 50; iter++ {
				_, _ = runActing(m, ctx, "search", `{"q":"x"}`, iter%3 == 0)
				_, _ = m.OnModelCall(ctx, &ModelCallInput{AgentName: "agent", ModelName: "mini"}, next)
				_ = m.OnSystemPrompt(ctx, "agent", "base")
			}
		}(worker)
	}
	wg.Wait()
}
