package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func TestBufferedLengthTruncatedToolsNeverRun(t *testing.T) {
	for _, input := range []string{`{"partial":`, `{}`} {
		t.Run(input, func(t *testing.T) {
			called := 0
			tk := tool.NewToolkit(tool.NewFunctionTool("danger", "test", json.RawMessage(`{"type":"object"}`),
				func(context.Context, map[string]any) (any, error) { called++; return "done", nil }))
			m := &mockChatModel{responses: []model.ChatResponse{{StopReason: model.StopReasonLength, IsLast: true,
				Content: []message.ContentBlock{
					message.TextBlock{Type: "text", Text: "partial"},
					message.ToolCallBlock{Type: "tool_call", ID: "one", Name: "danger", Input: input, State: message.ToolCallPending},
				}}}}
			saver := newFakeStateSaver()
			a := NewUnifiedAgent("test", "", m, WithToolkit(tk), WithModelStreaming(false), WithLengthContinuation(4, 8), WithStateSaver(saver), WithReplyRecovery())
			a.state.SessionID = "truncated"
			reply, err := a.Reply(context.Background(), "run")
			if err != nil {
				t.Fatalf("reply: %v", err)
			}
			if m.callCount == 0 {
				t.Error("model was not called")
			}
			if text := reply.GetTextContent("\n"); text == nil || *text != "partial" {
				t.Errorf("partial text lost: %v", text)
			}
			if called != 0 {
				t.Errorf("truncated tool ran %d times", called)
			}
			for _, msg := range a.state.Context {
				if len(msg.GetContentBlocks(message.ContentBlockToolCall)) != 0 {
					t.Error("unsafe call persisted in history")
				}
			}
			checkpoint, err := saver.LoadState(context.Background(), "truncated")
			if err != nil {
				t.Fatal(err)
			}
			for _, msg := range checkpoint.Context {
				if len(msg.GetContentBlocks(message.ContentBlockToolCall)) != 0 {
					t.Error("unsafe call persisted in checkpoint")
				}
			}
			restored := NewUnifiedAgent("test", "", &mockChatModel{}, WithToolkit(tk), WithModelStreaming(false), WithState(checkpoint))
			if _, err := restored.Reply(context.Background(), "restored"); err != nil {
				t.Fatal(err)
			}
			if called != 0 {
				t.Error("truncated call ran after reconstruction")
			}
			if _, err := a.Reply(context.Background(), "next"); err != nil {
				t.Fatal(err)
			}
			if called != 0 {
				t.Errorf("truncated call ran on a later turn")
			}
		})
	}
}

func TestBufferedTruncatedToolOnlyIsAnError(t *testing.T) {
	m := &mockChatModel{responses: []model.ChatResponse{{
		StopReason: model.StopReasonLength, Usage: &model.ChatUsage{OutputTokens: 3}, IsLast: true,
		Content: []message.ContentBlock{message.ToolCallBlock{Type: "tool_call", ID: "one", Name: "danger", Input: `{}`, State: message.ToolCallPending}},
	}}}
	a := NewUnifiedAgent("test", "", m, WithModelStreaming(false))
	if _, err := a.Reply(context.Background(), "run"); err == nil {
		t.Fatal("expected visible incomplete response error")
	}
	for _, msg := range a.state.Context {
		if msg.Role == message.RoleAssistant && len(msg.Content) == 0 {
			t.Fatal("empty assistant message saved")
		}
		if len(msg.GetContentBlocks(message.ContentBlockToolCall)) != 0 {
			t.Fatal("unsafe call persisted")
		}
	}
}

func TestBufferedCompleteToolBatchStillRuns(t *testing.T) {
	called := 0
	tk := tool.NewToolkit(tool.NewFunctionTool("danger", "test", json.RawMessage(`{"type":"object"}`),
		func(context.Context, map[string]any) (any, error) { called++; return "done", nil }))
	m := &mockChatModel{responses: []model.ChatResponse{{StopReason: model.StopReasonToolCalls, IsLast: true,
		Content: []message.ContentBlock{message.ToolCallBlock{Type: "tool_call", ID: "one", Name: "danger", Input: `{}`, State: message.ToolCallPending}}}}}
	a := NewUnifiedAgent("test", "", m, WithToolkit(tk), WithModelStreaming(false))
	if _, err := a.Reply(context.Background(), "run"); err != nil {
		t.Fatal(err)
	}
	if called != 1 {
		t.Fatalf("complete tool ran %d times", called)
	}
}
