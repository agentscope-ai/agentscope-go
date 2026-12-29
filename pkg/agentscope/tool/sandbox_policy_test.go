package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

func TestCheckSandboxPolicyNilAllowsEverything(t *testing.T) {
	if reason := CheckSandboxPolicy(nil, WriteTool(), map[string]any{"file_path": "/tmp/x"}); reason != "" {
		t.Fatalf("nil policy denied call: %q", reason)
	}
	if reason := CheckSandboxPolicy(nil, BashTool(), map[string]any{"command": "rm -rf /"}); reason != "" {
		t.Fatalf("nil policy denied Bash: %q", reason)
	}
}

func TestCheckSandboxPolicyReadOnly(t *testing.T) {
	policy := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
	}
	writers := []struct {
		name  string
		tool  Tool
		input map[string]any
	}{
		{"Write", WriteTool(), map[string]any{"file_path": "/tmp/x"}},
		{"Edit", EditTool(), map[string]any{"file_path": "/tmp/x"}},
		{"MultiEdit", MultiEditTool(), map[string]any{"file_path": "/tmp/x"}},
		{"ApplyPatch", ApplyPatchTool(), map[string]any{"file_path": "/tmp/x"}},
		{"NotebookEdit", NotebookEditTool(), map[string]any{"notebook_path": "/tmp/x.ipynb"}},
	}
	for _, w := range writers {
		if reason := CheckSandboxPolicy(policy, w.tool, w.input); !strings.Contains(reason, "read-only") {
			t.Errorf("%s: expected read-only denial, got %q", w.name, reason)
		}
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": "/tmp/x"}); reason != "" {
		t.Errorf("Read should be allowed under read-only, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "echo hi > /tmp/x"}); !strings.Contains(reason, "read-only") {
		t.Errorf("non-read-only Bash should be denied, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "echo hi"}); reason != "" {
		t.Errorf("portable read-only Bash should be allowed on every host shell, got %q", reason)
	}
}

func TestCheckSandboxPolicyAllowExecFalse(t *testing.T) {
	policy := &sandbox.Policy{Process: sandbox.ProcessPolicy{AllowExec: false}}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "ls"}); !strings.Contains(reason, "AllowExec") {
		t.Errorf("expected AllowExec denial, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": "/tmp/x"}); reason != "" {
		t.Errorf("Read should not be blocked by AllowExec=false, got %q", reason)
	}
	undeclared := NewFunctionTool("Custom", "custom", json.RawMessage(`{"type":"object"}`),
		func(context.Context, map[string]any) (any, error) { return "ok", nil })
	if reason := CheckSandboxPolicy(policy, undeclared, map[string]any{}); !strings.Contains(reason, "AllowExec") {
		t.Errorf("undeclared custom tool must be denied fail-closed, got %q", reason)
	}
}

