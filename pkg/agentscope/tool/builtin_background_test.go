package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type fakeBackgroundManager struct {
	spawnID         string
	spawnErr        error
	steerErr        error
	interruptResult bool
	interruptErr    error
	status          BackgroundAgentStatus
	statusErr       error
	list            []BackgroundAgentStatus
	listErr         error
	gotTask         string
	gotSteerID      string
	gotSteerInput   string
}

func (f *fakeBackgroundManager) SpawnBackground(_ context.Context, _ BackgroundSpawnConfig, task string) (string, error) {
	f.gotTask = task
	return f.spawnID, f.spawnErr
}
func (f *fakeBackgroundManager) SteerAgent(_ context.Context, id, input string) error {
	f.gotSteerID, f.gotSteerInput = id, input
	return f.steerErr
}
func (f *fakeBackgroundManager) InterruptAgent(context.Context, string) (bool, error) {
	return f.interruptResult, f.interruptErr
}
func (f *fakeBackgroundManager) BackgroundStatus(context.Context, string) (BackgroundAgentStatus, error) {
	return f.status, f.statusErr
}
func (f *fakeBackgroundManager) ListBackground(context.Context) ([]BackgroundAgentStatus, error) {
	return f.list, f.listErr
}

func TestBackgroundToolSpawn(t *testing.T) {
	fake := &fakeBackgroundManager{spawnID: "agent-1"}
	tool := BackgroundAgentTool(WithBackgroundAgentManager(fake))
	if tool.Name() != "BackgroundAgent" {
		t.Fatalf("name = %q", tool.Name())
	}
	resp, err := tool.Execute(context.Background(), map[string]any{"action": "spawn", "prompt": "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess || fake.gotTask != "do work" {
		t.Fatalf("state = %v task = %q", resp.State, fake.gotTask)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(responseText(t, resp)), &out); err != nil {
		t.Fatal(err)
	}
	if out["agent_id"] != "agent-1" {
		t.Fatalf("out = %v", out)
	}
}

func TestBackgroundToolSteerInterrupt(t *testing.T) {
	fake := &fakeBackgroundManager{interruptResult: true}
	tool := BackgroundAgentTool(WithBackgroundAgentManager(fake))
	resp, err := tool.Execute(context.Background(), map[string]any{"action": "steer", "agent_id": "a1", "input": "more"})
	if err != nil || resp.State != message.ToolResultSuccess {
		t.Fatalf("steer resp = %v %v", resp, err)
	}
	if fake.gotSteerID != "a1" || fake.gotSteerInput != "more" {
		t.Fatalf("steer args = %q %q", fake.gotSteerID, fake.gotSteerInput)
	}
	resp, err = tool.Execute(context.Background(), map[string]any{"action": "interrupt", "agent_id": "a1"})
	if err != nil || !strings.Contains(responseText(t, resp), "true") {
		t.Fatalf("interrupt resp = %q %v", responseText(t, resp), err)
	}
}

func TestBackgroundToolStatusList(t *testing.T) {
	fake := &fakeBackgroundManager{
		status: BackgroundAgentStatus{ID: "a1", Name: "n", Status: "running"},
		list:   []BackgroundAgentStatus{{ID: "a1", Status: "running"}},
	}
	tool := BackgroundAgentTool(WithBackgroundAgentManager(fake))
	resp, err := tool.Execute(context.Background(), map[string]any{"action": "status", "agent_id": "a1"})
	if err != nil || !strings.Contains(responseText(t, resp), "running") {
		t.Fatalf("status resp = %q %v", responseText(t, resp), err)
	}
	resp, err = tool.Execute(context.Background(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(responseText(t, resp), "a1") {
		t.Fatalf("list resp = %q %v", responseText(t, resp), err)
	}
}

func TestBackgroundToolErrors(t *testing.T) {
	tool := BackgroundAgentTool(WithBackgroundAgentManager(&fakeBackgroundManager{}))
	cases := []map[string]any{
		{"action": "spawn"},                   // missing prompt
		{"action": "steer", "agent_id": "a1"}, // missing input
		{"action": "interrupt"},               // missing id
		{"action": "status"},                  // missing id
		{"action": "bogus"},                   // unknown action
	}
	for _, args := range cases {
		resp, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		if resp.State != message.ToolResultError {
			t.Fatalf("args %v: state = %v, want error", args, resp.State)
		}
	}
	// No manager configured.
	bare := BackgroundAgentTool()
	resp, _ := bare.Execute(context.Background(), map[string]any{"action": "list"})
	if resp.State != message.ToolResultError {
		t.Fatal("no manager should error")
	}
	// Manager error propagates.
	errTool := BackgroundAgentTool(WithBackgroundAgentManager(&fakeBackgroundManager{statusErr: errors.New("boom")}))
	resp, _ = errTool.Execute(context.Background(), map[string]any{"action": "status", "agent_id": "a1"})
	if resp.State != message.ToolResultError || !strings.Contains(responseText(t, resp), "boom") {
		t.Fatalf("expected boom, got %q", responseText(t, resp))
	}
}
