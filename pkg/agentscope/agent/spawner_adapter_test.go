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
