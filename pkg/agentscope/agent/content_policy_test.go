package agent

import (
	"context"
	"errors"
	"fmt"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"testing"
	"time"
)

func TestContentPolicyRetryMatrix(t *testing.T) {
	for _, tc := range []struct {
		name               string
		phase              model.PolicyPhase
		partial, review    bool
		attempts, fallback int
	}{
		{"output", model.PolicyPhaseOutput, false, false, 3, 1},
		{"input", model.PolicyPhaseInput, false, false, 1, 1},
		{"unknown", model.PolicyPhaseUnknown, false, false, 1, 1},
		{"partial", model.PolicyPhaseOutput, true, false, 1, 0},
		{"review", model.PolicyPhaseOutput, false, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, fallback := 0, 0
			p := &model.ContentPolicyError{AgentError: agenterrors.Wrap(nil, agenterrors.CategoryModel, model.ErrModelContentPolicy.Code, "500 maximum context length blocked"), Phase: tc.phase, PartialOutput: tc.partial, RequiresReview: tc.review}
			m := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
				calls++
				return &model.ChatResponse{Error: p, Usage: &model.ChatUsage{InputTokens: 2}}, nil
			}}
			f := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
				fallback++
				return &model.ChatResponse{}, nil
			}}
			a := NewUnifiedAgent("a", "system", m, WithModelConfig(ModelConfig{MaxRetries: 3, RetryDelay: time.Nanosecond, FallbackModel: f}))
			a.beginTurnStats()
			_, err := a.callModel(context.Background(), nil, nil)
			if calls != tc.attempts || fallback != tc.fallback {
				t.Fatalf("calls=%d fallback=%d err=%v", calls, fallback, err)
			}
			if tc.fallback == 0 && !errors.Is(err, model.ErrModelContentPolicy) {
				t.Fatalf("lost identity: %v", err)
			}
			if a.stats.inputTokens != 2*calls {
				t.Fatalf("usage=%+v", a.stats)
			}
		})
	}
}

func TestPolicySummaryErrorsPreserveState(t *testing.T) {
	p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseOutput, RequiresReview: true}
	m := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
		return &model.ChatResponse{Error: p, Usage: &model.ChatUsage{InputTokens: 5}}, nil
	}}
	state := &AgentState{Summary: "old", Context: []*message.Msg{message.UserMsg("u", "keep this")}}
	a := NewUnifiedAgent("a", "system", m, WithState(state), WithContextConfig(&ContextConfig{ContextSize: 10000}))
	_, err := a.Compact(context.Background())
	if !errors.Is(err, model.ErrModelContentPolicy) || state.Summary != "old" || len(state.Context) != 1 {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	res, err := a.ForkSummary(context.Background(), &ForkSnapshot{Messages: []*message.Msg{message.UserMsg("u", "hello")}}, ForkRequest{Prompt: "summarize"})
	if !errors.Is(err, model.ErrModelContentPolicy) || res.Calls != 1 || res.Usage.InputTokens != 5 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}

type policyStreamModel struct {
	structuredUsageModel
	stream func(context.Context) (<-chan model.ChatResponse, error)
}

func (m *policyStreamModel) ChatStream(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (<-chan model.ChatResponse, error) {
	return m.stream(ctx)
}

func TestPolicyStreamNeverReplayedAndClosesInner(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			calls, fallback := 0, 0
			closed := make(chan struct{})
			p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseOutput, PartialOutput: partial}
			m := &policyStreamModel{stream: func(ctx context.Context) (<-chan model.ChatResponse, error) {
				calls++
				ch := make(chan model.ChatResponse, 2)
				if partial {
					ch <- model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "part"}}}
				}
				ch <- model.ChatResponse{IsLast: true, Error: p, Usage: &model.ChatUsage{InputTokens: 7}}
				go func() { <-ctx.Done(); close(ch); close(closed) }()
				return ch, nil
			}}
			f := &policyStreamModel{stream: func(context.Context) (<-chan model.ChatResponse, error) {
				fallback++
				return nil, errors.New("unexpected fallback")
			}}
			a := NewUnifiedAgent("a", "system", m, WithModelConfig(ModelConfig{MaxRetries: 3, RetryDelay: time.Nanosecond, FallbackModel: f}))
			a.beginTurnStats()
			_, err := a.callModelStreaming(context.Background(), nil, nil, nil, "r")
			if !errors.Is(err, model.ErrModelContentPolicy) || calls != 1 || fallback != 0 || a.stats.inputTokens != 7 {
				t.Fatalf("err=%v calls=%d fallback=%d stats=%+v", err, calls, fallback, a.stats)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("inner stream not canceled")
			}
		})
	}
}

func TestPolicyReplyDoesNotSaveBlockedContent(t *testing.T) {
	p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseOutput, RequiresReview: true}
	state := &AgentState{}
	m := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
		return &model.ChatResponse{Error: p, Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "blocked content"}}}, nil
	}}
	a := NewUnifiedAgent("a", "system", m, WithState(state), WithModelStreaming(false))
	_, err := a.Reply(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected blocked reply")
	}
	for _, msg := range state.Context {
		if msg.Role == message.RoleAssistant {
			t.Fatal("blocked assistant message persisted")
		}
	}
}

func TestPolicyStreamSetupFallback(t *testing.T) {
	for _, review := range []bool{false, true} {
		t.Run(fmt.Sprint(review), func(t *testing.T) {
			p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseInput, RequiresReview: review}
			calls, fallback := 0, 0
			m := &policyStreamModel{stream: func(context.Context) (<-chan model.ChatResponse, error) { calls++; return nil, p }}
			f := &policyStreamModel{stream: func(context.Context) (<-chan model.ChatResponse, error) {
				fallback++
				ch := make(chan model.ChatResponse, 1)
				ch <- model.ChatResponse{IsLast: true}
				close(ch)
				return ch, nil
			}}
			a := NewUnifiedAgent("a", "system", m, WithModelConfig(ModelConfig{MaxRetries: 3, RetryDelay: time.Nanosecond, FallbackModel: f}))
			_, err := a.callModelStreaming(context.Background(), nil, nil, nil, "r")
			if calls != 1 || (review && (!errors.Is(err, model.ErrModelContentPolicy) || fallback != 0)) || (!review && (err != nil || fallback != 1)) {
				t.Fatalf("calls=%d fallback=%d err=%v", calls, fallback, err)
			}
		})
	}
}

func TestPolicyBufferedFallbackAndCancellation(t *testing.T) {
	p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseInput}
	primary := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) { return nil, p }}
	fallback := &structuredUsageModel{call: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
		return &model.ChatResponse{Error: p, Usage: &model.ChatUsage{InputTokens: 3}}, nil
	}}
	a := NewUnifiedAgent("a", "system", primary, WithModelConfig(ModelConfig{FallbackModel: fallback}))
	a.beginTurnStats()
	_, err := a.callModel(context.Background(), nil, nil)
	if !errors.Is(err, model.ErrModelContentPolicy) || a.stats.inputTokens != 3 {
		t.Fatalf("err=%v stats=%+v", err, a.stats)
	}
	ctx, cancel := context.WithCancel(context.Background())
	primary.call = func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
		cancel()
		return nil, p
	}
	_, err = a.callModel(ctx, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}
