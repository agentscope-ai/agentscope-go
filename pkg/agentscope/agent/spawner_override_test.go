package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func overrideTextResponse(text string) model.ChatResponse {
	return model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: text}},
		IsLast:  true,
	}
}

func overrideToolCallResponse(id, name, input string) model.ChatResponse {
	return model.ChatResponse{
		Content: []message.ContentBlock{message.ToolCallBlock{
			Type:  "tool_call",
			ID:    id,
			Name:  name,
			Input: input,
			State: message.ToolCallPending,
		}},
		IsLast: true,
	}
}

func overrideEchoTool(called *bool) tool.Tool {
	schema := []byte(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)
	return tool.NewFunctionTool("echo", "Echo the input text", schema,
		func(_ context.Context, input map[string]any) (any, error) {
			*called = true
			text, _ := input["text"].(string)
			return text, nil
		})
}

func TestAgentSpawnerModelOverride(t *testing.T) {
	parentModel := &mockChatModel{responses: []model.ChatResponse{overrideTextResponse("parent answer")}}
	parent := NewUnifiedAgent("parent", "helpful", parentModel)
	overrideModel := &mockChatModel{responses: []model.ChatResponse{overrideTextResponse("override answer")}}

	var resolvedName string
	spawner := AgentSpawner{
		Parent: parent,
		ModelResolver: func(name string) (model.ChatModel, error) {
			resolvedName = name
			return overrideModel, nil
		},
	}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Model: "fast"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "override answer" {
		t.Fatalf("output = %q, want the override model's answer", res.Output)
	}
	if resolvedName != "fast" {
		t.Fatalf("resolver received %q, want fast", resolvedName)
	}
	if overrideModel.callCount != 1 {
		t.Fatalf("override model calls = %d, want 1", overrideModel.callCount)
	}
	if parentModel.callCount != 0 {
		t.Fatalf("parent model calls = %d, want 0 (model must be overridden)", parentModel.callCount)
	}
}

func TestAgentSpawnerModelInheritedWhenUnset(t *testing.T) {
	parentModel := &mockChatModel{responses: []model.ChatResponse{overrideTextResponse("parent answer")}}
	parent := NewUnifiedAgent("parent", "helpful", parentModel)

	resolverCalled := false
	spawner := AgentSpawner{
		Parent: parent,
		ModelResolver: func(string) (model.ChatModel, error) {
			resolverCalled = true
			return nil, errors.New("must not be called")
		},
	}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "parent answer" {
		t.Fatalf("output = %q, want the inherited parent answer", res.Output)
	}
	if resolverCalled {
		t.Fatal("resolver must not be called without a model name")
	}
}

func TestAgentSpawnerModelResolverMissing(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{Parent: parent}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Model: "fast"}, "task")
	if err == nil {
		t.Fatal("a model name without a resolver must error")
	}
	if !strings.Contains(err.Error(), "ModelResolver") {
		t.Fatalf("error should name the missing resolver: %v", err)
	}
}

func TestAgentSpawnerModelResolverError(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	sentinel := errors.New("unknown model")
	spawner := AgentSpawner{
		Parent: parent,
		ModelResolver: func(string) (model.ChatModel, error) {
			return nil, sentinel
		},
	}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Model: "nope"}, "task")
	if err == nil {
		t.Fatal("resolver error must surface")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("resolver error must be wrapped, got %v", err)
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should name the model: %v", err)
	}
}

func TestAgentSpawnerModelResolverNilModel(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{
		Parent: parent,
		ModelResolver: func(string) (model.ChatModel, error) {
			return nil, nil
		},
	}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Model: "fast"}, "task")
	if err == nil {
		t.Fatal("a nil model without an error must not silently fall back to the parent")
	}
}

func TestAgentSpawnerToolsOverride(t *testing.T) {
	echoCalled := false
	parentModel := &mockChatModel{responses: []model.ChatResponse{
		overrideToolCallResponse("call_1", "echo", `{"text":"hi"}`),
		overrideTextResponse("tool done"),
	}}
	parent := NewUnifiedAgent("parent", "helpful", parentModel)
	spawner := AgentSpawner{
		Parent: parent,
		Tools:  map[string]tool.Tool{"echo": overrideEchoTool(&echoCalled)},
	}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"echo"}}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if !echoCalled {
		t.Fatal("the resolved tool must be callable in the subagent")
	}
	if res.Output != "tool done" {
		t.Fatalf("output = %q, want tool done", res.Output)
	}
}

func TestAgentSpawnerToolsUnknownName(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{
		Parent: parent,
		Tools:  map[string]tool.Tool{"echo": overrideEchoTool(new(bool))},
	}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"nope"}}, "task")
	if err == nil {
		t.Fatal("an unknown tool name must error")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should name the unknown tool: %v", err)
	}
}

func TestAgentSpawnerToolsRegistryMissing(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{Parent: parent}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"echo"}}, "task")
	if err == nil {
		t.Fatal("tool names without a registry must error")
	}
	if !strings.Contains(err.Error(), "registry") {
		t.Fatalf("error should name the missing registry: %v", err)
	}
}

func TestAgentSpawnerToolsNilEntry(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{
		Parent: parent,
		Tools:  map[string]tool.Tool{"echo": nil},
	}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"echo"}}, "task")
	if err == nil {
		t.Fatal("a nil registry entry must error")
	}
}

