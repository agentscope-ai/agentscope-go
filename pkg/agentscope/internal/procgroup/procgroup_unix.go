//go:build !windows

package procgroup

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Configure places cmd in its own process group and arranges for context
// cancellation to SIGKILL the entire group, not just the leader. cmd must be
// created with exec.CommandContext (Cancel is only valid there). WaitDelay
// bounds how long Wait may block on orphaned I/O pipes after cancellation.
func Configure(cmd *exec.Cmd) {
	SetGroup(cmd)
	cmd.Cancel = func() error {
		// A negative PID signals every process in the group.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			// The group is already gone; report the sentinel exec expects.
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 5 * time.Second
}

// SetGroup only places cmd in its own process group. Use it for plain
// exec.Cmd processes (e.g. persistent shell sessions) where setting Cancel
// would be rejected (Cancel requires CommandContext).
func SetGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Kill SIGKILLs cmd's whole process group. Sessions use plain exec.Cmd, so
// cancellation is manual.
func Kill(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
