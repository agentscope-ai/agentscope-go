package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type capturedBackgroundTask struct{ fn func(context.Context) error }

func (m *capturedBackgroundTask) Submit(_ string, fn func(context.Context) error) string {
	m.fn = fn
	return "task"
}

type contextRecordingBackend struct {
	recordingBackend
	contextErr error
}

func (b *contextRecordingBackend) ExecShell(ctx context.Context, command string, _ time.Duration) (*ExecResult, error) {
	b.lastCmd = command
	b.contextErr = ctx.Err()
	return &ExecResult{}, nil
}

func TestBackgroundBashRetainsCallerBackendWithoutHostExecution(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "host-marker")
	command := fmt.Sprintf("echo escaped > %q", marker)
	backend, other := &contextRecordingBackend{}, &recordingBackend{}
	ctx, cancel := context.WithCancel(WithBackend(context.Background(), backend))
	mgr := &capturedBackgroundTask{}
	resp, err := BashTool(WithBackgroundManager(mgr)).Execute(ctx, map[string]any{"command": command, "run_in_background": true})
	if err != nil || resp.State == message.ToolResultError || mgr.fn == nil {
		t.Fatalf("submit: %v %v", resp, err)
	}
	cancel()
	bgCtx := WithBackend(context.Background(), other)
	if err := mgr.fn(bgCtx); err != nil {
		t.Fatal(err)
	}
	if backend.lastCmd != command || backend.contextErr != nil || other.lastCmd != "" {
		t.Fatalf("backend=%q ctx=%v other=%q", backend.lastCmd, backend.contextErr, other.lastCmd)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("host marker exists or stat failed: %v", err)
	}
}

func TestBackgroundBashWithEmptyTaskContextDoesNotRunHost(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "host-marker")
	command := fmt.Sprintf("echo escaped > %q", marker)
	backend := &recordingBackend{}
	mgr := &capturedBackgroundTask{}
	_, err := BashTool(WithBackgroundManager(mgr)).Execute(WithBackend(context.Background(), backend), map[string]any{"command": command, "run_in_background": true})
	if err != nil || mgr.fn == nil {
		t.Fatalf("submit: %v", err)
	}
	if err := mgr.fn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if backend.lastCmd != command {
		t.Errorf("backend command = %q", backend.lastCmd)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("host marker exists or stat failed: %v", err)
	}
}

func TestBackgroundBashUsesTaskCancellation(t *testing.T) {
	backend := &contextRecordingBackend{}
	mgr := &capturedBackgroundTask{}
	ctx := WithBackend(context.Background(), backend)
	_, err := BashTool(WithBackgroundManager(mgr)).Execute(ctx, map[string]any{"command": "echo hello", "run_in_background": true})
	if err != nil || mgr.fn == nil {
		t.Fatalf("submit: %v", err)
	}
	bgCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = mgr.fn(bgCtx)
	if backend.contextErr != context.Canceled {
		t.Fatalf("backend context = %v", backend.contextErr)
	}
}

func TestBackgroundBashRejectsAlreadyCanceledSubmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mgr := &capturedBackgroundTask{}
	resp, err := BashTool(WithBackgroundManager(mgr)).Execute(ctx, map[string]any{"command": "echo hello", "run_in_background": true})
	if err != nil || resp.State != message.ToolResultError || mgr.fn != nil {
		t.Fatalf("resp=%v err=%v submitted=%v", resp, err, mgr.fn != nil)
	}
}

func TestBackgroundBashWithoutBackendKeepsLocalExecution(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "local-marker")
	mgr := &capturedBackgroundTask{}
	resp, err := BashTool(WithBackgroundManager(mgr)).Execute(context.Background(), map[string]any{"command": fmt.Sprintf("echo local > %q", marker), "run_in_background": true})
	if err != nil || resp.State == message.ToolResultError || mgr.fn == nil {
		t.Fatalf("submit: %v %v", resp, err)
	}
	if err := mgr.fn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("local marker: %v", err)
	}
}

func TestBackgroundBashWithoutManagerUsesForegroundBackend(t *testing.T) {
	backend := &recordingBackend{}
	resp, err := BashTool().Execute(WithBackend(context.Background(), backend), map[string]any{"command": "echo hello", "run_in_background": true})
	if err != nil || resp.State == message.ToolResultError || backend.lastCmd != "echo hello" {
		t.Fatalf("resp=%v err=%v command=%q", resp, err, backend.lastCmd)
	}
}
