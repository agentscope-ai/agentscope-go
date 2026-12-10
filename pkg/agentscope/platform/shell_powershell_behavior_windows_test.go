//go:build windows

package platform

import (
	"os/exec"
	"testing"
)

func exitCodeOf(t *testing.T, s Shell, cmd string) int {
	t.Helper()
	args := s.DeriveExecArgs(cmd)
	err := exec.Command(args[0], args[1:]...).Run()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	t.Fatalf("command %q: unexpected error %v", cmd, err)
	return -1
}

// Detect() consults COMSPEC before pwsh/powershell, so under the default
// COMSPEC=cmd.exe this test would silently skip; force PowerShell (review).
func TestPowerShellExitGuardBehavior(t *testing.T) {
	t.Setenv("COMSPEC", "powershell.exe")
	s := Detect()
	if s.Type != ShellPowerShell {
		t.Skip("powershell not detected even with COMSPEC override")
	}
	// A failed last statement must not report success.
	for _, cmd := range []string{"Write-Error 'boom'", "Get-ChildItem 'Z:\\definitely-missing'"} {
		if code := exitCodeOf(t, s, cmd); code == 0 {
			t.Errorf("command %q exited 0, want non-zero", cmd)
		}
	}
	// A succeeding final statement must NOT be overridden by a stale
	// $LASTEXITCODE from an earlier native command.
	if code := exitCodeOf(t, s, "cmd.exe /c exit 7; Write-Output ok"); code != 0 {
		t.Errorf("stale LASTEXITCODE overrode success: exit %d, want 0", code)
	}
	// A failing native command last must preserve its own exit code.
	if code := exitCodeOf(t, s, "cmd.exe /c exit 7"); code != 7 {
		t.Errorf("native exit code not preserved: exit %d, want 7", code)
	}
	if code := exitCodeOf(t, s, "Write-Output ok"); code != 0 {
		t.Errorf("success command exited %d, want 0", code)
	}
}
