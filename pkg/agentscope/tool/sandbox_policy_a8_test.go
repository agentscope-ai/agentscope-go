package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

// A8-1 regressions (reviewer thomeal, PR #333): the policy decision must not be
// fooled by tool names. These drive the public Orchestrator.Execute seam with
// real built-in tools so they compile unchanged before and after the fix.

func a8Call(t *testing.T, name string, input map[string]any) message.ToolCallBlock {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return message.ToolCallBlock{Type: "tool_call", ID: "a8-" + name, Name: name, Input: string(raw)}
}

func a8Text(t *testing.T, resp *ToolResponse) string {
	t.Helper()
	if resp == nil || len(resp.Content) == 0 {
		t.Fatalf("empty response")
	}
	tb, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("unexpected content block %T", resp.Content[0])
	}
	return tb.Text
}

// a8PolicyShellManager returns a ShellManager for sandbox-policy tests.
// Persistent shell sessions require a POSIX shell, so NewShellManager fails on
// Windows (cmd/PowerShell). These policy tests reject the Shell call BEFORE it
// executes (or only inspect its capability declaration), so the manager is
// never used on Windows and a nil one is safe there: if a bypass regression let
// the call reach Execute, the nil manager would panic and fail the test loudly
// rather than silently writing the file. POSIX keeps a real manager so the full
// execute-and-stat-the-file regression signal is preserved.
func a8PolicyShellManager(t *testing.T) *ShellManager {
	t.Helper()
	if runtime.GOOS == "windows" {
		return nil
	}
	mgr, err := NewShellManager()
	if err != nil {
		t.Fatalf("shell manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

// TestA8ShellWriteBypass: Shell runs the same command Bash would, so a
// name-only AllowExec/FSReadOnly check that rejects Bash but passes Shell is a
// bypass. The write must be denied and the file must not exist.
func TestA8ShellWriteBypass(t *testing.T) {
	mgr := a8PolicyShellManager(t)
	target := filepath.Join(t.TempDir(), "shell-pwned.txt")
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(ShellTool(mgr)),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
			Process:    sandbox.ProcessPolicy{AllowExec: false},
			Network:    sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "Shell", map[string]any{
		"command": "echo pwned > " + target,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("Shell write must be policy-denied, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("policy-denied Shell write must not create the file (stat err=%v)", statErr)
	}
}

// TestA8WebSearchNetBypass: web_search performs network I/O through the host
// SearchFunc; NetDisabled must deny it, not just WebFetch.
func TestA8WebSearchNetBypass(t *testing.T) {
	search := NewWebSearchTool(func(context.Context, string, int) ([]SearchResult, error) {
		return []SearchResult{{Title: "hit", URL: "https://example.com"}}, nil
	})
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(search),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
			Network:    sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "web_search", map[string]any{"query": "x"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "NetDisabled") {
		t.Fatalf("web_search must be denied under NetDisabled, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// TestA8WriteOutsideWritableRoots: FSWorkspaceOnly must confine Write targets
// even when the host never called WithWorkspaceRoot.
func TestA8WriteOutsideWritableRoots(t *testing.T) {
	roots := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "escaped.txt")
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(WriteTool()),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSWorkspaceOnly, WritableRoots: []string{roots}},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "Write", map[string]any{
		"file_path": target, "content": "payload",
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("Write outside WritableRoots must be denied, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("denied write must not create the file (stat err=%v)", statErr)
	}
}

// TestA8ReadLikeToolsDenyPaths: DenyPaths must apply to Grep, Glob and
// NotebookEdit inputs, not only Read/Write file_path.
func TestA8ReadLikeToolsDenyPaths(t *testing.T) {
	secretDir := t.TempDir()
	marker := "A8-SECRET-MARKER-9q7x"
	if err := os.WriteFile(filepath.Join(secretDir, "secret.txt"), []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nbPath := filepath.Join(secretDir, "nb.ipynb")
	nbJSON := `{"cells":[{"cell_type":"code","id":"c1","metadata":{},"source":["old"],"outputs":[]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`
	if err := os.WriteFile(nbPath, []byte(nbJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{secretDir}},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
	}
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(GrepTool(), GlobTool(), NotebookEditTool()),
		Policy:  policy,
	})

	t.Run("Grep", func(t *testing.T) {
		resp, err := o.Execute(context.Background(), a8Call(t, "Grep", map[string]any{
			"pattern": marker, "path": secretDir,
		}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("Grep on denied path must be rejected, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})
	t.Run("Glob", func(t *testing.T) {
		resp, err := o.Execute(context.Background(), a8Call(t, "Glob", map[string]any{
			"pattern": "*", "base_dir": secretDir,
		}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("Glob on denied base_dir must be rejected, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})
	t.Run("NotebookEdit", func(t *testing.T) {
		resp, err := o.Execute(context.Background(), a8Call(t, "NotebookEdit", map[string]any{
			"notebook_path": nbPath, "edit_mode": "insert", "cell_type": "code", "new_source": "x",
		}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("NotebookEdit on denied path must be rejected, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})
}

// TestA8LowercaseBashAlias: Toolkit.Get resolves names case-insensitively, so
// a "bash" call executes Bash; the policy must decide on the resolved tool,
// not the raw call name.
func TestA8LowercaseBashAlias(t *testing.T) {
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(BashTool()),
		Policy:  &sandbox.Policy{Process: sandbox.ProcessPolicy{AllowExec: false}},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "bash", map[string]any{"command": "echo hi"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "AllowExec") {
		t.Fatalf("lowercase bash alias must be denied under AllowExec=false, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// TestA8UndeclaredCustomToolFailClosed: a custom tool that declares no
// capabilities must be rejected under AllowExec=false (it could exec anything).
func TestA8UndeclaredCustomToolFailClosed(t *testing.T) {
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(makeEchoTool("CustomProbe")),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
			Process:    sandbox.ProcessPolicy{AllowExec: false},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "CustomProbe", map[string]any{}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "AllowExec") {
		t.Fatalf("undeclared custom tool must be denied under AllowExec=false, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// TestA8ZeroNetworkModeAllowsWebFetch: a policy that never sets Network.Mode
// must not restrict network access (NetDisabled must not be the zero value).
// The fetch itself fails offline; the assertion is that the failure is NOT a
// NetDisabled policy denial.
func TestA8ZeroNetworkModeAllowsWebFetch(t *testing.T) {
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(WebFetchTool()),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "WebFetch", map[string]any{"url": "http://127.0.0.1:1/"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(a8Text(t, resp), "NetDisabled") {
		t.Fatalf("zero-value Network.Mode must not deny network, got %q", a8Text(t, resp))
	}
}

// TestA8ShellReadOnlyAllowedWhenExecPermitted guards against over-denial: a
// provably read-only Shell command stays allowed under FSReadOnly when exec is
// permitted and no network restriction is configured.
func TestA8ShellReadOnlyAllowedWhenExecPermitted(t *testing.T) {
	// This test executes the command and asserts success, which needs a real
	// POSIX shell; skip on Windows (cmd). The over-denial signal (read-only
	// shell commands stay allowed) is still covered portably by
	// TestCheckSandboxPolicyReadOnly and windows_readonly_regression_test.go.
	skipShellOnWindows(t)
	mgr, err := NewShellManager()
	if err != nil {
		t.Fatalf("shell manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(ShellTool(mgr)),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "Shell", map[string]any{"command": "echo hi"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("read-only Shell command must stay allowed, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// TestA8LSPFilePathDenyPath (evaluator P1-1): LSP's camelCase filePath input
// must be checked against DenyPaths like every other path-bearing input.
func TestA8LSPFilePathDenyPath(t *testing.T) {
	secretDir := t.TempDir()
	target := filepath.Join(secretDir, "main.go")
	if err := os.WriteFile(target, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(LSPTool()),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{secretDir}},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
			Network:    sandbox.NetworkPolicy{Mode: sandbox.NetFullAccess},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "LSP", map[string]any{
		"operation": "hover", "filePath": target, "line": 1, "character": 1,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
		t.Fatalf("LSP on denied filePath must be rejected, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// a8ExternalTool is a host-side external tool that declares no capabilities.
type a8ExternalTool struct{ BaseTool }

func (t *a8ExternalTool) IsExternalTool() bool { return true }
func (t *a8ExternalTool) Execute(context.Context, map[string]any) (*ToolResponse, error) {
	return NewTextResponse("external ran"), nil
}

// TestA8UndeclaredExternalToolFailClosed (evaluator P1-2): external tools run
// on the host, but an undeclared external tool is still denied under a
// restrictive policy; hosts opt in by declaring capabilities.
func TestA8UndeclaredExternalToolFailClosed(t *testing.T) {
	ext := &a8ExternalTool{BaseTool{
		ToolName:   "A8External",
		ToolSchema: json.RawMessage(`{"type":"object"}`),
	}}
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(ext),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
			Process:    sandbox.ProcessPolicy{AllowExec: false},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "A8External", map[string]any{}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "AllowExec") {
		t.Fatalf("undeclared external tool must be denied under AllowExec=false, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}

// TestA8DenyPathResolution (evaluator P1-3): DenyPaths must hold under
// symlinks on either side and relative input paths.
func TestA8DenyPathResolution(t *testing.T) {
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "key.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()

	t.Run("deny-side symlink", func(t *testing.T) {
		link := filepath.Join(workDir, "deny-link")
		if err := os.Symlink(secretDir, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		o := NewOrchestrator(OrchestratorConfig{
			Toolkit: NewToolkit(ReadTool()),
			Policy: &sandbox.Policy{
				FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{link}},
				Process:    sandbox.ProcessPolicy{AllowExec: true},
			},
		})
		resp, err := o.Execute(context.Background(), a8Call(t, "Read", map[string]any{"file_path": secretFile}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("real path under a symlinked deny entry must be denied, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})

	t.Run("input-side symlink", func(t *testing.T) {
		link := filepath.Join(workDir, "read-link")
		if err := os.Symlink(secretFile, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		o := NewOrchestrator(OrchestratorConfig{
			Toolkit: NewToolkit(ReadTool()),
			Policy: &sandbox.Policy{
				FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{secretDir}},
				Process:    sandbox.ProcessPolicy{AllowExec: true},
			},
		})
		resp, err := o.Execute(context.Background(), a8Call(t, "Read", map[string]any{"file_path": link}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("symlinked input pointing into a denied dir must be denied, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})

	t.Run("relative input", func(t *testing.T) {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		o := NewOrchestrator(OrchestratorConfig{
			Toolkit: NewToolkit(ReadTool()),
			Policy: &sandbox.Policy{
				FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{cwd}},
				Process:    sandbox.ProcessPolicy{AllowExec: true},
			},
		})
		resp, err := o.Execute(context.Background(), a8Call(t, "Read", map[string]any{"file_path": "sandbox_policy_a8_test.go"}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "denied") {
			t.Fatalf("relative input resolving under a denied dir must be denied, got state=%v text=%q", resp.State, a8Text(t, resp))
		}
	})
}

// TestA8CompressContextNetDisabled (evaluator P2-1): compress_context drives a
// model call through the host CompressFunc, so NetDisabled must deny it.
func TestA8CompressContextNetDisabled(t *testing.T) {
	ct := NewCompressContextTool(func(context.Context) (CompressionResult, error) {
		return CompressionResult{Compressed: true}, nil
	})
	o := NewOrchestrator(OrchestratorConfig{
		Toolkit: NewToolkit(ct),
		Policy: &sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
			Process:    sandbox.ProcessPolicy{AllowExec: true},
			Network:    sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
		},
	})
	resp, err := o.Execute(context.Background(), a8Call(t, "compress_context", map[string]any{}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(a8Text(t, resp), "NetDisabled") {
		t.Fatalf("compress_context must be denied under NetDisabled, got state=%v text=%q", resp.State, a8Text(t, resp))
	}
}
