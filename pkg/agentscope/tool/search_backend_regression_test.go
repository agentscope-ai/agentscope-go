package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type searchSpyBackend struct{ calls int }

func (b *searchSpyBackend) ExecShell(context.Context, string, time.Duration) (*ExecResult, error) {
	b.calls++
	return &ExecResult{}, nil
}
func (*searchSpyBackend) ReadFile(context.Context, string) ([]byte, error)  { return nil, nil }
func (*searchSpyBackend) WriteFile(context.Context, string, []byte) error   { return nil }
func (*searchSpyBackend) FileExists(context.Context, string) (bool, error)  { return false, nil }
func (*searchSpyBackend) ListDir(context.Context, string) ([]string, error) { return nil, nil }
func (b *searchSpyBackend) Glob(context.Context, string) ([]string, error) {
	b.calls++
	return nil, nil
}

func TestSearchToolsConfiguredBackendNeverReadHost(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "private-secret.txt"), []byte("needle-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spy := &searchSpyBackend{}
	var nilBackend *searchSpyBackend
	for _, backend := range []Backend{spy, &LocalBackend{}, nilBackend} {
		ctx := WithBackend(context.Background(), backend)
		for _, pattern := range []string{"*.txt", "**/*.txt"} {
			resp, err := GlobTool().Execute(ctx, map[string]any{"pattern": pattern, "base_dir": dir})
			assertSearchUnsupported(t, resp, err, dir)
		}
		for _, mode := range []string{"content", "files_with_matches", "count"} {
			resp, err := GrepTool().Execute(ctx, map[string]any{"pattern": "needle-secret", "path": dir, "output_mode": mode})
			assertSearchUnsupported(t, resp, err, dir)
		}
	}
	if spy.calls != 0 {
		t.Fatalf("backend methods called %d times", spy.calls)
	}
}

func assertSearchUnsupported(t *testing.T, resp *ToolResponse, err error, dir string) {
	t.Helper()
	if err != nil || resp.State != message.ToolResultError {
		t.Fatalf("response=%v err=%v", resp, err)
	}
	text := fmt.Sprint(resp.Content)
	if !strings.Contains(text, "not supported") || strings.Contains(text, "needle-secret") || strings.Contains(text, "private-secret") || strings.Contains(text, dir) {
		t.Fatalf("unsafe response: %s", text)
	}
}

func TestSearchToolsCanceledConfiguredBackendFailsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(WithBackend(context.Background(), &searchSpyBackend{}))
	cancel()
	for _, search := range []Tool{GlobTool(), GrepTool()} {
		resp, err := search.Execute(ctx, map[string]any{"pattern": "secret"})
		assertSearchUnsupported(t, resp, err, "host-path-never-returned")
	}
}

func TestSearchToolsWithoutBackendStillSearchLocally(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("local-needle\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		search   Tool
		args     map[string]any
		expected string
	}{
		{GlobTool(), map[string]any{"pattern": "*.txt", "base_dir": dir}, "sample.txt"},
		{GrepTool(), map[string]any{"pattern": "local-needle", "path": dir, "output_mode": "content"}, "local-needle"},
	} {
		resp, err := tc.search.Execute(context.Background(), tc.args)
		if err != nil || resp.State != message.ToolResultSuccess || !strings.Contains(fmt.Sprint(resp.Content), tc.expected) {
			t.Fatalf("response=%v err=%v", resp, err)
		}
	}
}
