package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func bgRespText(t *testing.T, resp *tool.ToolResponse) string {
	t.Helper()
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("tool response state = %v, content = %+v", resp.State, resp.Content)
	}
	if len(resp.Content) == 0 {
		t.Fatal("empty content")
	}
	block, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("content[0] = %T", resp.Content[0])
	}
	return block.Text
}

func bgSpawn(t *testing.T, btool tool.Tool, ctx context.Context, prompt string) string {
	t.Helper()
	resp, err := btool.Execute(ctx, map[string]any{"action": "spawn", "prompt": prompt, "name": "bg"})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(bgRespText(t, resp)), &out); err != nil {
		t.Fatal(err)
	}
	id, _ := out["agent_id"].(string)
	if id == "" {
		t.Fatalf("no agent_id in %v", out)
	}
	return id
}

func TestBackgroundAgentToolIntegration(t *testing.T) {
	am := NewAgentManager(nil, nil)
	mock := &recordingModel{}
	btool := NewBackgroundAgentTool(am, mock)
	ctx := context.Background()

	id := bgSpawn(t, btool, ctx, "task1")
	defer am.Stop(id)
	steerWaitFor(t, func() bool { return mock.saw("task1") })

	resp, err := btool.Execute(ctx, map[string]any{"action": "status", "agent_id": id})
	if err != nil || !strings.Contains(bgRespText(t, resp), "running") {
		t.Fatalf("status = %q %v", bgRespText(t, resp), err)
	}
	if _, err := btool.Execute(ctx, map[string]any{"action": "steer", "agent_id": id, "input": "task2"}); err != nil {
		t.Fatal(err)
	}
	steerWaitFor(t, func() bool { return mock.saw("task2") })

	resp, err = btool.Execute(ctx, map[string]any{"action": "list"})
	if err != nil || !strings.Contains(bgRespText(t, resp), id) {
		t.Fatalf("list = %q %v", bgRespText(t, resp), err)
	}
	if _, err := btool.Execute(ctx, map[string]any{"action": "interrupt", "agent_id": id}); err != nil {
		t.Fatal(err)
	}
	if err := am.Stop(id); err != nil {
		t.Fatal(err)
	}
	resp, err = btool.Execute(ctx, map[string]any{"action": "status", "agent_id": id})
	if err != nil || !strings.Contains(bgRespText(t, resp), "stopped") {
		t.Fatalf("final status = %q %v", bgRespText(t, resp), err)
	}
}

func TestBackgroundAgentToolDetachedContext(t *testing.T) {
	am := NewAgentManager(nil, nil)
	mock := &recordingModel{}
	btool := NewBackgroundAgentTool(am, mock)
	ctx, cancel := context.WithCancel(context.Background())
	id := bgSpawn(t, btool, ctx, "task1")
	defer am.Stop(id)
	cancel() // The spawning reply context ends; the background agent must survive.

	steerWaitFor(t, func() bool { return mock.saw("task1") })
	ma, ok := am.Get(id)
	if !ok {
		t.Fatal("agent not tracked")
	}
	if ma.Info().Status != AgentStatusRunning {
		t.Fatalf("status = %v, want running after spawning ctx cancel", ma.Info().Status)
	}
	if err := am.Steer(id, "task2"); err != nil {
		t.Fatalf("steer after ctx cancel: %v", err)
	}
	steerWaitFor(t, func() bool { return mock.saw("task2") })
}

func TestBackgroundAgentToolStatusUnknown(t *testing.T) {
	am := NewAgentManager(nil, nil)
	btool := NewBackgroundAgentTool(am, &recordingModel{})
	resp, err := btool.Execute(context.Background(), map[string]any{"action": "status", "agent_id": "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("state = %v, want error for unknown agent", resp.State)
	}
}
