package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

// TestHelperLSPWatchedServer is a stateful fake LSP server subprocess that
// mimics how gopls treats files the client never opened: it loads util.go
// from its workspace root once at initialize and refreshes that cached
// content only when workspace/didChangeWatchedFiles arrives. Diagnostics for
// any file report an error while the cached util.go contains BROKEN. It is a
// no-op unless GO_WANT_HELPER_LSP_WATCHED_SERVER=1. When
// GO_LSP_HELPER_PID_FILE is set it writes its PID there so tests can kill it.
func TestHelperLSPWatchedServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_WATCHED_SERVER") != "1" {
		return
	}
	if pidFile := os.Getenv("GO_LSP_HELPER_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	var utilFile string
	readUtil := func() string {
		if utilFile == "" {
			return ""
		}
		content, err := os.ReadFile(utilFile)
		if err != nil {
			return ""
		}
		return string(content)
	}
	utilCache := ""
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
			if req.Method == "workspace/didChangeWatchedFiles" {
				utilCache = readUtil()
			}
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			var params struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if root := lspRootURIPath(params.RootURI); root != "" {
				utilFile = filepath.Join(root, "util.go")
				utilCache = readUtil()
			}
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/diagnostic":
			items := []any{}
			if strings.Contains(utilCache, "BROKEN") {
				items = append(items, map[string]any{
					"range":    map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 1}},
					"severity": 1,
					"message":  "undefined: BROKEN (from util.go)",
				})
			}
			result = map[string]any{"kind": "full", "items": items}
		default:
			result = map[string]any{}
		}
		writeLSPMessage(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

// lspRootURIPath converts a file:// root URI to a native path, mirroring
// hoverRootDir's rules without the testing.T dependency.
func lspRootURIPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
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

func watchedHelperConfig() lsp.ServerConfig {
	return lsp.ServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperLSPWatchedServer"},
	}
}

func writeLSPTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func executeLSPTest(t *testing.T, tl Tool, ctx context.Context, args map[string]any) *ToolResponse {
	t.Helper()
	resp, err := tl.Execute(ctx, args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("error response: %s", lspResponseText(t, resp))
	}
	return resp
}

// TestLSPToolChangedFilesRefresh is the regression for stale results about
// files the tool never opened: util.go is edited, recreated and deleted on
// disk without ever being opened through the tool, and only the changedFiles
// hint (workspace/didChangeWatchedFiles) refreshes main.go's diagnostics.
func TestLSPToolChangedFilesRefresh(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WATCHED_SERVER", "1")
	dir := t.TempDir()
	util := filepath.Join(dir, "util.go")
	main := filepath.Join(dir, "main.go")
	writeLSPTestFile(t, util, "package main\nvar U = BROKEN\n")
	writeLSPTestFile(t, main, "package main\nvar M = U\n")
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", watchedHelperConfig()))
	defer tl.(*lspTool).Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp := executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
	if text := lspResponseText(t, resp); !strings.Contains(text, "undefined: BROKEN") {
		t.Fatalf("initial diagnostics = %q, want the BROKEN error", text)
	}

	writeLSPTestFile(t, util, "package main\nvar U = 1\n")

	// Without a hint the never-opened util.go stays stale. This pins the
	// documented limitation and proves the refresh below comes from the
	// notification, not from the server re-reading disk on its own.
	resp = executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
	if text := lspResponseText(t, resp); !strings.Contains(text, "undefined: BROKEN") {
		t.Fatalf("expected stale diagnostics without changedFiles, got %q", text)
	}

	// JSON-shaped []any hint; an unroutable file (notes.md) is ignored.
	notes := filepath.Join(dir, "notes.md")
	writeLSPTestFile(t, notes, "notes\n")
	resp = executeLSPTest(t, tl, ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     main,
		"changedFiles": []any{util, notes},
	})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("diagnostics stale after changedFiles hint: %q", text)
	}

	// Go-caller []string hint: util.go broken again must resurface.
	writeLSPTestFile(t, util, "package main\nvar U = BROKEN\n")
	resp = executeLSPTest(t, tl, ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     main,
		"changedFiles": []string{util},
	})
	if text := lspResponseText(t, resp); !strings.Contains(text, "undefined: BROKEN") {
		t.Fatalf("changedFiles hint did not surface the new break: %q", text)
	}

	// Deleting the never-opened file clears the error again.
	if err := os.Remove(util); err != nil {
		t.Fatal(err)
	}
	resp = executeLSPTest(t, tl, ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     main,
		"changedFiles": []string{util},
	})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("diagnostics stale after deleted-file hint: %q", text)
	}
}

