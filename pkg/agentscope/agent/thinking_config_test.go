package agent

import (
	"context"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// thinkingCaptureModel records the CallOptions of the last Chat call so a test
// can assert which thinking/effort options the reply loop forwarded.
type thinkingCaptureModel struct {
	got model.CallOptions
}

func (m *thinkingCaptureModel) Chat(_ context.Context, _ []*message.Msg, opts ...model.CallOption) (*model.ChatResponse, error) {
	m.got = model.CallOptions{}
	for _, opt := range opts {
		opt(&m.got)
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}},
		IsLast:  true,
	}, nil
}

func (m *thinkingCaptureModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *thinkingCaptureModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

func TestModelConfigThinkingPassthrough(t *testing.T) {
	m := &thinkingCaptureModel{}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{Enable: true, Budget: 4096, ReasoningEffort: "high", Level: "medium"},
	}))
	if _, err := a.Reply(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if m.got.ThinkingEnable == nil || !*m.got.ThinkingEnable {
		t.Fatalf("ThinkingEnable = %v, want true", m.got.ThinkingEnable)
	}
	if m.got.ThinkingBudget == nil || *m.got.ThinkingBudget != 4096 {
		t.Fatalf("ThinkingBudget = %v, want 4096", m.got.ThinkingBudget)
	}
	if m.got.ReasoningEffort == nil || *m.got.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %v, want high", m.got.ReasoningEffort)
	}
	if m.got.ThinkingLevel == nil || *m.got.ThinkingLevel != "MEDIUM" {
		t.Fatalf("ThinkingLevel = %v, want MEDIUM (normalized)", m.got.ThinkingLevel)
	}
}

func TestModelConfigThinkingDefaultUnset(t *testing.T) {
	m := &thinkingCaptureModel{}
	a := NewUnifiedAgent("bot", "helpful", m)
	if _, err := a.Reply(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if m.got.ThinkingEnable != nil || m.got.ReasoningEffort != nil || m.got.ThinkingLevel != nil {
		t.Fatalf("default config must leave thinking unset: %+v", m.got)
	}
}

func TestModelConfigThinkingDisable(t *testing.T) {
	m := &thinkingCaptureModel{}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelConfig(ModelConfig{Thinking: &ThinkingConfig{Enable: false}}))
	if _, err := a.Reply(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if m.got.ThinkingEnable == nil || *m.got.ThinkingEnable {
		t.Fatalf("ThinkingEnable = %v, want false", m.got.ThinkingEnable)
	}
}
