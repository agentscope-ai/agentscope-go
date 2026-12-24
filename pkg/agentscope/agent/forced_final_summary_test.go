package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// recordingLoopModel always requests a (nonexistent) tool unless tools are
// disabled, in which case it returns the final summary text. It records the
// ToolChoice of every call.
type recordingLoopModel struct {
	mu      sync.Mutex
	choices []string
	tools   [][]model.ToolSchema
	calls   int
}

func (m *recordingLoopModel) Chat(_ context.Context, _ []*message.Msg, opts ...model.CallOption) (*model.ChatResponse, error) {
	co := &model.CallOptions{}
	for _, o := range opts {
		o(co)
	}
	m.mu.Lock()
	m.calls++
	mode := ""
	if co.ToolChoice != nil {
		mode = co.ToolChoice.Mode
	}
	m.choices = append(m.choices, mode)
	m.tools = append(m.tools, append([]model.ToolSchema(nil), co.Tools...))
	n := m.calls
	m.mu.Unlock()

	if mode == "none" {
		return &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "final summary of work"}},
			IsLast:  true,
		}, nil
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.ToolCallBlock{
			Type: "tool_call", ID: fmt.Sprintf("tc%d", n), Name: "ghost_tool", Input: "{}",
			State: message.ToolCallPending,
		}},
		IsLast: true,
	}, nil
}

func (m *recordingLoopModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}
func (m *recordingLoopModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 10 }

// Upstream #2443: after the react budget is exhausted the agent gets ONE
// forced tools-disabled finalization call so the reply ends with a text
// summary instead of silence; the finished reason stays exceed_max_iters.
func TestForcedFinalSummaryAfterMaxIters(t *testing.T) {
	mock := &recordingLoopModel{}
	a := NewUnifiedAgent("maxit", "sys", mock,
		WithReactConfig(ReactConfig{MaxIters: 2}),
	)
	ch, err := a.ReplyStream(context.Background(), "do work")
	if err != nil {
		t.Fatal(err)
	}
	var end *event.ReplyEndEvent
	sawExceed := false
	sawSummaryText := false
	for evt := range ch {
		switch e := evt.(type) {
		case event.ReplyEndEvent:
			end = &e
		case event.ExceedMaxItersEvent:
			sawExceed = true
		case event.TextBlockDeltaEvent:
			if e.Delta == "final summary of work" {
				sawSummaryText = true
			}
		}
	}
	if !sawExceed {
		t.Error("ExceedMaxItersEvent missing")
	}
	if end == nil || end.FinishedReason != types.ReplyExceedMaxIters {
		t.Errorf("end = %+v, want exceed_max_iters", end)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.calls != 3 {
		t.Errorf("model calls = %d, want 3 (2 loop + 1 forced)", mock.calls)
	}
	last := mock.choices[len(mock.choices)-1]
	if last != "none" {
		t.Errorf("forced call ToolChoice = %q, want none", last)
	}
	if !sawSummaryText {
		t.Error("forced summary text was not streamed to consumers")
	}
}

// ctxReplacingMiddleware replaces ctx with a fresh context.Background() on
// every model call, proving forcedFinalSummary's capture suppression does not
// rely on context values surviving middleware.
type ctxReplacingMiddleware struct{ middleware.BaseMiddleware }

func (ctxReplacingMiddleware) OnModelCall(_ context.Context, in *middleware.ModelCallInput, next middleware.ModelCallHandler) (*model.ChatResponse, error) {
	return next(context.Background(), in)
}

func TestForcedFinalSummaryKeepsToolsAndPreservesForkCapture(t *testing.T) {
	mock := &recordingLoopModel{}
	tk := tool.NewToolkit(tool.NewFunctionTool("ghost_tool", "noop", json.RawMessage(`{"type":"object"}`),
		func(context.Context, map[string]any) (any, error) { return "ok", nil }))
	a := NewUnifiedAgent("maxit", "sys", mock,
		WithToolkit(tk),
		WithPermissionContext(permission.NewContext(permission.ModeBypass)),
		WithReactConfig(ReactConfig{MaxIters: 2}),
		WithForkCapture(),
		WithMiddlewares(&ctxReplacingMiddleware{}),
	)
	if _, err := a.Reply(context.Background(), "do work"); err != nil {
		t.Fatal(err)
	}

	mock.mu.Lock()
	if mock.calls != 3 {
		t.Fatalf("model calls = %d, want 3", mock.calls)
	}
	if mock.choices[2] != "none" {
		t.Errorf("forced call ToolChoice = %q, want none", mock.choices[2])
	}
	if len(mock.tools[0]) != 1 || len(mock.tools[2]) != 1 || mock.tools[2][0].Function.Name != "ghost_tool" {
		t.Errorf("forced call tools = %+v, want same tools as loop (%+v)", mock.tools[2], mock.tools[0])
	}
	mock.mu.Unlock()

	snap, err := a.ForkSnapshot()
	if err != nil {
		t.Fatalf("ForkSnapshot after forcedFinalSummary failed: %v", err)
	}
	if len(snap.Tools) != 1 || snap.Tools[0].Function.Name != "ghost_tool" {
		t.Errorf("snap.Tools = %+v, want [ghost_tool]", snap.Tools)
	}
	if snap.toolChoice != nil {
		t.Errorf("snap.toolChoice = %+v, want nil (main loop's toolChoice)", snap.toolChoice)
	}
	raw, _ := json.Marshal(snap.Messages)
	if strings.Contains(string(raw), "maximum of 2 reasoning-acting iterations") {
		t.Errorf("ForkSnapshot was poisoned with forcedFinalSummary's ephemeral system reminder: %s", raw)
	}
	if !strings.Contains(string(raw), "final summary of work") {
		t.Errorf("ForkSnapshot missing forced finalization assistant text: %s", raw)
	}
}
