package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/procgroup"
)

// LandlockSandbox is a lightweight Linux sandbox that confines command
// execution with the kernel's Landlock LSM (no root, daemon or container
// image). Because Landlock restrictions apply to the calling process and its
// children, each Execute re-executes a dedicated helper binary
// (agentscope-landlock-exec) that applies the ruleset to itself and then execs
// the target command. The helper is fail-closed: it refuses to run without a
// valid config, so an unconfined command is never launched by accident.
//
// Build the helper once and put it on PATH (or pass its path to
// NewLandlockSandbox):
//
//	go build -o agentscope-landlock-exec ./internal/landlockexec
//
// Confinement provided:
//   - FileSystem: write rights are handled and granted only on WritableRoots
//     (FSWorkspaceOnly) or nowhere (FSReadOnly). Reads and execution stay
//     unrestricted so ordinary commands run.
//   - Network (ABI >= 4): NetDisabled denies TCP bind/connect; under
//     NetAllowList, AllowedPorts grants bind/connect on the listed ports.
//     NetUnspecified (the zero value) applies no network confinement. When the
//     policy explicitly requests TCP confinement the kernel cannot provide
//     (ABI < 4), Setup fails closed instead of running without it.
//   - Resources: MaxMemoryMB (RLIMIT_AS), MaxDiskMB (RLIMIT_FSIZE, per file);
//     TimeoutSec bounds Execute (timeout kills the whole process group).
//
// Honest limitations (NOT enforced by this backend):
//   - NetworkPolicy.AllowedHosts: Landlock v4 rules match TCP ports, not
//     hostnames or IPs. Host-level egress allow-listing needs an egress proxy
//     or network namespace and is deliberately not claimed here. UDP is not
//     confined by the ABI versions this backend targets.
//   - DenyPaths under an allowed WritableRoot cannot be subtracted in Landlock;
//     they are enforced at the tool-call layer (tool.CheckSandboxPolicy).
//   - ResourcePolicy.MaxCPUPercent is not applied.
//   - ProcessPolicy.MaxProcesses is not applied: RLIMIT_NPROC is per-UID, not
//     per-sandbox, so it cannot bound a single confined command's processes.
//
// Available reports false on non-Linux hosts, kernels without Landlock, or when
// the helper binary is missing, so AutoSelect skips this provider there.
type LandlockSandbox struct {
	policy     Policy
	helperPath string
	abi        int
}

// Compile-time interface check.
var _ Sandbox = (*LandlockSandbox)(nil)

// NewLandlockSandbox creates a Landlock sandbox. helperPath optionally names
// the agentscope-landlock-exec binary; when empty it is searched on PATH.
func NewLandlockSandbox(helperPath string) *LandlockSandbox {
	return &LandlockSandbox{helperPath: helperPath}
}

// landlockABIFunc is the ABI probe used by Available and Setup. It is a
// package variable so tests can exercise Setup's fail-closed policy validation
// on kernels without Landlock (where the live tests must skip); production
// always uses the real syscall probe.
var landlockABIFunc = LandlockABI

// Type returns "landlock".
func (*LandlockSandbox) Type() string { return "landlock" }

// Available reports whether Landlock and the helper binary are usable here.
func (s *LandlockSandbox) Available() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, ok := landlockABIFunc(); !ok {
		return false
	}
	_, err := s.resolveHelper()
	return err == nil
}

// Setup validates availability and stores the policy.
func (s *LandlockSandbox) Setup(_ context.Context, policy Policy) error { //nolint:gocritic // interface
	if runtime.GOOS != "linux" {
		return fmt.Errorf("sandbox: landlock requires Linux")
	}
	abi, ok := landlockABIFunc()
	if !ok {
		return fmt.Errorf("sandbox: landlock not supported by this kernel")
	}
	helper, err := s.resolveHelper()
	if err != nil {
		return err
	}
	if err := landlockPolicySupported(abi, policy); err != nil {
		return err
	}
	s.policy = policy
	s.abi = abi
	s.helperPath = helper
	return nil
}

