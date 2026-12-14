package service_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/service"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

type blockingBackend struct{ started, canceled chan struct{} }

func (b *blockingBackend) ExecShell(ctx context.Context, _ string, _ time.Duration) (*tool.ExecResult, error) {
	close(b.started)
	<-ctx.Done()
	close(b.canceled)
	return nil, ctx.Err()
}
func (*blockingBackend) ReadFile(context.Context, string) ([]byte, error)  { return nil, nil }
func (*blockingBackend) WriteFile(context.Context, string, []byte) error   { return nil }
func (*blockingBackend) FileExists(context.Context, string) (bool, error)  { return false, nil }
func (*blockingBackend) ListDir(context.Context, string) ([]string, error) { return nil, nil }
func (*blockingBackend) Glob(context.Context, string) ([]string, error)    { return nil, nil }

func TestBackgroundBashRealManagerCancellationReachesBackend(t *testing.T) {
	backend := &blockingBackend{started: make(chan struct{}), canceled: make(chan struct{})}
	mgr := service.NewBackgroundTaskManager()
	resp, err := tool.BashTool(tool.WithBackgroundManager(mgr)).Execute(tool.WithBackend(context.Background(), backend), map[string]any{"command": "echo hello", "run_in_background": true})
	if err != nil || resp.State == message.ToolResultError {
		t.Fatalf("submit: %v %v", resp, err)
	}
	var data struct {
		TaskID string `json:"task_id"`
	}
	text, ok := resp.Content[0].(message.TextBlock)
	if !ok || json.Unmarshal([]byte(text.Text), &data) != nil || data.TaskID == "" {
		t.Fatalf("task response: %v", resp.Content)
	}
	select {
	case <-backend.started:
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not start")
	}
	if err := mgr.Cancel(data.TaskID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-backend.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not receive cancellation")
	}
}
