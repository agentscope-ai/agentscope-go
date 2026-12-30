package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// forkThinkingServer records every request body and answers the main request
// with "main answer" and later requests with "the summary".
func forkThinkingServer(t *testing.T, response func(call int) string) (*httptest.Server, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, raw)
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response(n))
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), bodies...)
	}
}

func forkThinkingBody(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// TestForkSummarySendsCapturedThinking checks the fork sends the same thinking
// settings as the main request: with thinking enabled, both HTTP bodies must
// carry the identical thinking object so the provider sees the same options.
func TestForkSummarySendsCapturedThinking(t *testing.T) {
	srv, bodies := forkThinkingServer(t, func(call int) string {
		text := "main answer"
		if call > 1 {
			text = "the summary"
		}
		return fmt.Sprintf(`{"id":"msg_%d","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`, call, text)
	})
	m, err := model.NewAnthropicChatModel(&model.AnthropicConfig{APIKey: "fixture", Model: "claude-sonnet-4-5", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("main", "sys", m, WithModelStreaming(false), WithForkCapture(),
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
	if _, err := a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize the work."}); err != nil {
		t.Fatal(err)
	}
	requests := bodies()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want main + fork", len(requests))
	}
	main, fork := forkThinkingBody(t, requests[0]), forkThinkingBody(t, requests[1])
	if main["thinking"] == nil {
		t.Fatal("main request must carry the thinking object (fixture sanity)")
	}
	if string(main["thinking"]) != string(fork["thinking"]) {
		t.Fatalf("fork thinking = %s, want the main request's %s", fork["thinking"], main["thinking"])
	}
}

// TestForkSummaryEffortOnlyWire checks an effort-only config reaches the fork
// as reasoning_effort with no thinking toggle, matching the main request.
func TestForkSummaryEffortOnlyWire(t *testing.T) {
	srv, bodies := forkThinkingServer(t, func(int) string { return thinkingWireOpenAIReply })
	m, err := model.NewVolcengineChatModel(&model.VolcengineConfig{APIKey: "fixture", Model: "doubao-test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("main", "sys", m, WithModelStreaming(false), WithForkCapture(),
		WithModelConfig(ModelConfig{Thinking: &ThinkingConfig{ReasoningEffort: "high"}}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Reply(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	snap, err := a.ForkSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ForkSummary(ctx, snap, ForkRequest{Prompt: "Summarize the work."}); err != nil {
		t.Fatal(err)
	}
	requests := bodies()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want main + fork", len(requests))
	}
	for i, raw := range requests {
		body := forkThinkingBody(t, raw)
		if string(body["reasoning_effort"]) != `"high"` {
			t.Fatalf("request %d reasoning_effort = %s, want \"high\"", i, body["reasoning_effort"])
		}
		if raw, exists := body["thinking"]; exists {
			t.Fatalf("request %d must not send a thinking toggle, got %s", i, raw)
		}
	}
}
