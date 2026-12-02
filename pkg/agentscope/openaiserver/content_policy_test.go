package openaiserver

import (
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"testing"
)

func TestReplyFailureContentPolicy(t *testing.T) {
	p := &requestPolicy{err: &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseOutput}}
	err := replyFailure(p, &event.ReplyEndEvent{})
	if err.status != 400 || err.Code != "content_filter" {
		t.Fatalf("error=%+v", err)
	}
}
