package agent

import (
	"context"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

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
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "reviewed"}}, IsLast: true},
	}})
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
}

func TestAgentSpawnerUnknownDefinition(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	s := AgentSpawner{Parent: parent}
	if _, err := s.Spawn(context.Background(), &tool.SpawnConfig{Agent: "nope"}, "task"); err == nil {
		t.Fatal("unknown definition must error")
	}
}

func TestAgentSpawnerDefinitionOverride(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{responses: []model.ChatResponse{
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	}})
	s := AgentSpawner{Parent: parent, Definitions: map[string]AgentDefinition{
		"reviewer": {Name: "reviewer", SystemPrompt: "default", MaxIters: 1},
	}}
	res, err := s.Spawn(context.Background(), &tool.SpawnConfig{Agent: "reviewer", SystemPrompt: "explicit", MaxIters: 9}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "done" {
		t.Fatalf("output = %q", res.Output)
	}
}
