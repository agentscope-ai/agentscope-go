package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

// TestHelperLSPRootServer is a fake LSP server that records the rootUri it was
// initialized with and echoes it in hover results, so tests can verify which
// workspace a request was routed to. No-op unless GO_WANT_HELPER_LSP_ROOT_SERVER=1.
func TestHelperLSPRootServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_ROOT_SERVER") != "1" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	var rootURI string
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
			continue // notification (initialized / didOpen / exit)
		}
		var result any
		switch req.Method {
		case "initialize":
			var params struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(req.Params, &params)
			rootURI = params.RootURI
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/hover":
			result = map[string]any{"contents": map[string]any{"kind": "plaintext", "value": "root=" + rootURI}}
		default:
			result = map[string]any{}
		}
		writeLSPMessage(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

// TestLSPTool_RouteSelection exercises the pure routing logic (no subprocess):
// longest-workspace match, language routing, fallback, and explicit selection.
func TestLSPTool_RouteSelection(t *testing.T) {
	base := t.TempDir()
	wsA := filepath.Join(base, "a")
	wsNested := filepath.Join(base, "a", "nested")
	defaultRoot := filepath.Join(base, "default")
	customRoot := filepath.Join(base, "custom")
	tl := LSPTool(
		WithLSPRootDir(defaultRoot),
		WithLSPWorkspaces(wsA, wsNested),
		WithLSPServer("custom", lsp.ServerConfig{Command: "x", RootDir: customRoot}),
	).(*lspTool)

	cases := []struct {
		name     string
		file     string
		server   string
		wantKey  string
		wantRoot string
	}{
		{"workspace", filepath.Join(wsA, "main.go"), "", wsA + "\x00go", wsA},
		{"nested-longest-match", filepath.Join(wsNested, "main.go"), "", wsNested + "\x00go", wsNested},
		{"fallback-to-rootdir", filepath.Join(base, "elsewhere", "main.go"), "", defaultRoot + "\x00go", defaultRoot},
		{"language-routing", filepath.Join(wsA, "app.py"), "", wsA + "\x00python", wsA},
		{"explicit-server", filepath.Join(base, "anything.go"), "custom", "server:custom", customRoot},
	}
	for _, tc := range cases {
		key, cfg, err := tl.route(tc.file, tc.server)
		if err != nil {
			t.Fatalf("%s: route: %v", tc.name, err)
		}
		if key != tc.wantKey {
			t.Errorf("%s: key = %q, want %q", tc.name, key, tc.wantKey)
		}
		if cfg.RootDir != tc.wantRoot {
			t.Errorf("%s: root = %q, want %q", tc.name, cfg.RootDir, tc.wantRoot)
		}
	}
}

func TestLSPTool_RouteErrors(t *testing.T) {
	tl := LSPTool(WithLSPRootDir(t.TempDir())).(*lspTool)
	if _, _, err := tl.route("/x/file.xyz", ""); err == nil {
		t.Fatal("unsupported extension must error")
	}
	if _, _, err := tl.route("/x/main.go", "missing"); err == nil {
		t.Fatal("unknown named server must error")
	}
	if _, _, err := tl.route("/x/main.rs", ""); err == nil {
		t.Fatal("language without a configured server must error")
	}
}

func TestLSPTool_UnknownServerArgument(t *testing.T) {
	tl := LSPTool()
	resp, err := tl.Execute(context.Background(), map[string]any{
		"operation": "hover",
		"filePath":  "/x/main.go",
		"server":    "missing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("expected error state for unknown server, got %s", resp.State)
	}
}

// TestLSPTool_MultiWorkspaceRouting starts a mock server per workspace and
// verifies files in different roots are routed to distinct servers initialized
// with the correct rootUri.
func TestLSPTool_MultiWorkspaceRouting(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_ROOT_SERVER", "1")
	wsA := t.TempDir()
	wsB := t.TempDir()
	fileA := filepath.Join(wsA, "a.go")
	fileB := filepath.Join(wsB, "b.go")
	if err := os.WriteFile(fileA, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := lsp.ServerConfig{Command: os.Args[0], Args: []string{"-test.run=TestHelperLSPRootServer"}}
	tl := LSPTool(WithLSPWorkspaces(wsA, wsB), WithLSPServerConfig("go", cfg))
	defer tl.(*lspTool).Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	respA, err := tl.Execute(ctx, map[string]any{"operation": "hover", "filePath": fileA, "line": float64(1), "character": float64(1)})
	if err != nil {
		t.Fatalf("hover A: %v", err)
	}
	rootA := hoverRootDir(t, respA)
	if !sameDir(t, rootA, wsA) || sameDir(t, rootA, wsB) {
		t.Fatalf("fileA routed wrong: root=%q (wsA=%s wsB=%s)", rootA, wsA, wsB)
	}

	respB, err := tl.Execute(ctx, map[string]any{"operation": "hover", "filePath": fileB, "line": float64(1), "character": float64(1)})
	if err != nil {
		t.Fatalf("hover B: %v", err)
	}
	rootB := hoverRootDir(t, respB)
	if !sameDir(t, rootB, wsB) || sameDir(t, rootB, wsA) {
		t.Fatalf("fileB routed wrong: root=%q (wsA=%s wsB=%s)", rootB, wsA, wsB)
	}

	if got := len(tl.(*lspTool).servers); got != 2 {
		t.Fatalf("expected 2 distinct workspace servers, got %d", got)
	}
}

// TestLSPTool_ExplicitServerSelection verifies the server argument overrides
// language and workspace auto-detection.
func TestLSPTool_ExplicitServerSelection(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_ROOT_SERVER", "1")
	ws := t.TempDir()
	customRoot := t.TempDir()
	file := filepath.Join(ws, "main.go")
	if err := os.WriteFile(file, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mockArgs := []string{"-test.run=TestHelperLSPRootServer"}
	tl := LSPTool(
		WithLSPRootDir(ws),
		WithLSPServerConfig("go", lsp.ServerConfig{Command: os.Args[0], Args: mockArgs}),
		WithLSPServer("custom", lsp.ServerConfig{Command: os.Args[0], Args: mockArgs, RootDir: customRoot}),
	)
	defer tl.(*lspTool).Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	auto, err := tl.Execute(ctx, map[string]any{"operation": "hover", "filePath": file, "line": float64(1), "character": float64(1)})
	if err != nil {
		t.Fatalf("auto hover: %v", err)
	}
	if root := hoverRootDir(t, auto); !sameDir(t, root, ws) {
		t.Fatalf("auto routing root = %q, want workspace %s", root, ws)
	}

	explicit, err := tl.Execute(ctx, map[string]any{"operation": "hover", "filePath": file, "line": float64(1), "character": float64(1), "server": "custom"})
	if err != nil {
		t.Fatalf("explicit hover: %v", err)
	}
	if root := hoverRootDir(t, explicit); !sameDir(t, root, customRoot) {
		t.Fatalf("explicit routing root = %q, want custom root %s", root, customRoot)
	}
	if _, ok := tl.(*lspTool).servers["server:custom"]; !ok {
		t.Fatalf("expected a server:custom entry, servers = %v", tl.(*lspTool).servers)
	}
}

// hoverRootDir extracts the rootUri the fake server echoes in a hover result
// and converts it to a native path. Assertions then compare directories rather
// than a file:// URI (forward slashes, percent-encoding) against a native path
// that on Windows may be an 8.3 short name with backslashes.
func hoverRootDir(t *testing.T, resp *ToolResponse) string {
	t.Helper()
	text := lspResponseText(t, resp)
	uri, ok := strings.CutPrefix(text, "root=")
	if !ok {
		t.Fatalf("hover result = %q, want root=<uri>", text)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("parse root uri %q: %v", uri, err)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return filepath.FromSlash(`\\` + u.Host + u.Path)
	}
	path := u.Path
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	return filepath.FromSlash(path)
}

// sameDir reports whether two existing paths address the same directory,
// tolerating Windows 8.3/case/separator aliases via os.SameFile.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatalf("stat %q: %v", a, err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatalf("stat %q: %v", b, err)
	}
	return os.SameFile(ai, bi)
}

// TestLSPTool_WorkspaceAliasRouting verifies that a file addressed through the
// real path still routes to a workspace registered under a symlink alias of
// that directory, instead of falling back to rootDir. It exercises the
// os.SameFile containment fallback on POSIX and fails under a purely lexical
// comparison.
func TestLSPTool_WorkspaceAliasRouting(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	fallback := filepath.Join(base, "fallback")
	tl := LSPTool(
		WithLSPRootDir(fallback),
		WithLSPWorkspaces(alias),
		WithLSPServerConfig("go", lsp.ServerConfig{Command: "x"}),
	).(*lspTool)

	key, cfg, err := tl.route(filepath.Join(real, "main.go"), "")
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if want := filepath.Clean(alias); cfg.RootDir != want {
		t.Fatalf("alias routing root = %q, want %q", cfg.RootDir, want)
	}
	if want := filepath.Clean(alias) + "\x00go"; key != want {
		t.Fatalf("alias routing key = %q, want %q", key, want)
	}
}
