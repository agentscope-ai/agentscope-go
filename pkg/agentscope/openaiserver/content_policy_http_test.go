package openaiserver_test

import (
	"context"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/openaiserver"
	"strings"
	"testing"
)

func TestContentPolicyHTTPResponse(t *testing.T) {
	p := &model.ContentPolicyError{AgentError: model.ErrModelContentPolicy, Phase: model.PolicyPhaseOutput, RequiresReview: true}
	m := fixtureModel{chat: func(context.Context, []*message.Msg, model.CallOptions) (*model.ChatResponse, error) {
		return &model.ChatResponse{Error: p, Usage: &model.ChatUsage{InputTokens: 4}}, nil
	}}
	for _, buffered := range []bool{false, true} {
		factory := func(r *openaiserver.RequestInfo) (*agent.UnifiedAgent, error) {
			return r.NewAgent("a", openaiserver.AgentConfig{BufferedModel: buffered}), nil
		}
		response := request(handler(t, m, factory), basic)
		if response.Code != 400 || !strings.Contains(response.Body.String(), `"code":"content_filter"`) {
			t.Fatalf("buffered=%v status=%d body=%s", buffered, response.Code, response.Body.String())
		}
	}
}