func TestCheckSandboxPolicyDenyPaths(t *testing.T) {
	policy := &sandbox.Policy{
		Process:    sandbox.ProcessPolicy{AllowExec: true},
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{"/etc/secrets"}},
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": "/etc/secrets/key"}); !strings.Contains(reason, "denied by sandbox policy") {
		t.Errorf("expected deny-path denial, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": "/etc/secrets"}); reason == "" {
		t.Error("exact deny path should be denied")
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": "/etc/other"}); reason != "" {
		t.Errorf("unrelated path should be allowed, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, GrepTool(), map[string]any{"pattern": "x", "path": "/etc/secrets"}); !strings.Contains(reason, "denied") {
		t.Errorf("Grep path must be deny-checked, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, GlobTool(), map[string]any{"pattern": "*", "base_dir": "/etc/secrets"}); !strings.Contains(reason, "denied") {
		t.Errorf("Glob base_dir must be deny-checked, got %q", reason)
	}
}

func TestCheckSandboxPolicyNetDisabled(t *testing.T) {
	policy := &sandbox.Policy{
		Process: sandbox.ProcessPolicy{AllowExec: true},
		Network: sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
	}
	if reason := CheckSandboxPolicy(policy, WebFetchTool(), map[string]any{"url": "https://example.com"}); !strings.Contains(reason, "NetDisabled") {
		t.Errorf("expected NetDisabled denial, got %q", reason)
	}
	search := NewWebSearchTool(func(context.Context, string, int) ([]SearchResult, error) { return nil, nil })
	if reason := CheckSandboxPolicy(policy, search, map[string]any{"query": "x"}); !strings.Contains(reason, "NetDisabled") {
		t.Errorf("web_search must be denied under NetDisabled, got %q", reason)
	}
	// AllowedHosts is not enforceable at this layer; the check must not claim it.
	allowList := &sandbox.Policy{
		Process: sandbox.ProcessPolicy{AllowExec: true},
		Network: sandbox.NetworkPolicy{Mode: sandbox.NetAllowList, AllowedHosts: []string{"example.com"}},
	}
	if reason := CheckSandboxPolicy(allowList, WebFetchTool(), map[string]any{"url": "https://evil.com"}); reason != "" {
		t.Errorf("host allow-listing is not enforced here; expected no denial, got %q", reason)
	}
}

// TestCheckSandboxPolicyBuiltinCapabilities pins the built-in capability table
// against the intended declarations (keep in sync with implementations).
func TestCheckSandboxPolicyBuiltinCapabilities(t *testing.T) {
	// Capability declarations are keyed by concrete type and never execute the
	// tool, so a nil manager on Windows is safe (see a8PolicyShellManager).
	mgr := a8PolicyShellManager(t)
	cases := []struct {
		tool Tool
		want SandboxCapabilities
	}{
		{BashTool(), SandboxCapabilities{Exec: true, Network: true, Write: true}},
		{ShellTool(mgr), SandboxCapabilities{Exec: true, Network: true, Write: true}},
		{ShellStdinTool(mgr), SandboxCapabilities{Exec: true, Network: true, Write: true}},
		{LSPTool(), SandboxCapabilities{Exec: true, Network: true, Write: true}},
		{SpawnTool(), SandboxCapabilities{Exec: true, Network: true, Write: true}},
		{GrepTool(), SandboxCapabilities{Exec: true}},
		{WriteTool(), SandboxCapabilities{Write: true}},
		{EditTool(), SandboxCapabilities{Write: true}},
		{MultiEditTool(), SandboxCapabilities{Write: true}},
		{ApplyPatchTool(), SandboxCapabilities{Write: true}},
		{NotebookEditTool(), SandboxCapabilities{Write: true}},
		{WebFetchTool(), SandboxCapabilities{Network: true}},
		{NewWebSearchTool(func(context.Context, string, int) ([]SearchResult, error) { return nil, nil }), SandboxCapabilities{Network: true}},
		{NewCompressContextTool(func(context.Context) (CompressionResult, error) { return CompressionResult{}, nil }), SandboxCapabilities{Network: true}},
		{ReadTool(), SandboxCapabilities{}},
		{GlobTool(), SandboxCapabilities{}},
		{AskUserTool(), SandboxCapabilities{}},
		{TaskCreateTool(), SandboxCapabilities{}},
	}
	for _, tc := range cases {
		got, declared := toolCapabilities(tc.tool)
		if !declared || got != tc.want {
			t.Errorf("%s: capabilities = %+v (declared=%v), want %+v", tc.tool.Name(), got, declared, tc.want)
		}
	}
}

// a8DeclaredTool is a custom tool with an explicit capability declaration.
type a8DeclaredTool struct {
	BaseTool
	caps SandboxCapabilities
}

func (t *a8DeclaredTool) SandboxCapabilities() SandboxCapabilities { return t.caps }
func (t *a8DeclaredTool) Execute(context.Context, map[string]any) (*ToolResponse, error) {
	return NewTextResponse("ran"), nil
}

// TestCheckSandboxPolicyCustomDeclaration: declarations, not names, decide.
// A custom tool named "Read" that declares Exec is denied under AllowExec=false;
// a fully benign declaration passes restrictive FS/network modes.
func TestCheckSandboxPolicyCustomDeclaration(t *testing.T) {
	schema := json.RawMessage(`{"type":"object"}`)
	execDecl := &a8DeclaredTool{
		BaseTool: BaseTool{ToolName: "Read", ToolSchema: schema},
		caps:     SandboxCapabilities{Exec: true},
	}
	policy := &sandbox.Policy{Process: sandbox.ProcessPolicy{AllowExec: false}}
	if reason := CheckSandboxPolicy(policy, execDecl, map[string]any{}); !strings.Contains(reason, "AllowExec") {
		t.Fatalf("declaration must override the innocuous name, got %q", reason)
	}

	// The reverse direction: a custom tool merely NAMED "Bash" gains no
	// built-in trust from the type table; its benign declaration decides.
	fakeBash := &a8DeclaredTool{BaseTool: BaseTool{ToolName: "Bash", ToolSchema: schema}}
	if reason := CheckSandboxPolicy(policy, fakeBash, map[string]any{}); reason != "" {
		t.Fatalf("custom tool named Bash with a benign declaration must pass, got %q", reason)
	}

	benign := &a8DeclaredTool{BaseTool: BaseTool{ToolName: "Benign", ToolSchema: schema}}
	restrictive := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
		Process:    sandbox.ProcessPolicy{AllowExec: false},
		Network:    sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
	}
	if reason := CheckSandboxPolicy(restrictive, benign, map[string]any{}); reason != "" {
		t.Fatalf("benign declared tool must pass, got %q", reason)
	}
}

