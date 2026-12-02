package model

import (
	"context"
	"errors"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"testing"
)

func TestPolicyFallbackStopsAfterPartialOutput(t *testing.T) {
	blocked := &ContentPolicyError{AgentError: agenterrors.Wrap(nil, agenterrors.CategoryModel, ErrModelContentPolicy.Code, "blocked"), Phase: PolicyPhaseOutput, PartialOutput: true}
	calls := 0
	primary := &mockChatModel{chatFn: func(context.Context, []*message.Msg, ...CallOption) (*ChatResponse, error) {
		return &ChatResponse{Error: blocked}, nil
	}}
	fallback := &mockChatModel{chatFn: func(context.Context, []*message.Msg, ...CallOption) (*ChatResponse, error) {
		calls++
		return &ChatResponse{}, nil
	}}
	_, err := NewFallbackChatModel(primary, fallback).Chat(context.Background(), nil)
	if !errors.Is(err, ErrModelContentPolicy) || calls != 0 {
		t.Fatalf("err=%v fallback calls=%d", err, calls)
	}
}

func TestPolicyFallbackInputAndUsage(t *testing.T) {
	blocked := &ContentPolicyError{AgentError: ErrModelContentPolicy, Phase: PolicyPhaseInput}
	calls := 0
	usage := &ChatUsage{InputTokens: 2, CacheInputTokens: 1}
	primary := &mockChatModel{chatFn: func(context.Context, []*message.Msg, ...CallOption) (*ChatResponse, error) {
		calls++
		return &ChatResponse{Error: blocked, Usage: usage}, nil
	}}
	success := &ChatResponse{Usage: &ChatUsage{InputTokens: 3}}
	fallback := &mockChatModel{chatFn: func(context.Context, []*message.Msg, ...CallOption) (*ChatResponse, error) { return success, nil }}
	chain := NewFallbackChatModel(primary, fallback)
	chain.MaxRetries = 2
	resp, err := chain.Chat(context.Background(), nil)
	if err != nil || calls != 1 || resp.Usage.InputTokens != 5 || resp.Usage.CacheInputTokens != 1 {
		t.Fatalf("resp=%+v err=%v calls=%d", resp, err, calls)
	}
	if success.Usage.InputTokens != 3 || usage.InputTokens != 2 {
		t.Fatal("provider response mutated")
	}
	if IsContextLimitExceeded(&ContentPolicyError{AgentError: agenterrors.Wrap(nil, agenterrors.CategoryModel, ErrModelContentPolicy.Code, "maximum context length"), Phase: PolicyPhaseInput}) {
		t.Fatal("policy mistaken for overflow")
	}
}

func TestPolicyStructuredOutputStopsStrategies(t *testing.T) {
	p := &ContentPolicyError{AgentError: ErrModelContentPolicy, Phase: PolicyPhaseOutput, RequiresReview: true}
	calls := 0
	m := &mockChatModel{chatFn: func(context.Context, []*message.Msg, ...CallOption) (*ChatResponse, error) {
		calls++
		return &ChatResponse{Error: p, Usage: &ChatUsage{InputTokens: 4}}, nil
	}}
	_, usage, err := GenerateStructuredOutputWithUsage(context.Background(), m, nil, []byte(`{"type":"object"}`))
	if !errors.Is(err, ErrModelContentPolicy) || calls != 1 || usage == nil || usage.InputTokens != 4 {
		t.Fatalf("usage=%+v err=%v calls=%d", usage, err, calls)
	}
}
