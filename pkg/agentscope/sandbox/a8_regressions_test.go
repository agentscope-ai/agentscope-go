package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestA8NoopTimeoutKillsProcessGroup is the A8-3c regression: a timeout must
// kill the whole process group, not just the shell leader. `sleep 5` keeps the
// output pipes open after the leader dies, so without group kill Execute
// returns only after ~5s.
func TestA8NoopTimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group fixture")
	}
	start := time.Now()
	result, err := NoopSandbox{}.Execute(context.Background(), &ExecRequest{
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

// TestA8AutoSelectFailsClosedOnSetupError is the A8-3a regression: when an
// available provider fails Create or Setup, AutoSelect must surface the error
// instead of silently downgrading to the always-available noop sandbox (which
// provides no confinement at all).
func TestA8AutoSelectFailsClosedOnSetupError(t *testing.T) {
	for _, tc := range []struct {
		name string
		prov SandboxProvider
	}{
		{"setup error", lifecycleSetupErrProvider{}},
		{"create error", lifecycleCreateErrProvider{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ResetProviders()
			defer func() {
				ResetProviders()
				RegisterProvider(noopProvider{})
			}()
			RegisterProvider(tc.prov)
			RegisterProvider(noopProvider{})

			sb, err := AutoSelect(Policy{})
			if err == nil {
				t.Fatalf("AutoSelect must fail closed, got sandbox %q", sb.Type())
			}
		})
	}
}

// TestA8SeatbeltProfileAllowsEssentialDevices is the A8-3b parity regression:
// like /dev/null and /dev/tty, the other essential device sinks must stay
// writable so ordinary redirections keep working under FS confinement.
func TestA8SeatbeltProfileAllowsEssentialDevices(t *testing.T) {
	profile, err := seatbeltProfile(Policy{FileSystem: FileSystemPolicy{Mode: FSReadOnly}})
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range []string{"/dev/null", "/dev/tty", "/dev/zero", "/dev/full"} {
		if !strings.Contains(profile, `(allow file-write* (literal "`+dev+`"))`) {
			t.Fatalf("read-only profile must allow writes to %s: %s", dev, profile)
		}
	}
}

// a8TeardownRecorder records whether Teardown ran after a failed Setup.
type a8TeardownRecorder struct {
	NoopSandbox
	torn *bool
}

func (s a8TeardownRecorder) Setup(context.Context, Policy) error { //nolint:gocritic // interface
	return errors.New("setup failed")
}
func (s a8TeardownRecorder) Teardown(context.Context) error {
	*s.torn = true
	return nil
}

type a8TeardownProvider struct{ torn *bool }

func (p a8TeardownProvider) Name() string    { return "a8-teardown" }
func (p a8TeardownProvider) Priority() int   { return 210 }
func (p a8TeardownProvider) Available() bool { return true }
func (p a8TeardownProvider) Create(map[string]any) (Sandbox, error) {
	return a8TeardownRecorder{torn: p.torn}, nil
}

// TestA8AutoSelectTeardownOnSetupFailure (evaluator P2-2): a failed Setup must
// clean the partially initialized instance up before AutoSelect returns the
// error.
func TestA8AutoSelectTeardownOnSetupFailure(t *testing.T) {
	torn := false
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(a8TeardownProvider{torn: &torn})
	RegisterProvider(noopProvider{})

	if _, err := AutoSelect(Policy{}); err == nil {
		t.Fatal("AutoSelect must fail closed on setup error")
	}
	if !torn {
		t.Fatal("Teardown must run after a failed Setup")
	}
}

// TestA8LandlockNetworkConfigSemantics pins the parent-side network config:
// BlockTCP only for explicit NetDisabled, AllowedTCPPorts only under
// NetAllowList. Uses the fake-helper trick so it runs without Landlock.
func TestA8LandlockNetworkConfigSemantics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "fake-helper")
	script := "#!/bin/sh\nprintf '%s' \"$" + LandlockConfigEnv + "\"\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		network   NetworkPolicy
		wantBlock bool
		wantPorts bool
	}{
		{"zero value leaves network alone", NetworkPolicy{AllowedPorts: []int{80}}, false, false},
		{"full access ignores ports", NetworkPolicy{Mode: NetFullAccess, AllowedPorts: []int{80}}, false, false},
		{"allowlist passes ports", NetworkPolicy{Mode: NetAllowList, AllowedPorts: []int{80}}, false, true},
		{"disabled blocks tcp", NetworkPolicy{Mode: NetDisabled}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &LandlockSandbox{
				helperPath: helper,
				policy:     Policy{FileSystem: FileSystemPolicy{Mode: FSFullAccess}, Network: tc.network},
			}
			result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo", Args: []string{"hi"}})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got := strings.Contains(result.Stdout, `"block_tcp":true`); got != tc.wantBlock {
				t.Fatalf("block_tcp=%v, want %v (config=%s)", got, tc.wantBlock, result.Stdout)
			}
			if got := strings.Contains(result.Stdout, `"allowed_tcp_ports":[80]`); got != tc.wantPorts {
				t.Fatalf("allowed_tcp_ports present=%v, want %v (config=%s)", got, tc.wantPorts, result.Stdout)
			}
		})
	}
}

