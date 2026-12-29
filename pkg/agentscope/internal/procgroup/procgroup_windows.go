//go:build windows

package procgroup

import "os/exec"

// Configure is a no-op on Windows: there are no POSIX process groups.
// exec.CommandContext's default Cancel (Process.Kill) terminates the leader;
// descendants holding the output pipes can still delay Wait (a known
// limitation shared with the tool package's Windows behavior).
func Configure(_ *exec.Cmd) {}

// SetGroup is a no-op on Windows (no process groups).
func SetGroup(_ *exec.Cmd) {}

// Kill terminates the process (Windows has no process groups).
func Kill(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
