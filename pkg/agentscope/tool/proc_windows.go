//go:build windows

package tool

import (
	"os/exec"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/procgroup"
)

// configureProcIsolation delegates to the shared helper (a no-op on Windows:
// exec.CommandContext's default Cancel terminates the process).
func configureProcIsolation(cmd *exec.Cmd) { procgroup.Configure(cmd) }

// configureProcGroup is a no-op on Windows (no process groups).
func configureProcGroup(cmd *exec.Cmd) { procgroup.SetGroup(cmd) }

// killProcessGroup terminates the process (Windows has no process groups).
func killProcessGroup(cmd *exec.Cmd) { procgroup.Kill(cmd) }