// a8UnavailableProvider is registered but reports itself unavailable.
type a8UnavailableProvider struct{}

func (a8UnavailableProvider) Name() string    { return "a8-unavailable" }
func (a8UnavailableProvider) Priority() int   { return 220 }
func (a8UnavailableProvider) Available() bool { return false }
func (a8UnavailableProvider) Create(map[string]any) (Sandbox, error) {
	return nil, errors.New("must not be called")
}

// TestA8AutoSelectSkipsUnavailable: mere unavailability is still a skip, not a
// failure — only Create/Setup errors abort selection.
func TestA8AutoSelectSkipsUnavailable(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(a8UnavailableProvider{})
	RegisterProvider(noopProvider{})
	sb, err := AutoSelect(Policy{})
	if err != nil || sb.Type() != "noop" {
		t.Fatalf("unavailable providers must be skipped, got sb=%v err=%v", sb, err)
	}
}

// a8NilProvider returns a nil sandbox without an error.
type a8NilProvider struct{}

func (a8NilProvider) Name() string                           { return "a8-nil" }
func (a8NilProvider) Priority() int                          { return 220 }
func (a8NilProvider) Available() bool                        { return true }
func (a8NilProvider) Create(map[string]any) (Sandbox, error) { return nil, nil }

func TestA8AutoSelectNilSandboxFailsClosed(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(a8NilProvider{})
	RegisterProvider(noopProvider{})
	if _, err := AutoSelect(Policy{}); err == nil {
		t.Fatal("a nil sandbox from Create must fail closed")
	}
}

// a8TeardownErrRecorder fails both Setup and Teardown.
type a8TeardownErrRecorder struct{ NoopSandbox }

func (a8TeardownErrRecorder) Setup(context.Context, Policy) error { //nolint:gocritic // interface
	return errors.New("setup failed")
}
func (a8TeardownErrRecorder) Teardown(context.Context) error { return errors.New("teardown failed") }

type a8TeardownErrProvider struct{}

func (a8TeardownErrProvider) Name() string    { return "a8-teardown-err" }
func (a8TeardownErrProvider) Priority() int   { return 220 }
func (a8TeardownErrProvider) Available() bool { return true }
func (a8TeardownErrProvider) Create(map[string]any) (Sandbox, error) {
	return a8TeardownErrRecorder{}, nil
}

func TestA8AutoSelectReportsTeardownFailure(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(a8TeardownErrProvider{})
	RegisterProvider(noopProvider{})
	_, err := AutoSelect(Policy{})
	if err == nil || !strings.Contains(err.Error(), "teardown") {
		t.Fatalf("cleanup failure must be surfaced, got %v", err)
	}
}
