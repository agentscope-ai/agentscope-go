package truncated

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestWithoutTools(t *testing.T) {
	call := message.ToolCallBlock{ID: "call", Name: "write", State: message.ToolCallPending}
	text := message.TextBlock{Text: "partial"}
	for _, reason := range []string{model.StopReasonLength, model.StopReasonToolCalls} {
		t.Run(string(reason), func(t *testing.T) {
			original := &model.ChatResponse{StopReason: reason, Content: []message.ContentBlock{text, call}}
			got, rejected := WithoutTools(original)
			if rejected != (reason == model.StopReasonLength) {
				t.Fatal("unexpected rejection", rejected)
			}
			if len(original.Content) != 2 {
				t.Fatal("original response modified")
			}
			if rejected && (len(got.Content) != 1 || got.GetTextContent() != "partial") {
				t.Fatalf("lost partial text: %#v", got.Content)
			}
			if !rejected && got != original {
				t.Fatal("complete response should pass through")
			}
		})
	}
	textOnly := &model.ChatResponse{StopReason: model.StopReasonLength, Content: []message.ContentBlock{text}}
	if got, rejected := WithoutTools(textOnly); got != textOnly || rejected {
		t.Fatal("text-only continuation changed")
	}
}
