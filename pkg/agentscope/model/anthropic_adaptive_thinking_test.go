package model

import (
	"reflect"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestAnthropicThinkingModeFollowsModel(t *testing.T) {
	adaptive := &anthropicThinking{Type: "adaptive", Display: "summarized"}
	manual := func(budget int) *anthropicThinking {
		return &anthropicThinking{Type: "enabled", BudgetTokens: budget}
	}
	for _, tc := range []struct {
		model     string
		opts      []CallOption
		maxTokens int
		thinking  *anthropicThinking
	}{
		{"claude-opus-4-7", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-opus-4-8", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-opus-5", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-sonnet-5-5", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-haiku-5-5", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-fable-5-1", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		{"claude-opus-4-7-20260416", []CallOption{WithThinking(true, 0)}, 4096, adaptive},
		// A budget is not sent, but still reserves room under the configured limit.
		{"claude-sonnet-5", []CallOption{WithThinking(true, 10000)}, 11024, adaptive},
		// A per-call ceiling is kept; there is no budget that has to fit below it.
		{"claude-sonnet-5", []CallOption{WithThinking(true, 0), WithMaxTokens(512)}, 512, adaptive},
		{"claude-sonnet-5", []CallOption{WithThinking(true, 8000), WithMaxTokens(512)}, 512, adaptive},
		{"claude-sonnet-4-6", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"claude-opus-4-5", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"claude-haiku-4-5-20251001", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"claude-opus-4-20250514", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"claude-3-7-sonnet-latest", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"custom-model", []CallOption{WithThinking(true, 0)}, 4096, manual(2048)},
		{"claude-opus-4-7", []CallOption{WithThinking(false, 0)}, 4096, &anthropicThinking{Type: "disabled"}},
		{"claude-opus-4-7", nil, 4096, nil},
	} {
		m := &AnthropicChatModel{model: tc.model, maxOutputTok: 4096}
		opts := &CallOptions{}
		for _, o := range tc.opts {
			o(opts)
		}
		r, err := m.request([]*message.Msg{}, opts)
		if err != nil {
			t.Errorf("%s: %v", tc.model, err)
			continue
		}
		if r.MaxTokens != tc.maxTokens || !reflect.DeepEqual(r.Thinking, tc.thinking) {
			t.Errorf("%s: max_tokens=%d thinking=%+v, want %d %+v", tc.model, r.MaxTokens, r.Thinking, tc.maxTokens, tc.thinking)
		}
	}
}
