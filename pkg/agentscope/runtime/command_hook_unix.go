//go:build !windows

package runtime

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

func hookShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	// Run the hook in its own process group so a timeout can kill the shell and
	// any children it spawned, not just the direct shell process.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}
	// Bound the wait for I/O pipes after cancellation in case a child still
	// holds them open, so a timed-out hook cannot hang the caller.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
