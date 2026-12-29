//go:build windows

package tool

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

// TestLSPTool_WorkspaceShortNameRouting reproduces the Windows CI failure at the
// routing layer: a workspace registered under an 8.3 short name must still
// receive files addressed by their long form. The os.SameFile containment
// fallback makes the two spellings of the same directory match.
func TestLSPTool_WorkspaceShortNameRouting(t *testing.T) {
	dir := t.TempDir()
	long := filepath.Join(dir, "workspace")
	if err := os.Mkdir(long, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("fsutil", "file", "setshortname", long, "WSHORT~1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create short alias in fixture: %v: %s", err, output)
	}
	short := filepath.Join(dir, "WSHORT~1")
	longInfo, err := os.Stat(long)
	if err != nil {
		t.Fatal(err)
	}
	shortInfo, err := os.Stat(short)
	if err != nil || !os.SameFile(longInfo, shortInfo) {
		t.Fatalf("short alias does not address fixture: %v", err)
	}
	fallback := filepath.Join(dir, "fallback")
	tl := LSPTool(
		WithLSPRootDir(fallback),
		WithLSPWorkspaces(short),
		WithLSPServerConfig("go", lsp.ServerConfig{Command: "x"}),
	).(*lspTool)

	_, cfg, err := tl.route(filepath.Join(long, "main.go"), "")
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if want := filepath.Clean(short); cfg.RootDir != want {
		t.Fatalf("short-name routing root = %q, want %q", cfg.RootDir, want)
	}
}
