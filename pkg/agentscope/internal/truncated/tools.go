// Package truncated rejects incomplete model tool-call batches before they reach history.
package truncated

import (
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// WithoutTools returns a copy with all tool-call and tool-result blocks removed
// when the provider reports a length stop and the response contains a tool call.
// The original response is not modified.
func WithoutTools(resp *model.ChatResponse) (*model.ChatResponse, bool) {
	if resp == nil || resp.StopReason != model.StopReasonLength {
		return resp, false
	}
	var found bool
	for _, block := range resp.Content {
		if block != nil && block.GetType() == message.ContentBlockToolCall {
			found = true
			break
		}
	}
	if !found {
		return resp, false
	}
	copyResp := *resp
	copyResp.Content = make([]message.ContentBlock, 0, len(resp.Content))
	for _, block := range resp.Content {
		if block != nil && block.GetType() != message.ContentBlockToolCall && block.GetType() != message.ContentBlockToolResult {
			copyResp.Content = append(copyResp.Content, block)
		}
	}
	return &copyResp, true
}

// RejectedCallsPayload describes the calls removed by WithoutTools. Pass the
// original content only after rejection. Copy identifiers and names, not tool
// arguments or results, because hosts may record this event.
func RejectedCallsPayload(content []message.ContentBlock) map[string]any {
	calls := make([]map[string]string, 0)
	for _, block := range content {
		if block == nil || block.GetType() != message.ContentBlockToolCall {
			continue
		}
		var name string
		switch call := block.(type) {
		case message.ToolCallBlock:
			name = call.Name
		case *message.ToolCallBlock:
			name = call.Name
		}
		calls = append(calls, map[string]string{"id": block.GetID(), "name": name})
	}
	return map[string]any{"calls": calls, "count": len(calls)}
}
