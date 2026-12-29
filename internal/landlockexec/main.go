// Command agentscope-landlock-exec is the fail-closed confinement helper used
// by sandbox.LandlockSandbox on Linux. The parent re-executes this binary with
// a sandbox.LandlockConfig JSON in the AGENTSCOPE_LANDLOCK_CONFIG environment
// variable; the helper applies Landlock and resource limits to itself and then
// execs the target command. It never launches a command without first applying
// the config, so a missing or invalid config aborts instead of running
// unconfined.
//
// Build it once and place it on PATH (or pass the path to NewLandlockSandbox):
//
//	go build -o agentscope-landlock-exec ./internal/landlockexec
//
// On non-Linux platforms it exits with an error; the sandbox provider reports
// itself unavailable there.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

func main() {
	raw := os.Getenv(sandbox.LandlockConfigEnv)
	if raw == "" {
		fmt.Fprintf(os.Stderr, "landlockexec: %s is not set\n", sandbox.LandlockConfigEnv)
		os.Exit(2)
	}
	var cfg sandbox.LandlockConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		fmt.Fprintf(os.Stderr, "landlockexec: invalid config: %v\n", err)
		os.Exit(2)
	}
	if cfg.Command == "" {
		fmt.Fprintln(os.Stderr, "landlockexec: config has no command")
		os.Exit(2)
	}
	if err := applyAndExec(&cfg); err != nil {
		fmt.Fprintf(os.Stderr, "landlockexec: %v\n", err)
		os.Exit(2)
	}
	// applyAndExec replaces the process on success; reaching here is a failure.
	os.Exit(2)
}