func TestAgentSpawnerToolsDeduplicates(t *testing.T) {
	echoCalled := false
	echoTool := overrideEchoTool(&echoCalled)
	parentModel := &mockChatModel{responses: []model.ChatResponse{
		overrideToolCallResponse("call_1", "echo", `{"text":"hi"}`),
		overrideTextResponse("done"),
	}}
	parent := NewUnifiedAgent("parent", "helpful", parentModel)
	spawner := AgentSpawner{
		Parent: parent,
		Tools: map[string]tool.Tool{
			"echo":  echoTool,
			"alias": echoTool,
		},
	}
	res, err := spawner.Spawn(context.Background(),
		&tool.SpawnConfig{Tools: []string{"echo", "echo", "alias"}}, "task")
	if err != nil {
		t.Fatalf("duplicate names must not panic the toolkit: %v", err)
	}
	if !echoCalled || res.Output != "done" {
		t.Fatalf("unexpected result: called=%v output=%q", echoCalled, res.Output)
	}
}

func TestAgentSpawnerToolsReplaceToolkit(t *testing.T) {
	echoCalled := false
	unrequestedCalled := false
	parentToolCalled := false

	parentToolSchema := []byte(`{"type":"object","properties":{}}`)
	parentTool := tool.NewFunctionTool("parentOnly", "Parent-only tool", parentToolSchema,
		func(_ context.Context, _ map[string]any) (any, error) {
			parentToolCalled = true
			return "parent", nil
		})
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		overrideToolCallResponse("call_1", "echo", `{"text":"hi"}`),
		overrideToolCallResponse("call_2", "unrequested", `{}`),
		overrideToolCallResponse("call_3", "parentOnly", `{}`),
		overrideTextResponse("done"),
	}}, WithToolkit(tool.NewToolkit(parentTool)))

	spawner := AgentSpawner{
		Parent: parent,
		Tools: map[string]tool.Tool{
			"echo":        overrideEchoTool(&echoCalled),
			"unrequested": overrideEchoTool(&unrequestedCalled),
		},
	}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"echo"}}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if !echoCalled {
		t.Fatal("the requested tool must run")
	}
	if unrequestedCalled {
		t.Fatal("a registered but unrequested tool must not be in the subagent toolkit")
	}
	if parentToolCalled {
		t.Fatal("the parent toolkit must not leak into the subagent")
	}
	if res.Output != "done" {
		t.Fatalf("output = %q, want done", res.Output)
	}
}

func TestAgentSpawnerModelAndToolsOverrides(t *testing.T) {
	echoCalled := false
	overrideModel := &mockChatModel{responses: []model.ChatResponse{
		overrideToolCallResponse("call_1", "echo", `{"text":"hi"}`),
		overrideTextResponse("both applied"),
	}}
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		overrideTextResponse("parent answer"),
	}})
	spawner := AgentSpawner{
		Parent:        parent,
		ModelResolver: func(string) (model.ChatModel, error) { return overrideModel, nil },
		Tools:         map[string]tool.Tool{"echo": overrideEchoTool(&echoCalled)},
	}
	res, err := spawner.Spawn(context.Background(),
		&tool.SpawnConfig{Model: "fast", Tools: []string{"echo"}}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if !echoCalled {
		t.Fatal("tools override must apply alongside the model override")
	}
	if res.Output != "both applied" {
		t.Fatalf("output = %q, want both applied", res.Output)
	}
}

func TestAgentSpawnerDefinitionWithModelOverride(t *testing.T) {
	overrideModel := &mockChatModel{responses: []model.ChatResponse{overrideTextResponse("reviewed")}}
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		overrideTextResponse("parent answer"),
	}})
	spawner := AgentSpawner{
		Parent:        parent,
		Definitions:   map[string]AgentDefinition{"reviewer": {Name: "reviewer", SystemPrompt: "be terse", MaxIters: 4}},
		ModelResolver: func(string) (model.ChatModel, error) { return overrideModel, nil },
	}
	res, err := spawner.Spawn(context.Background(),
		&tool.SpawnConfig{Agent: "reviewer", Model: "fast"}, "review this")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "reviewed" {
		t.Fatalf("output = %q, want the override model's answer", res.Output)
	}
}

func TestAgentSpawnerEmptyToolsNoRegistry(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		overrideTextResponse("ok"),
	}})
	spawner := AgentSpawner{Parent: parent}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{}}, "task")
	if err != nil {
		t.Fatalf("an empty tool set must not require a registry: %v", err)
	}
	if res.Output != "ok" {
		t.Fatalf("output = %q, want ok", res.Output)
	}
}

// TestSpawnInheritsParentThinking checks the child receives the parent's
// thinking settings on its model calls, not the provider default.
func TestSpawnInheritsParentThinking(t *testing.T) {
	childModel := &thinkingCaptureModel{}
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{}, WithModelConfig(ModelConfig{
		Thinking: &ThinkingConfig{Enable: thinkingBool(true), Budget: 2048, ReasoningEffort: "high"},
	}))
	res, err := parent.Spawn(context.Background(), &SpawnConfig{Model: childModel}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "ok" {
		t.Fatalf("output = %q", res.Output)
	}
	if childModel.got.ThinkingEnable == nil || !*childModel.got.ThinkingEnable {
		t.Fatalf("child ThinkingEnable = %v, want the parent's true", childModel.got.ThinkingEnable)
	}
	if childModel.got.ThinkingBudget == nil || *childModel.got.ThinkingBudget != 2048 {
		t.Fatalf("child ThinkingBudget = %v, want 2048", childModel.got.ThinkingBudget)
	}
	if childModel.got.ReasoningEffort == nil || *childModel.got.ReasoningEffort != "high" {
		t.Fatalf("child ReasoningEffort = %v, want high", childModel.got.ReasoningEffort)
	}
}
