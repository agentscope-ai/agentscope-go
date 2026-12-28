package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

// TestHelperLSPCodeActionServer is a fake LSP server that behaves like gopls:
// it only offers a quickfix when the codeAction request context carries the
// current diagnostics. With GO_LSP_DISABLE_PULL=1 it rejects
// textDocument/diagnostic (no pull support) and offers a refactoring instead,
// regardless of context. No-op unless GO_WANT_HELPER_LSP_CODEACTION_SERVER=1.
func TestHelperLSPCodeActionServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_CODEACTION_SERVER") != "1" {
		return
	}
	disablePull := os.Getenv("GO_LSP_DISABLE_PULL") == "1"
	reader := bufio.NewReader(os.Stdin)
	for {
		body, err := readLSPMessage(reader)
		if err != nil {
			os.Exit(0)
		}
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil {
			continue
		}
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/diagnostic":
			if disablePull {
				writeLSPMessage(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": *req.ID,
					"error": map[string]any{"code": -32601, "message": "method not found: textDocument/diagnostic"}})
				continue
			}
			result = map[string]any{"kind": "full", "items": []any{map[string]any{
				"range":    map[string]any{"start": map[string]any{"line": 1, "character": 8}, "end": map[string]any{"line": 1, "character": 9}},
				"severity": 1, "message": "undefined: x", "code": "MissingIdent",
			}}}
		case "textDocument/codeAction":
			var params struct {
				Context struct {
					Diagnostics []json.RawMessage `json:"diagnostics"`
				} `json:"context"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if disablePull {
				result = []any{map[string]any{"title": "Organize imports", "kind": "source.organizeImports"}}
			} else if len(params.Context.Diagnostics) == 0 {
				result = []any{}
			} else {
				result = []any{map[string]any{"title": "Define x", "kind": "quickfix", "diagnostics": params.Context.Diagnostics}}
			}
		default:
			result = map[string]any{}
		}
		writeLSPMessage(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

func codeActionsTestTool(t *testing.T) (Tool, string) {
	t.Helper()
	dir := t.TempDir()
	f := filepath.Join(dir, "main.go")
	if err := os.WriteFile(f, []byte("package main\nvar y = x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", lsp.ServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperLSPCodeActionServer"},
	}))
	t.Cleanup(func() { _ = tl.(*lspTool).Close() })
	return tl, f
}

// TestLSPToolCodeActionsPassDiagnostics is the regression for nil-diagnostics
// codeActions: the fake server only offers the quickfix when the request
// context carries the file's current diagnostics.
func TestLSPToolCodeActionsPassDiagnostics(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_CODEACTION_SERVER", "1")
	tl, f := codeActionsTestTool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := tl.Execute(ctx, map[string]any{"operation": "codeActions", "filePath": f, "line": float64(2), "character": float64(9)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("codeActions failed: %+v", resp)
	}
	if text := lspResponseText(t, resp); !strings.Contains(text, "Define x (quickfix)") {
		t.Fatalf("quickfix missing (diagnostics not passed?): %q", text)
	}
}

// TestLSPToolCodeActionsWithoutPullSupport verifies the fallback: a server
// that rejects textDocument/diagnostic still gets its code actions listed.
func TestLSPToolCodeActionsWithoutPullSupport(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_CODEACTION_SERVER", "1")
	t.Setenv("GO_LSP_DISABLE_PULL", "1")
	tl, f := codeActionsTestTool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := tl.Execute(ctx, map[string]any{"operation": "codeActions", "filePath": f, "line": float64(1), "character": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("codeActions must survive missing pull support: %+v", resp)
	}
	if text := lspResponseText(t, resp); !strings.Contains(text, "Organize imports (source.organizeImports)") {
		t.Fatalf("refactoring missing: %q", text)
	}
}
