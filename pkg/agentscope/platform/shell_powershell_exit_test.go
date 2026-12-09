package platform

import (
	"strings"
	"testing"
)

// The PowerShell exec args must carry an exit-status guard so a failed last
// statement is reported as an error (board #239 item 13, Python #4546).
func TestPowerShellDeriveExecArgsCarriesExitGuard(t *testing.T) {
	s := Shell{Type: ShellPowerShell, Path: "powershell"}
	args := s.DeriveExecArgs("Write-Output hi")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "if (-not $?) { exit 1 }") {
		t.Fatalf("missing $? guard: %q", joined)
	}
	if !strings.Contains(joined, "$LASTEXITCODE") {
		t.Fatalf("missing $LASTEXITCODE guard: %q", joined)
	}
	if !strings.HasPrefix(args[len(args)-1], "Write-Output hi\n") {
		t.Fatalf("guard must be a separate statement after a newline: %q", args[len(args)-1])
	}
}

func TestUnixDeriveExecArgsUnchanged(t *testing.T) {
	s := Shell{Type: ShellBash, Path: "/bin/bash"}
	args := s.DeriveExecArgs("echo hi")
	if len(args) != 3 || args[2] != "echo hi" {
		t.Fatalf("bash args changed: %v", args)
	}
}
