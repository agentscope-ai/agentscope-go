package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// forkBudgetFixture runs one main reply against an Anthropic fixture and
// returns the agent plus its fork snapshot.
func forkBudgetFixture(t *testing.T, thinking *ThinkingConfig, maxOutputTokens int) (*UnifiedAgent, *ForkSnapshot, func() [][]byte) {
	t.Helper()
	srv, bodies := forkThinkingServer(t, func(call int) string {
		text := "main answer"
		if call > 1 {
			text = "the summary"
		}
		return fmt.Sprintf(`{"id":"msg_%d","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`, call, text)
	})
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{
		APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL, MaxOutputTokens: maxOutputTokens,
	})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("main", "sys", m, WithModelStreaming(false), WithForkCapture(),
		WithModelConfig(ModelConfig{Thinking: thinking}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if _, err := a.Reply(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	snap, err := a.ForkSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	return a, snap, bodies
}

func forkWireInt(t *testing.T, raw json.RawMessage) int {
	t.Helper()
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestForkSummaryThinkingBudgetOverPeerCap replays a captured thinking budget
// larger than the fork's output cap (the Coordinator's PeerMaxTokens default
// is twice the edge summary budget, e.g. 5120). Pre-4.7 Claude requires
// budget < max_tokens, so the fork must add the budget on top of the cap and
// still produce the summary instead of failing every background refresh.
func TestForkSummaryThinkingBudgetOverPeerCap(t *testing.T) {
	a, snap, bodies := forkBudgetFixture(t, &ThinkingConfig{Enable: thinkingBool(true), Budget: 8192}, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize the work.", MaxTokens: 5120})
	if err != nil {
		t.Fatalf("fork with budget over the peer cap must still summarize: %v", err)
	}
	if res.Text != "the summary" {
		t.Fatalf("summary = %q, want %q", res.Text, "the summary")
	}
	requests := bodies()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want main + fork", len(requests))
	}
	main, fork := forkThinkingBody(t, requests[0]), forkThinkingBody(t, requests[1])
	if string(main["thinking"]) != string(fork["thinking"]) {
		t.Fatalf("fork thinking = %s, want the main request's %s", fork["thinking"], main["thinking"])
	}
	if got := forkWireInt(t, fork["max_tokens"]); got != 5120+8192 {
		t.Fatalf("fork max_tokens = %d, want cap+budget %d", got, 5120+8192)
	}
}

// TestForkSummaryThinkingBudgetAddsToCap pins the output-cap semantics even
// when the budget fits under the cap: the budget must not consume the cap.
func TestForkSummaryThinkingBudgetAddsToCap(t *testing.T) {
	a, snap, bodies := forkBudgetFixture(t, &ThinkingConfig{Enable: thinkingBool(true), Budget: 2048}, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize the work.", MaxTokens: 5120}); err != nil {
		t.Fatal(err)
	}
	requests := bodies()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want main + fork", len(requests))
	}
	fork := forkThinkingBody(t, requests[1])
	if got := forkWireInt(t, fork["max_tokens"]); got != 5120+2048 {
		t.Fatalf("fork max_tokens = %d, want cap+budget %d", got, 5120+2048)
	}
}

// TestForkSummaryMaxTokensBudgetOverflow checks the cap+budget sum is guarded
// before it wraps into a negative per-call limit.
func TestForkSummaryMaxTokensBudgetOverflow(t *testing.T) {
	a := NewUnifiedAgent("main", "sys", &mockChatModel{}, WithModelStreaming(false), WithForkCapture(),
		WithModelConfig(ModelConfig{Thinking: &ThinkingConfig{Enable: thinkingBool(true), Budget: 2048}}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	snap, err := a.ForkSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize.", MaxTokens: math.MaxInt})
	if err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("err = %v, want an overflow error", err)
	}
}

// TestForkSummaryDefaultBudgetFollowsPerCallCap characterizes the documented
// limitation (see ThinkingConfig.Budget): with Enable=true and no Budget the
// adapter derives the budget from each call's max_tokens, so a capped fork
// sends a different budget than the main request and misses its prompt cache.
// Set an explicit Budget to keep them identical.
func TestForkSummaryDefaultBudgetFollowsPerCallCap(t *testing.T) {
	a, snap, bodies := forkBudgetFixture(t, &ThinkingConfig{Enable: thinkingBool(true)}, 8192)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize the work.", MaxTokens: 5120}); err != nil {
		t.Fatal(err)
	}
	requests := bodies()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want main + fork", len(requests))
	}
	main, fork := forkThinkingBody(t, requests[0]), forkThinkingBody(t, requests[1])
	var mainThinking, forkThinking struct {
		BudgetTokens int `json:"budget_tokens"`
	}
	if err := json.Unmarshal(main["thinking"], &mainThinking); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fork["thinking"], &forkThinking); err != nil {
		t.Fatal(err)
	}
	if mainThinking.BudgetTokens != 4096 || forkThinking.BudgetTokens != 2560 {
		t.Fatalf("budgets main=%d fork=%d, want the documented 4096/2560 split", mainThinking.BudgetTokens, forkThinking.BudgetTokens)
	}
	if got := forkWireInt(t, fork["max_tokens"]); got != 5120 {
		t.Fatalf("fork max_tokens = %d, want the untouched cap 5120", got)
	}
}
