package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// newThinkingWireServer serves a buffered chat response and records every
// request body so a test can assert the thinking fields at the HTTP boundary.
func newThinkingWireServer(t *testing.T, response string) (*httptest.Server, chan map[string]json.RawMessage) {
	t.Helper()
	bodies := make(chan map[string]json.RawMessage, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response)
	}))
	t.Cleanup(srv.Close)
	return srv, bodies
}

const thinkingWireOpenAIReply = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

const thinkingWireAnthropicReply = `{"id":"msg_1","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`

// TestThinkingEffortOnlyWireArk checks an effort-only ThinkingConfig at the
// wire: reasoning_effort is sent and no thinking toggle overrides the
// provider default.
func TestThinkingEffortOnlyWireArk(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireOpenAIReply)
	m, err := model.NewVolcengineChatModel(&model.VolcengineConfig{APIKey: "fixture", Model: "doubao-test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false), WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{ReasoningEffort: "high"},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	if string(body["reasoning_effort"]) != `"high"` {
		t.Fatalf("reasoning_effort = %s, want \"high\"", body["reasoning_effort"])
	}
	if raw, exists := body["thinking"]; exists {
		t.Fatalf("effort-only config must not send a thinking toggle, got %s", raw)
	}
}

// TestThinkingEffortOnlyWireAnthropic checks the same guarantee on the
// Anthropic wire: an effort-only config must not send thinking:{type:disabled}.
func TestThinkingEffortOnlyWireAnthropic(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireAnthropicReply)
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false), WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{ReasoningEffort: "high"},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	if raw, exists := body["thinking"]; exists {
		t.Fatalf("effort-only config must leave the provider default, got thinking=%s", raw)
	}
}

// TestThinkingExplicitDisableWire checks an explicit disable still sends
// thinking:{type:disabled} on the Anthropic wire.
func TestThinkingExplicitDisableWire(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireAnthropicReply)
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false), WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{Enable: thinkingBool(false)},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	var thinking struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body["thinking"], &thinking); err != nil {
		t.Fatalf("thinking field missing or invalid: %s", body["thinking"])
	}
	if thinking.Type != "disabled" {
		t.Fatalf("thinking.type = %q, want disabled", thinking.Type)
	}
}

// TestThinkingEnableBudgetWire checks enable+budget sends
// thinking:{type:enabled,budget_tokens:N} on the Anthropic wire.
func TestThinkingEnableBudgetWire(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireAnthropicReply)
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false), WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{Enable: thinkingBool(true), Budget: 2048},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	var thinking struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	}
	if err := json.Unmarshal(body["thinking"], &thinking); err != nil {
		t.Fatalf("thinking field missing or invalid: %s", body["thinking"])
	}
	if thinking.Type != "enabled" || thinking.BudgetTokens != 2048 {
		t.Fatalf("thinking = %+v, want enabled with budget_tokens 2048", thinking)
	}
}

// TestThinkingExplicitDisableWireArk checks an explicit disable maps to the
// Ark thinking object toggle.
func TestThinkingExplicitDisableWireArk(t *testing.T) {
	srv, bodies := newThinkingWireServer(t, thinkingWireOpenAIReply)
	m, err := model.NewVolcengineChatModel(&model.VolcengineConfig{APIKey: "fixture", Model: "doubao-test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", m, WithModelStreaming(false), WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{Enable: thinkingBool(false)},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	if string(body["thinking"]) != `{"type":"disabled"}` {
		t.Fatalf("thinking = %s, want {\"type\":\"disabled\"}", body["thinking"])
	}
}
