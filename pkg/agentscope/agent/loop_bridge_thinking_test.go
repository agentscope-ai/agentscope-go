package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// TestLoopBridgeSendsThinking checks a loop.Loop built from
// UnifiedAgentRunner.LoopOptions() forwards the agent's thinking config on
// every model call, matching the reply loop.
func TestLoopBridgeSendsThinking(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireAnthropicReply)
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false),
		WithModelConfig(ModelConfig{Thinking: &ThinkingConfig{Enable: thinkingBool(true), Budget: 2048}}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := loop.New(NewUnifiedAgentRunner(a).LoopOptions()...).RunSync(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	if body["thinking"] == nil {
		t.Fatal("loop-bridge call must carry the agent's thinking settings")
	}
	var thinking struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	}
	if err := json.Unmarshal(body["thinking"], &thinking); err != nil {
		t.Fatal(err)
	}
	if thinking.Type != "enabled" || thinking.BudgetTokens != 2048 {
		t.Fatalf("thinking = %+v, want enabled with budget 2048", thinking)
	}
}
