//go:build !windows

package tool

import (
	"os/exec"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/procgroup"
)

// configureProcIsolation sets up process-group isolation for a command.
// On Unix this creates a new process group via Setpgid and overrides the
// Cancel function to kill the entire group (not just the leader) when the
// context fires. WaitDelay ensures orphaned child pipes don't hang Wait.
// The implementation is shared with the sandbox backends (internal/procgroup).
func configureProcIsolation(cmd *exec.Cmd) { procgroup.Configure(cmd) }

// configureProcGroup only places the command in its own process group; use
// it for plain exec.Cmd processes (persistent shell sessions) where setting
// Cancel would be rejected (Cancel requires CommandContext).
func configureProcGroup(cmd *exec.Cmd) { procgroup.SetGroup(cmd) }

// killProcessGroup SIGKILLs the command's whole process group (sessions use
// plain exec.Cmd, not CommandContext, so cancellation is manual).
func killProcessGroup(cmd *exec.Cmd) { procgroup.Kill(cmd) }
