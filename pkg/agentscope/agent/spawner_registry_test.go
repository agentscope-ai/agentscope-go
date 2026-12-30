package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// TestAgentSpawnerToolsUnknownNameListsAvailable checks the unknown-tool
// error lists the registry's available names so the model can correct the
// name without host intervention.
func TestAgentSpawnerToolsUnknownNameListsAvailable(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{
		Parent: parent,
		Tools: map[string]tool.Tool{
			"write": overrideEchoTool(new(bool)),
			"bash":  overrideEchoTool(new(bool)),
			"read":  overrideEchoTool(new(bool)),
		},
	}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"Read"}}, "task")
	if err == nil {
		t.Fatal("an unknown tool name must error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `unknown tool "Read"`) {
		t.Fatalf("error should name the unknown tool: %v", err)
	}
	if !strings.Contains(msg, "bash, read, write") {
		t.Fatalf("error must list the available names sorted: %v", err)
	}
}

// TestAgentSpawnerToolsUnknownNameEmptyRegistry checks an empty registry says
// so instead of listing nothing.
func TestAgentSpawnerToolsUnknownNameEmptyRegistry(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	spawner := AgentSpawner{Parent: parent, Tools: map[string]tool.Tool{}}
	_, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{Tools: []string{"echo"}}, "task")
	if err == nil || !strings.Contains(err.Error(), "no tools are registered") {
		t.Fatalf("err = %v, want the empty-registry note", err)
	}
}
