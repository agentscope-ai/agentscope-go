package workspace

import (
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func TestWorkspaceWriteAndSearch(t *testing.T) {
	ws, err := NewLocalWorkspace(LocalConfig{BasePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tool.WithBackend(t.Context(), NewToolBackend(ws))
	for _, name := range []string{"src/sub/item.txt", "src/other.txt"} {
		r, err := tool.WriteTool().Execute(ctx, map[string]any{"file_path": name, "content": "workspace fixture"})
		if err != nil || r.State != message.ToolResultSuccess {
			t.Fatalf("write: %+v, %v", r, err)
		}
	}
	for _, root := range []string{".", "src", "src/sub/item.txt"} {
		r, err := tool.GrepTool().Execute(ctx, map[string]any{"path": root, "pattern": "fixture", "output_mode": "files_with_matches"})
		if err != nil || r.State != message.ToolResultSuccess || !strings.Contains(r.Content[0].(message.TextBlock).Text, "src/sub/item.txt") {
			t.Errorf("search %q: %+v, %v", root, r, err)
		}
	}
	r, err := tool.GlobTool().Execute(ctx, map[string]any{"pattern": "src/**/*.txt"})
	if err != nil || r.State != message.ToolResultError {
		t.Errorf("unsupported glob: %+v, %v", r, err)
	}
}
