package tool_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

type bashOutputBackend struct {
	tool.LocalBackend
	result tool.ExecResult
}

func (b *bashOutputBackend) ExecShell(context.Context, string, time.Duration) (*tool.ExecResult, error) {
	return &b.result, nil
}

func TestBashBackendTruncationNotice(t *testing.T) {
	// 256 bytes on stdout and three UTF-8 bytes on stderr.
	stdout := strings.Repeat("x", 256)
	ctx := tool.WithBackend(context.Background(), &bashOutputBackend{result: tool.ExecResult{
		Stdout: stdout, Stderr: "尾", ExitCode: 1,
	}})
	run := func(limit int) string {
		t.Helper()
		resp, err := tool.BashTool(tool.WithMaxOutputBytes(limit)).Execute(ctx, map[string]any{"command": "echo test"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.State != message.ToolResultError {
			t.Fatalf("lost backend exit status: %v", resp.State)
		}
		return resp.Content[0].(message.TextBlock).Text
	}
	if got := run(259); got != stdout+"尾" {
		t.Fatalf("output at the byte limit changed: %q", got)
	}
	const notice = "[output truncated: 259 bytes total]\n"
	got := run(220)
	if got != notice+stdout[:220] {
		t.Fatalf("unexpected truncated output: %q", got)
	}
	if trimmed, cut := agent.TruncateToolResult(got, 40); !cut || !strings.HasPrefix(trimmed, notice) {
		t.Fatalf("expected original size after a second trim, got %q", trimmed)
	}
}