// TestLSPToolChangedFilesCreatedFile covers a file created on disk after the
// server started: the server does not know it until the changedFiles hint
// arrives (the "created" half of the reviewer's never-opened scenario).
func TestLSPToolChangedFilesCreatedFile(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WATCHED_SERVER", "1")
	dir := t.TempDir()
	util := filepath.Join(dir, "util.go")
	main := filepath.Join(dir, "main.go")
	writeLSPTestFile(t, main, "package main\nvar M = U\n")
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", watchedHelperConfig()))
	defer tl.(*lspTool).Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp := executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("initial diagnostics = %q, want clean", text)
	}

	writeLSPTestFile(t, util, "package main\nvar U = BROKEN\n")
	resp = executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("server saw the new file without a hint: %q", text)
	}

	resp = executeLSPTest(t, tl, ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     main,
		"changedFiles": []any{util},
	})
	if text := lspResponseText(t, resp); !strings.Contains(text, "undefined: BROKEN") {
		t.Fatalf("created file not picked up after changedFiles hint: %q", text)
	}
}

// TestLSPToolChangedFilesMultiRoot verifies changedFiles reach the running
// server of another workspace, not just the operation's target server.
func TestLSPToolChangedFilesMultiRoot(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WATCHED_SERVER", "1")
	wsA := t.TempDir()
	wsB := t.TempDir()
	mainA := filepath.Join(wsA, "main.go")
	mainB := filepath.Join(wsB, "main.go")
	utilB := filepath.Join(wsB, "util.go")
	writeLSPTestFile(t, mainA, "package main\n")
	writeLSPTestFile(t, mainB, "package main\nvar M = U\n")
	writeLSPTestFile(t, utilB, "package main\nvar U = BROKEN\n")
	tl := LSPTool(WithLSPWorkspaces(wsA, wsB), WithLSPServerConfig("go", watchedHelperConfig()))
	defer tl.(*lspTool).Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp := executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": mainB})
	if text := lspResponseText(t, resp); !strings.Contains(text, "undefined: BROKEN") {
		t.Fatalf("workspace B initial diagnostics = %q, want the BROKEN error", text)
	}
	resp = executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": mainA})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("workspace A diagnostics = %q, want clean", text)
	}

	writeLSPTestFile(t, utilB, "package main\nvar U = 1\n")
	executeLSPTest(t, tl, ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     mainA,
		"changedFiles": []any{utilB},
	})

	resp = executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": mainB})
	if text := lspResponseText(t, resp); !strings.Contains(text, "No diagnostics.") {
		t.Fatalf("workspace B stale after cross-root changedFiles hint: %q", text)
	}
}

// TestLSPToolDescriptionGuidance checks the model-facing refresh guidance:
// the model cannot see code comments, so the description must tell it to run
// diagnostics on changed files and must expose the changedFiles argument.
func TestLSPToolDescriptionGuidance(t *testing.T) {
	tl := LSPTool()
	desc := tl.Description()
	for _, want := range []string{"run diagnostics on that file first", "changedFiles", "rename previews"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description missing %q: %s", want, desc)
		}
	}
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
		t.Fatal(err)
	}
	prop, ok := schema.Properties["changedFiles"]
	if !ok || prop.Type != "array" {
		t.Fatalf("schema changedFiles property = %+v (present=%v), want an array property", prop, ok)
	}
}