// landlockPolicySupported reports whether the kernel ABI can honor the network
// restrictions the policy explicitly requests. Filesystem confinement works on
// every ABI >= 1; TCP confinement needs ABI >= 4. NetUnspecified requests no
// network confinement, so a zero-value policy sets up on any Landlock kernel.
func landlockPolicySupported(abi int, policy Policy) error { //nolint:gocritic // matches Sandbox.Setup policy value
	switch policy.Network.Mode {
	case NetDisabled:
		if abi < 4 {
			return fmt.Errorf("sandbox: landlock ABI %d cannot disable network (requires ABI >= 4); refusing to run without the requested confinement", abi)
		}
	case NetAllowList:
		if len(policy.Network.AllowedPorts) > 0 && abi < 4 {
			return fmt.Errorf("sandbox: landlock ABI %d cannot allow-list TCP ports (requires ABI >= 4)", abi)
		}
	}
	return nil
}

// Teardown is a no-op; confinement lives in the confined child, not here.
func (*LandlockSandbox) Teardown(_ context.Context) error { return nil }

func (s *LandlockSandbox) resolveHelper() (string, error) {
	name := s.helperPath
	if name == "" {
		name = LandlockHelperName
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("sandbox: landlock helper %q not found (build ./internal/landlockexec): %w", name, err)
	}
	return path, nil
}

// Execute confines and runs the command via the helper.
func (s *LandlockSandbox) Execute(ctx context.Context, req *ExecRequest) (*ExecResult, error) {
	if req == nil {
		return nil, fmt.Errorf("sandbox: nil exec request")
	}
	if s.helperPath == "" {
		return nil, fmt.Errorf("sandbox: landlock not set up (call Setup first)")
	}

	command, err := exec.LookPath(req.Command)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolve command %q: %w", req.Command, err)
	}

	cfg := LandlockConfig{
		Command:     command,
		Args:        req.Args,
		Env:         mergeEnv(os.Environ(), req.Env),
		FullAccess:  s.policy.FileSystem.Mode == FSFullAccess,
		ReadOnly:    s.policy.FileSystem.Mode == FSReadOnly,
		BlockTCP:    s.policy.Network.Mode == NetDisabled,
		MaxMemoryMB: s.policy.Resources.MaxMemoryMB,
		MaxDiskMB:   s.policy.Resources.MaxDiskMB,
	}
	// Port allow-listing only applies under NetAllowList; under any other mode
	// stray AllowedPorts must not silently confine TCP.
	if s.policy.Network.Mode == NetAllowList {
		cfg.AllowedTCPPorts = s.policy.Network.AllowedPorts
	}
	if s.policy.FileSystem.Mode == FSWorkspaceOnly {
		for _, root := range s.policy.FileSystem.WritableRoots {
			canon, canonErr := canonicalPath(root)
			if canonErr != nil {
				return nil, fmt.Errorf("sandbox: writable root %q: %w", root, canonErr)
			}
			cfg.WritableRoots = append(cfg.WritableRoots, canon)
		}
	}

	payload, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("sandbox: marshal landlock config: %w", err)
	}

	timeout := req.Timeout
	if timeout <= 0 && s.policy.Resources.TimeoutSec > 0 {
		timeout = time.Duration(s.policy.Resources.TimeoutSec) * time.Second
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, s.helperPath)
	procgroup.Configure(cmd)
	cmd.Env = []string{LandlockConfigEnv + "=" + string(payload)}
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	runErr := cmd.Run()
	result := &ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		Duration: time.Since(start),
	}
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
			return result, nil
		}
		return result, runErr
	}
	return result, nil
}

type landlockProvider struct{}

func (landlockProvider) Name() string    { return "landlock" }
func (landlockProvider) Priority() int   { return 55 }
func (landlockProvider) Available() bool { return (&LandlockSandbox{}).Available() }
func (landlockProvider) Create(_ map[string]any) (Sandbox, error) {
	return &LandlockSandbox{}, nil
}

func init() {
	RegisterProvider(landlockProvider{})
}
