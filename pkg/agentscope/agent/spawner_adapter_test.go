package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// presetProbeModel records the system prompt of every call so preset tests
// can assert the definition's prompt actually reached the model. It answers
// with text when no tools are offered, keeps calling echo while tools are
// offered, and returns the forced-finalization summary when the loop disables
// tool choice after exhausting its budget.
type presetProbeModel struct {
	mu      sync.Mutex
	systems []string
	calls   int
}

func (m *presetProbeModel) Chat(_ context.Context, msgs []*message.Msg, opts ...model.CallOption) (*model.ChatResponse, error) {
	co := &model.CallOptions{}
	for _, opt := range opts {
		opt(co)
	}
	system := ""
	for _, msg := range msgs {
		if msg.Role == message.RoleSystem {
			system = msgText(msg)
			break
		}
	}
	m.mu.Lock()
	m.systems = append(m.systems, system)
	m.calls++
	n := m.calls
	m.mu.Unlock()

	switch {
	case co.ToolChoice != nil && co.ToolChoice.Mode == "none":
		return &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "final summary of work"}},
			IsLast:  true,
		}, nil
	case len(co.Tools) > 0:
		return &model.ChatResponse{
			Content: []message.ContentBlock{message.ToolCallBlock{
				Type: "tool_call", ID: fmt.Sprintf("tc%d", n), Name: "echo", Input: `{"text":"x"}`,
				State: message.ToolCallPending,
			}},
			IsLast: true,
		}, nil
	default:
		return &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "reviewed"}},
			IsLast:  true,
		}, nil
	}
}

func (m *presetProbeModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *presetProbeModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

func (m *presetProbeModel) snapshot() ([]string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.systems...), m.calls
}

func TestAgentSpawnerNilParent(t *testing.T) {
	s := AgentSpawner{}
	if _, err := s.Spawn(context.Background(), &tool.SpawnConfig{}, "task"); err == nil {
		t.Fatal("nil parent must error")
	}
}

func TestAgentSpawnerNilConfig(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}}, IsLast: true},
	}})
	s := AgentSpawner{Parent: parent}
	res, err := s.Spawn(context.Background(), nil, "do it")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "ok" {
		t.Fatalf("output = %q, want ok", res.Output)
	}
}

func TestAgentSpawnerSpawn(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "subagent done"}}, IsLast: true},
	}})
	s := AgentSpawner{Parent: parent}
	res, err := s.Spawn(context.Background(), &tool.SpawnConfig{MaxIters: 3, SystemPrompt: "be terse"}, "do it")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "subagent done" {
		t.Fatalf("output = %q, want subagent done", res.Output)
	}
}

func TestAgentSpawnerEmptyTask(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	s := AgentSpawner{Parent: parent}
	if _, err := s.Spawn(context.Background(), &tool.SpawnConfig{}, ""); err == nil {
		t.Fatal("empty task must error")
	}
}

func TestAgentSpawnerDefinitionByName(t *testing.T) {
	probe := &presetProbeModel{}
	parent := NewUnifiedAgent("parent", "helpful", probe)
	s := AgentSpawner{Parent: parent, Definitions: map[string]AgentDefinition{
		"reviewer": {Name: "reviewer", SystemPrompt: "be terse", MaxIters: 4},
	}}
	res, err := s.Spawn(context.Background(), &tool.SpawnConfig{Agent: "reviewer"}, "review this")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "reviewed" {
		t.Fatalf("output = %q", res.Output)
	}
	systems, calls := probe.snapshot()
	if calls != 1 {
		t.Fatalf("model calls = %d, want 1", calls)
	}
	if systems[0] != "be terse" {
		t.Fatalf("system prompt reached the model = %q, want the definition's \"be terse\"", systems[0])
	}
}

// TestAgentSpawnerDefinitionBudgetEnforced checks the definition's MaxIters
// actually bounds the child's loop: a model that keeps calling a tool gets
// exactly MaxIters reasoning-acting iterations plus the forced finalization
// call, and the spawn reports the exhausted budget.
func TestAgentSpawnerDefinitionBudgetEnforced(t *testing.T) {
	probe := &presetProbeModel{}
	parent := NewUnifiedAgent("parent", "helpful", probe)
	s := AgentSpawner{
		Parent: parent,
		Definitions: map[string]AgentDefinition{
			"reviewer": {Name: "reviewer", SystemPrompt: "be terse", MaxIters: 2},
		},
		Tools: map[string]tool.Tool{"echo": forkEchoTool()},
	}
	res, err := s.Spawn(context.Background(), &tool.SpawnConfig{Agent: "reviewer", Tools: []string{"echo"}}, "review this")
	if err != nil {
		t.Fatal(err)
	}
	systems, calls := probe.snapshot()
	if calls != 3 {
		t.Fatalf("model calls = %d, want 2 budgeted iterations + 1 forced finalization", calls)
	}
	for i, system := range systems {
		if system != "be terse" {
			t.Fatalf("call %d system prompt = %q, want the definition's prompt", i, system)
		}
	}
	if res.Output != "final summary of work" {
		t.Fatalf("output = %q, want the forced max-iteration summary", res.Output)
	}
	if res.FinishedReason != types.ReplyExceedMaxIters {
		t.Fatalf("finished reason = %q, want exceed_max_iters", res.FinishedReason)
	}
}

func TestAgentSpawnerUnknownDefinition(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	s := AgentSpawner{Parent: parent}
	if _, err := s.Spawn(context.Background(), &tool.SpawnConfig{Agent: "nope"}, "task"); err == nil {
		t.Fatal("unknown definition must error")
	}
}

func TestAgentSpawnerDefinitionOverride(t *testing.T) {
	probe := &presetProbeModel{}
	parent := NewUnifiedAgent("parent", "helpful", probe)
	s := AgentSpawner{Parent: parent, Definitions: map[string]AgentDefinition{
		"reviewer": {Name: "reviewer", SystemPrompt: "default", MaxIters: 7},
	}, Tools: map[string]tool.Tool{"echo": forkEchoTool()}}
	res, err := s.Spawn(context.Background(), &tool.SpawnConfig{
		Agent: "reviewer", SystemPrompt: "explicit", MaxIters: 2, Tools: []string{"echo"},
	}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "final summary of work" {
		t.Fatalf("output = %q", res.Output)
	}
	systems, calls := probe.snapshot()
	if calls != 3 {
		t.Fatalf("model calls = %d, want the explicit budget (2 iterations + finalization), not the definition's 7", calls)
	}
	if systems[0] != "explicit" {
		t.Fatalf("system prompt reached the model = %q, want the explicit override", systems[0])
	}
}