func TestCheckSandboxPolicyNilTool(t *testing.T) {
	restrictive := &sandbox.Policy{FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly}}
	if reason := CheckSandboxPolicy(restrictive, nil, map[string]any{}); reason == "" {
		t.Fatal("nil tool under a restrictive policy must be denied fail-closed")
	}
	permissive := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
		Network:    sandbox.NetworkPolicy{Mode: sandbox.NetFullAccess},
	}
	if reason := CheckSandboxPolicy(permissive, nil, map[string]any{}); reason != "" {
		t.Fatalf("nil tool with no active restriction must fall through to not-found, got %q", reason)
	}
}

func TestCheckSandboxPolicyWorkspaceOnly(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	policy := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSWorkspaceOnly, WritableRoots: []string{root}},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
	}
	if reason := CheckSandboxPolicy(policy, WriteTool(), map[string]any{"file_path": filepath.Join(root, "ok.txt")}); reason != "" {
		t.Fatalf("write inside roots must pass, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, WriteTool(), map[string]any{"file_path": filepath.Join(outside, "no.txt")}); reason == "" {
		t.Fatal("write outside roots must be denied")
	}
	emptyRoots := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSWorkspaceOnly},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
	}
	if reason := CheckSandboxPolicy(emptyRoots, WriteTool(), map[string]any{"file_path": filepath.Join(root, "x.txt")}); reason == "" {
		t.Fatal("empty WritableRoots must deny writes fail-closed")
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "touch " + filepath.Join(root, "f")}); reason == "" {
		t.Fatal("non-read-only shell writes cannot be verified at the call layer and must be denied")
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "echo hi"}); reason != "" {
		t.Fatalf("read-only shell command must pass, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, ReadTool(), map[string]any{"file_path": filepath.Join(outside, "r.txt")}); reason != "" {
		t.Fatalf("reads outside roots are allowed under FSWorkspaceOnly, got %q", reason)
	}

	t.Run("symlink escape", func(t *testing.T) {
		link := filepath.Join(root, "esc")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if reason := CheckSandboxPolicy(policy, WriteTool(), map[string]any{"file_path": filepath.Join(link, "f.txt")}); reason == "" {
			t.Fatal("symlinked write target escaping the roots must be denied")
		}
	})
}

// TestCheckSandboxPolicyDenyPathsShellExtraction: shell command paths (file
// commands and write redirects) are deny-checked best-effort.
func TestCheckSandboxPolicyDenyPathsShellExtraction(t *testing.T) {
	policy := &sandbox.Policy{
		Process:    sandbox.ProcessPolicy{AllowExec: true},
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess, DenyPaths: []string{"/etc/secrets"}},
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "rm /etc/secrets/key"}); !strings.Contains(reason, "denied") {
		t.Fatalf("rm under a denied path must be denied, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "echo x > /etc/secrets/key"}); !strings.Contains(reason, "denied") {
		t.Fatalf("write redirect into a denied path must be denied, got %q", reason)
	}
	if reason := CheckSandboxPolicy(policy, BashTool(), map[string]any{"command": "echo hi"}); reason != "" {
		t.Fatalf("innocuous command must pass, got %q", reason)
	}
}
