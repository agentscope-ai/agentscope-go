package tool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

type routingBackend struct {
	*memBackend
	policies []*sandbox.Policy
}

func (b *routingBackend) ExecShell(ctx context.Context, _ string, _ time.Duration) (*ExecResult, error) {
	b.policies = append(b.policies, sandbox.GetPolicy(ctx))
	return &ExecResult{Stdout: "workspace output", ExitCode: 1}, nil
}

type freshContextManager struct{ err error }

func (m *freshContextManager) Submit(_ string, run func(context.Context) error) string {
	m.err = run(context.Background())
	return "task"
}

func TestBashWorkspaceRouting(t *testing.T) {
	b := &routingBackend{memBackend: newMemBackend()}
	policy := &sandbox.Policy{}
	ctx := sandbox.WithPolicy(WithBackend(t.Context(), b), policy)
	mgr := &freshContextManager{}
	bash := BashTool(WithBackgroundManager(mgr))
	stream, err := bash.(StreamingTool).ExecuteStream(ctx, map[string]any{"command": "echo fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if got := CollectStream(stream); got.State != message.ToolResultError || textOf(got) != "workspace output" {
		t.Errorf("stream result: %+v", got)
	}
	if _, err := bash.Execute(ctx, map[string]any{"command": "echo fixture", "run_in_background": true}); err != nil {
		t.Fatal(err)
	}
	if mgr.err == nil {
		t.Error("background task reported success for exit code 1")
	}
	if len(b.policies) != 2 || b.policies[0] != policy || b.policies[1] != policy {
		t.Errorf("backend policies: %v", b.policies)
	}
}

func (b *routingBackend) Glob(_ context.Context, pattern string) ([]string, error) {
	if pattern != "src/*.txt" {
		return nil, errMemNotExist
	}
	return []string{"src/remote.txt"}, nil
}

func (b *routingBackend) WalkFiles(_ context.Context, root string, visit func(string, int64) error) error {
	if root != "src" {
		return errMemNotExist
	}
	return visit("src/remote.txt", 12)
}

func TestWorkspaceSearchRouting(t *testing.T) {
	b := &routingBackend{memBackend: newMemBackend()}
	b.files["src/remote.txt"] = []byte("first\nsecond")
	ctx := WithBackend(t.Context(), b)
	for _, tc := range []struct {
		tool Tool
		args map[string]any
		want string
	}{
		{GlobTool(), map[string]any{"base_dir": "src", "pattern": "*.txt"}, "src/remote.txt"},
		{GrepTool(), map[string]any{"path": "src", "pattern": "second", "include": "*.txt"}, "src/remote.txt:2:second"},
		{GrepTool(), map[string]any{"path": "src", "pattern": "first", "output_mode": "count"}, "src/remote.txt:1"},
	} {
		r, err := tc.tool.Execute(ctx, tc.args)
		if err != nil || r.State != message.ToolResultSuccess || !strings.Contains(textOf(r), tc.want) {
			t.Errorf("%v: got %+v, %v", tc.args, r, err)
		}
	}
	for _, tc := range []struct {
		tool Tool
		args map[string]any
	}{
		{GlobTool(), map[string]any{"pattern": "../*.txt"}},
		{GlobTool(), map[string]any{"pattern": "*.missing"}},
		{GrepTool(), map[string]any{"path": "../src", "pattern": "first"}},
		{GrepTool(), map[string]any{"path": "missing", "pattern": "first"}},
	} {
		r, err := tc.tool.Execute(ctx, tc.args)
		if err != nil || r.State != message.ToolResultError {
			t.Errorf("%v: expected error, got %+v, %v", tc.args, r, err)
		}
	}
}
