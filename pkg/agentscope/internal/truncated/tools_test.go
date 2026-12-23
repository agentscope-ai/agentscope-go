package truncated

import (
	"reflect"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestWithoutTools(t *testing.T) {
	call := message.ToolCallBlock{ID: "call", Name: "write", State: message.ToolCallPending}
	result := message.ToolResultBlock{ID: "call", Name: "write", Output: "fixture"}
	text := message.TextBlock{Text: "partial"}
	for _, reason := range []string{model.StopReasonLength, model.StopReasonToolCalls} {
		t.Run(string(reason), func(t *testing.T) {
			original := &model.ChatResponse{StopReason: reason, Content: []message.ContentBlock{text, call, result}}
			got, rejected := WithoutTools(original)
			if rejected != (reason == model.StopReasonLength) {
				t.Fatal("unexpected rejection", rejected)
			}
			if !reflect.DeepEqual(original.Content, []message.ContentBlock{text, call, result}) {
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

type customToolCall string

func (customToolCall) GetType() message.ContentBlockType { return message.ContentBlockToolCall }
func (c customToolCall) GetID() string                   { return string(c) }

func TestRejectedCallsPayload(t *testing.T) {
	const id = "duplicate-id"
	content := []message.ContentBlock{
		message.TextBlock{Text: "partial"},
		message.ToolCallBlock{ID: id, Name: "first", Input: "fixture"},
		message.ToolResultBlock{ID: id, Name: "first", Output: "fixture"},
		nil,
		&message.ToolCallBlock{ID: id, Name: "second"},
		customToolCall("custom"),
	}
	got := RejectedCallsPayload(content)
	want := map[string]any{
		"count": 3,
		"calls": []map[string]string{
			{"id": id, "name": "first"},
			{"id": id, "name": "second"},
			{"id": "custom", "name": ""},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %#v, want %#v", got, want)
	}
}
