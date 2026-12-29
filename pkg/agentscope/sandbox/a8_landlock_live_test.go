package sandbox

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Live A8-3 regressions. They require a Linux kernel with Landlock enabled and
// skip elsewhere (the CI node used for the fix has no Landlock; the reviewer's
// WSL2 6.6 ABI3 host runs them).

func a8LandlockSetup(t *testing.T, policy Policy) *LandlockSandbox { //nolint:gocritic // matches Sandbox.Setup policy value
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("landlock is Linux-only")
	}
	if _, ok := LandlockABI(); !ok {
		t.Skip("landlock not supported by this kernel")
	}
	helper := buildLandlockHelper(t)
	sb := NewLandlockSandbox(helper)
	if err := sb.Setup(context.Background(), policy); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return sb
}

// TestA8LandlockDevNullWritable: `ls / > /dev/null` must work under FS
// confinement (seatbelt already allows /dev/null; landlock must too).
func TestA8LandlockDevNullWritable(t *testing.T) {
	for _, mode := range []FSMode{FSReadOnly, FSWorkspaceOnly} {
		t.Run(modeName(mode), func(t *testing.T) {
			policy := Policy{FileSystem: FileSystemPolicy{Mode: mode}}
			if mode == FSWorkspaceOnly {
				policy.FileSystem.WritableRoots = []string{t.TempDir()}
			}
			sb := a8LandlockSetup(t, policy)
			result, err := sb.Execute(context.Background(), &ExecRequest{
				Command: "/bin/sh", Args: []string{"-c", "ls / > /dev/null"},
			})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if result.ExitCode != 0 {
				t.Fatalf("ls / > /dev/null must succeed, exit=%d stderr=%q", result.ExitCode, result.Stderr)
			}
		})
	}
}

func modeName(m FSMode) string {
	switch m {
	case FSReadOnly:
		return "readonly"
	case FSWorkspaceOnly:
		return "workspace"
	default:
		return "full"
	}
}

// TestA8LandlockTimeoutKillsProcessGroup: TimeoutSec must kill the whole
// process group; `sleep 5` must not hold Execute open after the shell dies.
func TestA8LandlockTimeoutKillsProcessGroup(t *testing.T) {
	sb := a8LandlockSetup(t, Policy{FileSystem: FileSystemPolicy{Mode: FSFullAccess}})
	start := time.Now()
	result, err := sb.Execute(context.Background(), &ExecRequest{
		Command: "/bin/sh", Args: []string{"-c", "sleep 5; echo done"},
		Timeout: 300 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("timeout must kill the process group promptly, took %v", elapsed)
	}
	if strings.Contains(result.Stdout, "done") {
		t.Fatalf("sleep must not survive the timeout, stdout=%q", result.Stdout)
	}
}

// TestA8LandlockNetDisabledBelowABI4FailsClosed: on kernels without TCP
// support (ABI < 4), an explicit NetDisabled request must fail Setup with a
// clear error instead of silently running with network access.
func TestA8LandlockNetDisabledBelowABI4FailsClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock is Linux-only")
	}
	abi, ok := LandlockABI()
	if !ok {
		t.Skip("landlock not supported by this kernel")
	}
	if abi >= 4 {
		t.Skip("kernel supports TCP confinement; below-ABI4 path not exercisable here")
	}
	helper := buildLandlockHelper(t)
	sb := NewLandlockSandbox(helper)
	err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSReadOnly},
		Network:    NetworkPolicy{Mode: NetDisabled},
	})
	if err == nil {
		t.Fatal("Setup must fail closed when NetDisabled is requested below ABI 4")
	}
	if !strings.Contains(err.Error(), "ABI") {
		t.Fatalf("error must explain the ABI requirement, got: %v", err)
	}
}

// TestA8LandlockZeroPolicySetupSucceeds guards the zero-value fix: a policy
// that never sets Network.Mode must set up fine on any Landlock kernel
// (FS confinement still applies).
func TestA8LandlockZeroPolicySetupSucceeds(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock is Linux-only")
	}
	if _, ok := LandlockABI(); !ok {
		t.Skip("landlock not supported by this kernel")
	}
	helper := buildLandlockHelper(t)
	sb := NewLandlockSandbox(helper)
	if err := sb.Setup(context.Background(), Policy{}); err != nil {
		t.Fatalf("zero-value policy must set up on any landlock kernel: %v", err)
	}
}
