package loop

import (
	"context"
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
		Content:    []message.ContentBlock{message.ToolCallBlock{ID: "one", Name: "bash", Input: `{}`, State: message.ToolCallPending}},
	}, {Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "next"}}}}}
	te := &mockToolExecutor{}
	l := New(WithModelCaller(mc), WithToolExecutor(te), WithMaxIters(2))
	found := false
	for ev := range l.Run(context.Background(), "run") {
		if e, ok := ev.(event.CustomEvent); ok && e.Name == "truncated_tool_batch_rejected" {
			found = true
		}
	}
	if !found || te.callCount != 0 || mc.callCount != 1 {
		t.Fatalf("found=%v tool calls=%d model calls=%d", found, te.callCount, mc.callCount)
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
