package arena

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// guardedTool counts executions so a test can prove whether a permission
// decision actually gated the tool.
type guardedTool struct {
	tool.BaseTool
	executions atomic.Int64
}

func (g *guardedTool) Execute(context.Context, map[string]any) (*tool.ToolResponse, error) {
	g.executions.Add(1)
	return tool.NewTextResponse("tool-ran"), nil
}

// scriptedArenaModel replays canned responses in order: a tool call first,
// then a final answer.
type scriptedArenaModel struct {
	responses []model.ChatResponse
	calls     atomic.Int64
}

func (m *scriptedArenaModel) Chat(context.Context, []*message.Msg, ...model.CallOption) (*model.ChatResponse, error) {
	i := int(m.calls.Add(1)) - 1
	if i >= len(m.responses) {
		i = len(m.responses) - 1
	}
	r := m.responses[i]
	return &r, nil
}

func (m *scriptedArenaModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *scriptedArenaModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }

func toolCallThenAnswer(toolName string) []model.ChatResponse {
	return []model.ChatResponse{
		{
			Content: []message.ContentBlock{message.ToolCallBlock{
				Type: "tool_call", ID: "call-1", Name: toolName, Input: `{}`, State: message.ToolCallPending,
			}},
			IsLast: true,
		},
		{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "final-answer"}},
			IsLast:  true,
		},
	}
}

func newGuardedTool() *guardedTool {
	return &guardedTool{BaseTool: tool.BaseTool{
		ToolName:        "guarded",
		ToolSchema:      json.RawMessage(`{"type":"object"}`),
		ConcurrencySafe: true,
	}}
}

// TestArenaCandidatePermissionOptions is the B6 regression: a Candidate can
// carry agent options, and a permission context passed through them actually
// gates the candidate's tools (a denied tool never executes).
func TestArenaCandidatePermissionOptions(t *testing.T) {
	pctx := permission.NewContext(permission.ModeDefault)
	pctx.DenyRules["guarded"] = []permission.Rule{
		{ToolName: "guarded", Behavior: permission.BehaviorDeny, Source: "arena-test"},
	}
	tl := newGuardedTool()
	m := &scriptedArenaModel{responses: toolCallThenAnswer("guarded")}
	candidates := []Candidate{{
		Name:    "guarded-c",
		Model:   m,
		Tools:   []tool.Tool{tl},
		Options: []agent.AgentOption{agent.WithPermissionContext(pctx)},
	}}
	res, err := New().Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Winner != "guarded-c" {
		t.Fatalf("winner = %q, want guarded-c", res.Winner)
	}
	if n := tl.executions.Load(); n != 0 {
		t.Fatalf("denied tool executed %d times, want 0", n)
	}
	if m.calls.Load() != 2 {
		t.Fatalf("model calls = %d, want 2 (tool call round + final answer)", m.calls.Load())
	}
	if res.Solutions[0].Output != "final-answer" {
		t.Fatalf("output = %q, want final-answer", res.Solutions[0].Output)
	}
}

// TestArenaCandidateWithoutOptionsRunsTools is the control: without candidate
// options there is no permission engine, so the same tool executes.
func TestArenaCandidateWithoutOptionsRunsTools(t *testing.T) {
	tl := newGuardedTool()
	m := &scriptedArenaModel{responses: toolCallThenAnswer("guarded")}
	candidates := []Candidate{{Name: "open-c", Model: m, Tools: []tool.Tool{tl}}}
	res, err := New().Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := tl.executions.Load(); n != 1 {
		t.Fatalf("tool executions = %d, want 1", n)
	}
	if res.Solutions[0].Output != "final-answer" {
		t.Fatalf("output = %q, want final-answer", res.Solutions[0].Output)
	}
}

// TestArenaCandidateOptionsComposeWithTools checks caller options are applied
// alongside the arena-derived toolkit and react config, not instead of them.
func TestArenaCandidateOptionsComposeWithTools(t *testing.T) {
	pctx := permission.NewContext(permission.ModeBypass)
	tl := newGuardedTool()
	m := &scriptedArenaModel{responses: toolCallThenAnswer("guarded")}
	candidates := []Candidate{{
		Name:     "bypass-c",
		Model:    m,
		Tools:    []tool.Tool{tl},
		MaxIters: 4,
		Options:  []agent.AgentOption{agent.WithPermissionContext(pctx)},
	}}
	res, err := New().Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := tl.executions.Load(); n != 1 {
		t.Fatalf("bypass-mode tool executions = %d, want 1", n)
	}
	if res.Solutions[0].Output != "final-answer" {
		t.Fatalf("output = %q, want final-answer", res.Solutions[0].Output)
	}
}
