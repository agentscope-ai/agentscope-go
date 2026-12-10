package platform

import (
	"strings"
	"testing"
)

// The PowerShell exec args must carry an exit-status guard that propagates a
// failed last statement WITHOUT overriding a succeeding final statement with a
// stale $LASTEXITCODE (board #239 item 13, review feedback).
func TestPowerShellDeriveExecArgsCarriesExitGuard(t *testing.T) {
	s := Shell{Type: ShellPowerShell, Path: "powershell"}
	args := s.DeriveExecArgs("Write-Output hi")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }") {
		t.Fatalf("missing nested exit guard: %q", joined)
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