// TestLSPToolChangedFilesInvalid checks malformed hints are rejected before
// any server is started, rather than silently ignored.
func TestLSPToolChangedFilesInvalid(t *testing.T) {
	tl := LSPTool()
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "file.xyz")
	cases := []struct {
		name string
		raw  any
	}{
		{"not-an-array", "util.go"},
		{"non-string-element", []any{float64(1)}},
		{"empty-path", []any{""}},
	}
	for _, tc := range cases {
		resp, err := tl.Execute(ctx, map[string]any{
			"operation":    "diagnostics",
			"filePath":     file,
			"changedFiles": tc.raw,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if resp.State != message.ToolResultError {
			t.Fatalf("%s: expected error state, got %+v", tc.name, resp)
		}
		if text := lspResponseText(t, resp); !strings.Contains(text, "changedFiles") {
			t.Fatalf("%s: error %q does not mention changedFiles", tc.name, text)
		}
	}
}

// TestLSPToolChangedFilesJailEscape verifies hint paths obey the same
// workspace jail as filePath.
func TestLSPToolChangedFilesJailEscape(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "util.go")
	tl := LSPTool()
	ctx := WithWorkspaceRoot(context.Background(), root)
	resp, err := tl.Execute(ctx, map[string]any{
		"operation":    "diagnostics",
		"filePath":     filepath.Join(root, "file.xyz"),
		"changedFiles": []any{outside},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("expected jail-escape error, got %+v", resp)
	}
	if text := lspResponseText(t, resp); !strings.Contains(text, "changedFiles") || !strings.Contains(text, "escapes workspace root") {
		t.Fatalf("jail-escape error = %q, want changedFiles + escapes workspace root", text)
	}
}

// TestLSPToolServerSurvivesContextCancellation is the tool-level regression
// for the per-reply-context scenario: the context of the call that started
// the server is canceled, and a later call with a fresh context must still
// work instead of hitting a killed process.
func TestLSPToolServerSurvivesContextCancellation(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WATCHED_SERVER", "1")
	dir := t.TempDir()
	main := filepath.Join(dir, "main.go")
	writeLSPTestFile(t, main, "package main\n")
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", watchedHelperConfig()))
	defer tl.(*lspTool).Close()

	startCtx, cancelStart := context.WithCancel(context.Background())
	executeLSPTest(t, tl, startCtx, map[string]any{"operation": "diagnostics", "filePath": main})
	cancelStart()
	// Give any context-linked kill time to land (the pre-fix behavior).
	time.Sleep(250 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
}

// TestLSPToolRestartsDeadServer kills the server process externally (the
// reviewer's "kill gopls then call again" scenario) and requires the next
// uses to transparently restart it, including concurrent callers.
func TestLSPToolRestartsDeadServer(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WATCHED_SERVER", "1")
	pidFile := filepath.Join(t.TempDir(), "server.pid")
	t.Setenv("GO_LSP_HELPER_PID_FILE", pidFile)
	dir := t.TempDir()
	main := filepath.Join(dir, "main.go")
	writeLSPTestFile(t, main, "package main\n")
	tl := LSPTool(WithLSPRootDir(dir), WithLSPServerConfig("go", watchedHelperConfig()))
	defer tl.(*lspTool).Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	executeLSPTest(t, tl, ctx, map[string]any{"operation": "diagnostics", "filePath": main})
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = proc.Kill()

	// Retry briefly: the kill can land while a call is in flight, and that
	// call may fail; the requirement is that a later call recovers.
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := tl.Execute(ctx, map[string]any{"operation": "diagnostics", "filePath": main})
		if err == nil && resp.State == message.ToolResultSuccess {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dead server was not restarted: err=%v resp=%+v", err, resp)
		}
		time.Sleep(25 * time.Millisecond)
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				resp, err := tl.Execute(ctx, map[string]any{"operation": "diagnostics", "filePath": main})
				if err != nil {
					t.Errorf("concurrent Execute after restart: %v", err)
					return
				}
				if resp.State != message.ToolResultSuccess {
					t.Errorf("concurrent Execute after restart: %s", lspResponseText(t, resp))
					return
				}
			}
		}()
	}
	wg.Wait()

	tl.(*lspTool).mu.Lock()
	count := len(tl.(*lspTool).servers)
	tl.(*lspTool).mu.Unlock()
	if count != 1 {
		t.Fatalf("servers map size = %d, want 1 (no leaked duplicates)", count)
	}
}
