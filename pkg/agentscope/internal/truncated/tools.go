// Package truncated rejects incomplete model tool-call batches before they reach history.
package truncated

import (
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// WithoutTools returns a copy with the entire tool batch removed when the
// provider reports a length stop. The original response is not modified.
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
