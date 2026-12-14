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

// Construct the PowerShell shell directly from LookPath rather than Detect():
// Detect caches via sync.Once, so an earlier test in the package run would
// already have cached the COMSPEC=cmd.exe shell and a t.Setenv override here
// would not take effect, silently skipping the guard coverage in Windows CI
// (review). Cover both pwsh and Windows PowerShell when present.
func TestPowerShellExitGuardBehavior(t *testing.T) {
	var shells []Shell
	for _, name := range []string{"pwsh", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			shells = append(shells, Shell{Type: ShellPowerShell, Path: p})
		}
	}
	if len(shells) == 0 {
		t.Skip("neither pwsh nor powershell.exe found on PATH")
	}
	for _, s := range shells {
		t.Run(s.Path, func(t *testing.T) {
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
			// Known limitation, pinned so a future fix updates this test: a
			// scriptblock-wrapped failure leaves $? true after the invocation,
			// so the guard does not catch it and the process still exits 0.
			if code := exitCodeOf(t, s, "& { cmd.exe /c exit 7 }"); code != 0 {
				t.Errorf("scriptblock-wrapped failure: exit %d, want 0 (documented limitation)", code)
			}
		})
	}
}
