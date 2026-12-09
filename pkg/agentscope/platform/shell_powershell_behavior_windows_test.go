//go:build windows

package platform

import (
	"os/exec"
	"testing"
)

// On Windows, a failed last PowerShell statement must yield a non-zero exit.
func TestPowerShellFailedLastStatementExitsNonZero(t *testing.T) {
	s := Detect()
	if s.Type != ShellPowerShell {
		t.Skip("powershell not detected")
	}
	for _, cmd := range []string{"Write-Error 'boom'", "Get-ChildItem 'Z:\\definitely-missing'"} {
		args := s.DeriveExecArgs(cmd)
		err := exec.Command(args[0], args[1:]...).Run()
		if err == nil {
			t.Errorf("command %q exited 0, want non-zero", cmd)
		}
	}
	args := s.DeriveExecArgs("Write-Output ok")
	if err := exec.Command(args[0], args[1:]...).Run(); err != nil {
		t.Errorf("success command exited non-zero: %v", err)
	}
}
