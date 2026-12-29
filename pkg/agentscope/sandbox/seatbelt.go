package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/procgroup"
)

// SeatbeltSandbox is a lightweight macOS sandbox that confines command
// execution with sandbox-exec (the Seatbelt / TrustedBSD MAC framework). It
// needs no daemon, container image or root privileges: each Execute wraps the
// command in a generated SBPL profile.
//
// Confinement provided:
//   - FileSystem: FSReadOnly denies all file writes; FSWorkspaceOnly denies
//     writes outside WritableRoots; DenyPaths are denied for read and write.
//     Paths are canonicalized (symlinks resolved) because Seatbelt matches
//     real paths, e.g. /tmp vs /private/tmp.
//   - Network: NetDisabled denies all network access.
//   - Resources.TimeoutSec bounds each Execute via context cancellation; the
//     whole process group is killed so orphaned children cannot hold it open.
//
// Honest limitations (NOT enforced by this backend):
//   - NetworkPolicy.AllowedHosts / NetAllowList: Seatbelt cannot filter by
//     hostname or IP. Host-level egress allow-listing requires an egress proxy
//     or network namespace and is deliberately not claimed here.
//   - ProcessPolicy.MaxProcesses and ResourcePolicy memory/CPU/disk limits are
//     not applied by Seatbelt; AllowExec=false is enforced at the tool-call
//     layer (tool.CheckSandboxPolicy), not here.
//
// sandbox-exec is deprecated by Apple but still ships with macOS. Available
// reports false on non-macOS platforms or when sandbox-exec is absent, so
// AutoSelect simply skips this provider there.
type SeatbeltSandbox struct {
	policy  Policy
	profile string
}

// Compile-time interface check.
var _ Sandbox = (*SeatbeltSandbox)(nil)

// Type returns "seatbelt".
func (*SeatbeltSandbox) Type() string { return "seatbelt" }

// Available reports whether sandbox-exec can run on this host.
func (*SeatbeltSandbox) Available() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("sandbox-exec")
	return err == nil
}

// Setup builds the SBPL profile from the policy. It does not create directories;
// WritableRoots should already exist (or be created by the confined command).
func (s *SeatbeltSandbox) Setup(_ context.Context, policy Policy) error { //nolint:gocritic // interface
	s.policy = policy
	profile, err := seatbeltProfile(policy)
	if err != nil {
		return err
	}
	s.profile = profile
	return nil
}

// Teardown is a no-op; Seatbelt keeps no per-instance state beyond the profile.
func (*SeatbeltSandbox) Teardown(_ context.Context) error { return nil }

// Execute runs the command under the generated Seatbelt profile.
func (s *SeatbeltSandbox) Execute(ctx context.Context, req *ExecRequest) (*ExecResult, error) {
	if req == nil {
		return nil, fmt.Errorf("sandbox: nil exec request")
	}
	if s.profile == "" {
		return nil, fmt.Errorf("sandbox: seatbelt not set up (call Setup first)")
	}
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("sandbox: seatbelt requires macOS")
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

	args := append([]string{"-p", s.profile, req.Command}, req.Args...)
	cmd := exec.CommandContext(ctx, "sandbox-exec", args...)
	procgroup.Configure(cmd)
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	if len(req.Env) > 0 {
		cmd.Env = mergeEnv(cmd.Env, req.Env)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	result := &ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		Duration: time.Since(start),
	}
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
			return result, nil
		}
		return result, err
	}
	return result, nil
}

// seatbeltDeviceAllows keeps the essential device sinks writable under FS
// confinement. They discard data or reach the terminal, never the filesystem.
// /dev/stdout, /dev/stderr and /dev/fd/* are deliberately excluded: they can
// alias regular files the policy must protect.
const seatbeltDeviceAllows = `(allow file-write* (literal "/dev/null"))` +
	`(allow file-write* (literal "/dev/zero"))` +
	`(allow file-write* (literal "/dev/full"))` +
	`(allow file-write* (literal "/dev/tty"))`

// seatbeltProfile renders the SBPL profile for the policy. Seatbelt evaluates
// rules so that a later, more specific rule overrides an earlier one; the
// profile therefore denies broadly first and then re-allows the writable roots.
func seatbeltProfile(policy Policy) (string, error) { //nolint:gocritic // matches Sandbox.Setup policy value
	var b strings.Builder
	b.WriteString("(version 1)(allow default)")

	switch policy.FileSystem.Mode {
	case FSFullAccess:
		// No filesystem deny rules.
	case FSReadOnly:
		b.WriteString(`(deny file-write* (subpath "/"))`)
		// Allow writes to essential device sinks so ordinary commands still run.
		b.WriteString(seatbeltDeviceAllows)
	default: // FSWorkspaceOnly
		b.WriteString(`(deny file-write* (subpath "/"))`)
		b.WriteString(seatbeltDeviceAllows)
		for _, root := range policy.FileSystem.WritableRoots {
			canon, err := canonicalPath(root)
			if err != nil {
				return "", fmt.Errorf("sandbox: writable root %q: %w", root, err)
			}
			b.WriteString(fmt.Sprintf(`(allow file-write* (subpath %s))`, sbplQuote(canon)))
		}
	}

	// DenyPaths are applied last so they override any broader allow above.
	for _, deny := range policy.FileSystem.DenyPaths {
		canon, err := canonicalPath(deny)
		if err != nil {
			return "", fmt.Errorf("sandbox: deny path %q: %w", deny, err)
		}
		b.WriteString(fmt.Sprintf(`(deny file-read* (subpath %s))(deny file-write* (subpath %s))`, sbplQuote(canon), sbplQuote(canon)))
	}

	if policy.Network.Mode == NetDisabled {
		b.WriteString(`(deny network*)`)
	}
	// NetAllowList / NetFullAccess: no network deny. Seatbelt cannot honor
	// AllowedHosts; see the type documentation for the egress limitation.

	return b.String(), nil
}

// canonicalPath resolves symlinks so the profile matches the kernel's real
// path. If the target does not exist yet, it resolves the longest existing
// ancestor and re-appends the remaining components.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	dir := abs
	var tail []string
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, nil
		}
		tail = append([]string{filepath.Base(dir)}, tail...)
		dir = parent
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...), nil
		}
	}
}

// sbplQuote renders a path as an SBPL string literal, escaping backslashes and
// double quotes so a crafted path cannot break out of the profile.
func sbplQuote(path string) string {
	escaped := strings.ReplaceAll(path, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

// mergeEnv appends override key=value pairs to base, replacing existing keys.
func mergeEnv(base []string, override map[string]string) []string {
	out := append([]string(nil), base...)
	for key, value := range override {
		prefix := key + "="
		replaced := false
		for i, entry := range out {
			if strings.HasPrefix(entry, prefix) {
				out[i] = prefix + value
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, prefix+value)
		}
	}
	return out
}

type seatbeltProvider struct{}

func (seatbeltProvider) Name() string    { return "seatbelt" }
func (seatbeltProvider) Priority() int   { return 60 }
func (seatbeltProvider) Available() bool { return (&SeatbeltSandbox{}).Available() }
func (seatbeltProvider) Create(_ map[string]any) (Sandbox, error) {
	return &SeatbeltSandbox{}, nil
}

func init() {
	RegisterProvider(seatbeltProvider{})
}
