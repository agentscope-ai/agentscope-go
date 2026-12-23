package loop

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestLengthTruncatedToolBatchIsNotDispatched(t *testing.T) {
	for _, input := range []string{`{"partial":`, `{}`} {
		t.Run(input, func(t *testing.T) {
			mc := &mockModelCaller{responses: []*model.ChatResponse{{
				StopReason: model.StopReasonLength,
				Content: []message.ContentBlock{
					message.TextBlock{Type: "text", Text: "partial"},
					message.ToolCallBlock{Type: "tool_call", ID: "one", Name: "bash", Input: input, State: message.ToolCallPending},
				}, IsLast: true,
			}}}
			te := &mockToolExecutor{}
			l := New(WithModelCaller(mc), WithToolExecutor(te), WithMaxIters(2))
			result, _ := l.RunSync(context.Background(), "run")
			if te.callCount != 0 {
				t.Errorf("truncated tool dispatched %d times", te.callCount)
			}
			if result == nil || result.GetTextContent() != "partial" {
				t.Errorf("partial text lost: %#v", result)
			}
			for _, m := range l.cfg.ContextManager.Messages() {
				if len(m.GetContentBlocks(message.ContentBlockToolCall)) != 0 {
					t.Error("unsafe call persisted in history")
				}
			}
		})
	}
}

func TestTruncatedToolBatchReportsRejection(t *testing.T) {
	mc := &mockModelCaller{responses: []*model.ChatResponse{{
		StopReason: model.StopReasonLength,
		Content: []message.ContentBlock{
			message.ToolCallBlock{ID: "one", Name: "echo", Input: `{"fixture":"call-argument"}`, State: message.ToolCallPending},
			message.ToolResultBlock{ID: "one", Name: "echo", Output: "tool-result-fixture"},
			message.ToolCallBlock{Input: `{}`, State: message.ToolCallPending},
		},
	}, {Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "next"}}}}}
	te := &mockToolExecutor{}
	l := New(WithModelCaller(mc), WithToolExecutor(te), WithMaxIters(2))
	var payloads []string
	for ev := range l.Run(t.Context(), "run") {
		if e, ok := ev.(event.CustomEvent); ok && e.Name == "truncated_tool_batch_rejected" {
			data, err := json.Marshal(e.Value)
			if err != nil {
				t.Error(err)
			}
			payloads = append(payloads, string(data))
		}
	}
	want := `{"calls":[{"id":"one","name":"echo"},{"id":"","name":""}],"count":2}`
	if len(payloads) != 1 || payloads[0] != want {
		t.Errorf("rejection payloads = %v, want exactly one %s", payloads, want)
	}
	if te.callCount != 0 || mc.callCount != 1 {
		t.Fatalf("tool calls=%d model calls=%d", te.callCount, mc.callCount)
	}
	for _, msg := range l.cfg.ContextManager.Messages() {
		if msg.Role == message.RoleAssistant && len(msg.Content) == 0 {
			t.Fatal("empty assistant message saved")
		}
	}
	if _, err := l.RunSync(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if te.callCount != 0 {
		t.Fatal("truncated tool dispatched on next turn")
	}
}

func TestCompleteToolBatchStillRuns(t *testing.T) {
	mc := &mockModelCaller{responses: []*model.ChatResponse{{StopReason: model.StopReasonToolCalls,
		Content: []message.ContentBlock{message.ToolCallBlock{ID: "one", Name: "bash", Input: `{}`, State: message.ToolCallPending}}}}}
	te := &mockToolExecutor{}
	l := New(WithModelCaller(mc), WithToolExecutor(te), WithMaxIters(2))
	_, _ = l.RunSync(context.Background(), "run")
	if te.callCount != 1 {
		t.Fatalf("complete tool ran %d times", te.callCount)
	}
}

func TestAcceptedToolBatchDoesNotReportRejection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		content message.ContentBlock
	}{
		{"complete", model.StopReasonToolCalls, message.ToolCallBlock{ID: "one", Name: "echo", Input: `{}`, State: message.ToolCallPending}},
		{"text-only", model.StopReasonLength, message.TextBlock{Text: "partial"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := &mockModelCaller{responses: []*model.ChatResponse{{StopReason: tc.reason, Content: []message.ContentBlock{tc.content}, IsLast: true}}}
			l := New(WithModelCaller(mc), WithToolExecutor(&mockToolExecutor{}), WithMaxIters(2))
			for ev := range l.Run(t.Context(), "run") {
				if e, ok := ev.(event.CustomEvent); ok && e.Name == "truncated_tool_batch_rejected" {
					t.Errorf("unexpected rejection payload: %v", e.Value)
				}
			}
		})
	}
}
