package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

func writeLSPMessage(w io.Writer, v any) {
	data, _ := json.Marshal(v)
	fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(data), data)
}

func readLSPMessage(r *bufio.Reader) ([]byte, error) {
	length := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "Content-Length:") {
			length, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:")))
		}
	}
	if length <= 0 {
		return nil, fmt.Errorf("missing content length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// TestHelperLSPServer is a fake LSP server subprocess (re-executed test binary)
// used by TestLSPToolNewOperations. It is a no-op unless GO_WANT_HELPER_LSP_SERVER=1.
func TestHelperLSPServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_SERVER") != "1" {
		return
	}
	r := bufio.NewReader(os.Stdin)
	for {
		body, err := readLSPMessage(r)
		if err != nil {
			os.Exit(0)
		}
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &req) != nil {
			continue
		}
		if req.ID == nil {
			continue // notification (initialized / didOpen / exit)
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/diagnostic":
			result = map[string]any{"kind": "full", "items": []any{map[string]any{
				"range":    map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 1}},
				"severity": 1, "message": "undefined: x",
			}}}
		case "textDocument/codeAction":
			result = []any{map[string]any{"title": "Organize imports", "kind": "source.organizeImports"}}
		case "textDocument/rename":
			result = map[string]any{"changes": map[string]any{
				"file:///main.go": []any{map[string]any{
					"range":   map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 1}},
					"newText": "newName",
				}},
			}}
		default:
			result = map[string]any{}
		}
		writeLSPMessage(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

func lspResponseText(t *testing.T, resp *ToolResponse) string {
	t.Helper()
	if resp == nil || len(resp.Content) == 0 {
		t.Fatalf("empty response: %+v", resp)
	}
	tb, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("content[0] is %T, want TextBlock", resp.Content[0])
	}
	return tb.Text
}

func TestLSPToolNewOperations(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_SERVER", "1")
	dir := t.TempDir()
	f := filepath.Join(dir, "main.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", lsp.ServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperLSPServer"},
	}))
	defer tl.(*lspTool).Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cases := []struct {
		op   string
		args map[string]any
		want string
	}{
		{"diagnostics", map[string]any{"operation": "diagnostics", "filePath": f}, "1:1: error: undefined: x"},
		{"codeActions", map[string]any{"operation": "codeActions", "filePath": f, "line": float64(1), "character": float64(1)}, "1. Organize imports (source.organizeImports)"},
		{"rename", map[string]any{"operation": "rename", "filePath": f, "line": float64(1), "character": float64(1), "newName": "newName"}, `main.go:1:1-1:2: "newName"`},
	}
	for _, tc := range cases {
		resp, err := tl.Execute(ctx, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.op, err)
		}
		if resp.State != message.ToolResultSuccess {
			t.Fatalf("%s: error state %+v", tc.op, resp)
		}
		if text := lspResponseText(t, resp); !strings.Contains(text, tc.want) {
			t.Fatalf("%s: output %q missing %q", tc.op, text, tc.want)
		}
	}

	// rename without newName must error (server already running).
	resp, err := tl.Execute(ctx, map[string]any{"operation": "rename", "filePath": f, "line": float64(1), "character": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("rename without newName must error: %+v", resp)
	}
}
