//go:build windows

package runtime

import (
	"context"
	"os/exec"
	"time"
)

func hookShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd", "/C", command)
	// Bound the wait for I/O pipes after cancellation in case a child still
	// holds them open, so a timed-out hook cannot hang the caller.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
