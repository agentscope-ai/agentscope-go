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

// --- Context policy plumbing (sandbox.go) ---

func TestWithPolicyGetPolicyRoundTrip(t *testing.T) {
	ctx := context.Background()
	if GetPolicy(ctx) != nil {
		t.Fatal("GetPolicy on a bare context must be nil")
	}
	policy := &Policy{FileSystem: FileSystemPolicy{Mode: FSReadOnly}}
	ctx = WithPolicy(ctx, policy)
	if got := GetPolicy(ctx); got != policy {
		t.Fatalf("GetPolicy = %p, want %p", got, policy)
	}
	// A nil policy stored explicitly is returned as nil.
	if got := GetPolicy(WithPolicy(ctx, nil)); got != nil {
		t.Fatalf("GetPolicy of a nil policy = %p, want nil", got)
	}
}

func TestNoAvailableSandboxErrorMessage(t *testing.T) {
	err := &NoAvailableSandboxError{}
	if err.Error() == "" {
		t.Fatal("Error() must be non-empty")
	}
	var target *NoAvailableSandboxError
	if !errors.As(err, &target) {
		t.Fatal("errors.As must match NoAvailableSandboxError")
	}
}

// --- Seatbelt lifecycle that does not need macOS (profile construction) ---

func TestSeatbeltSetupBuildsProfile(t *testing.T) {
	sb := &SeatbeltSandbox{}
	dir := t.TempDir()
	policy := Policy{FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{dir}}}
	if err := sb.Setup(context.Background(), policy); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if sb.profile == "" {
		t.Fatal("Setup must build a profile")
	}
	if !strings.Contains(sb.profile, "deny file-write*") {
		t.Fatalf("workspace-only profile must deny writes: %s", sb.profile)
	}
	if sb.policy.FileSystem.Mode != FSWorkspaceOnly {
		t.Fatal("Setup must retain the policy")
	}
}

func TestSeatbeltExecuteRequiresMacOSOffDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("this asserts the non-macOS guard")
	}
	sb := &SeatbeltSandbox{}
	if err := sb.Setup(context.Background(), Policy{FileSystem: FileSystemPolicy{Mode: FSFullAccess}}); err != nil {
		t.Fatal(err)
	}
	_, err := sb.Execute(context.Background(), &ExecRequest{Command: "true"})
	if err == nil || !strings.Contains(err.Error(), "macOS") {
		t.Fatalf("expected the macOS guard error, got %v", err)
	}
}

func TestSeatbeltAvailableOffDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("this asserts the non-macOS branch")
	}
	if (&SeatbeltSandbox{}).Available() {
		t.Fatal("seatbelt must be unavailable off macOS")
	}
}

// --- Landlock lifecycle error paths reachable without kernel support ---

func TestLandlockSetupUnavailableKernel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock Setup is Linux-gated")
	}
	if _, ok := LandlockABI(); ok {
		t.Skip("kernel supports landlock; the unavailable-kernel path cannot run")
	}
	sb := NewLandlockSandbox("")
	err := sb.Setup(context.Background(), Policy{})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected unsupported-kernel error, got %v", err)
	}
	if sb.Available() {
		t.Fatal("Available must be false when the kernel lacks landlock")
	}
}

func TestLandlockSetupOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this asserts the non-Linux guard")
	}
	sb := NewLandlockSandbox("")
	if err := sb.Setup(context.Background(), Policy{}); err == nil {
		t.Fatal("Setup must fail off Linux")
	}
	if sb.Available() {
		t.Fatal("Available must be false off Linux")
	}
}

func TestLandlockExecuteWithDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	dir := t.TempDir()
	sb := &LandlockSandbox{helperPath: writeFakeHelper(t, "exit 0")}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo", Dir: dir})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
}

func TestLandlockExecuteHelperStartError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper path semantics differ on Windows")
	}
	// A helper path that does not exist makes cmd.Run fail with a non-ExitError.
	sb := &LandlockSandbox{helperPath: filepath.Join(t.TempDir(), "missing-helper")}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo"})
	if err == nil {
		t.Fatal("expected a start error for a missing helper")
	}
	if result == nil {
		t.Fatal("Execute must still return a result on start error")
	}
}

// --- NoopSandbox execution paths ---

func TestNoopExecuteExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	result, err := NoopSandbox{}.Execute(context.Background(), &ExecRequest{
		Command: "/bin/sh", Args: []string{"-c", "exit 5"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode != 5 {
		t.Fatalf("ExitCode = %d, want 5", result.ExitCode)
	}
}

func TestNoopExecuteEnvAndDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	result, err := NoopSandbox{}.Execute(context.Background(), &ExecRequest{
		Command: "/bin/sh", Args: []string{"-c", "echo $NOOP_LIFECYCLE_VAR; pwd"},
		Dir: dir, Env: map[string]string{"NOOP_LIFECYCLE_VAR": "present"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(result.Stdout, "present") {
		t.Fatalf("env not applied: %q", result.Stdout)
	}
}

func TestNoopExecuteTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sleep fixture")
	}
	result, err := NoopSandbox{}.Execute(context.Background(), &ExecRequest{
		Command: "sleep", Args: []string{"5"}, Timeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode == 0 {
		t.Fatalf("expected non-zero exit on timeout, got %+v", result)
	}
}

func TestNoopExecuteStartError(t *testing.T) {
	result, err := NoopSandbox{}.Execute(context.Background(), &ExecRequest{Command: "no-such-command-xyz-987"})
	if err == nil {
		t.Fatal("expected a start error for a missing command")
	}
	if result == nil {
		t.Fatal("Execute must still return a result on start error")
	}
}

// --- AutoSelect provider failure fallbacks ---

type lifecycleCreateErrProvider struct{}

func (lifecycleCreateErrProvider) Name() string    { return "lifecycle-create-err" }
func (lifecycleCreateErrProvider) Priority() int   { return 200 }
func (lifecycleCreateErrProvider) Available() bool { return true }
func (lifecycleCreateErrProvider) Create(_ map[string]any) (Sandbox, error) {
	return nil, errors.New("create failed")
}

type lifecycleSetupErrSandbox struct{ NoopSandbox }

func (lifecycleSetupErrSandbox) Setup(_ context.Context, _ Policy) error { //nolint:gocritic // interface
	return errors.New("setup failed")
}

type lifecycleSetupErrProvider struct{}

func (lifecycleSetupErrProvider) Name() string    { return "lifecycle-setup-err" }
func (lifecycleSetupErrProvider) Priority() int   { return 190 }
func (lifecycleSetupErrProvider) Available() bool { return true }
func (lifecycleSetupErrProvider) Create(_ map[string]any) (Sandbox, error) {
	return lifecycleSetupErrSandbox{}, nil
}

// A8-3a: an available provider that fails Create or Setup must abort selection
// with its error. Falling through to the auto-registered noop sandbox would
// silently drop the confinement the caller asked for.
func TestAutoSelectFailsClosedOnCreateAndSetupFailures(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(lifecycleCreateErrProvider{})
	RegisterProvider(lifecycleSetupErrProvider{})
	RegisterProvider(noopProvider{})

	sb, err := AutoSelect(Policy{})
	if err == nil {
		t.Fatalf("AutoSelect must fail closed, got sandbox %q", sb.Type())
	}
	if !strings.Contains(err.Error(), "lifecycle-create-err") {
		t.Fatalf("error must name the highest-priority failing provider, got: %v", err)
	}
}

// --- strict_select edge paths ---

func TestAutoSelectStrictSkipsNilRegisteredProvider(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(nil)
	RegisterProvider(noopProvider{})

	sb, err := AutoSelectStrict(context.Background(), Policy{}, []string{"noop"})
	if err != nil {
		t.Fatalf("AutoSelectStrict: %v", err)
	}
	if sb.Type() != "noop" {
		t.Fatalf("got %q, want noop", sb.Type())
	}
}

func TestAutoSelectStrictCancelledContextBeforeCreate(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	RegisterProvider(noopProvider{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AutoSelectStrict(ctx, Policy{}, []string{"noop"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// cancelOnAvailableProvider cancels the context from inside Available, letting
// tests deterministically reach the context checks that surround Create and the
// selection loop in AutoSelectStrict.
type cancelOnAvailableProvider struct {
	cancel    context.CancelFunc
	available bool
}

func (cancelOnAvailableProvider) Name() string  { return "lifecycle-cancel-on-available" }
func (cancelOnAvailableProvider) Priority() int { return 100 }
func (p cancelOnAvailableProvider) Available() bool {
	p.cancel()
	return p.available
}
func (cancelOnAvailableProvider) Create(_ map[string]any) (Sandbox, error) {
	return NoopSandbox{}, nil
}

func TestAutoSelectStrictCancelledBetweenAvailableAndCreate(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	RegisterProvider(cancelOnAvailableProvider{cancel: cancel, available: true})

	if _, err := AutoSelectStrict(ctx, Policy{}, []string{"lifecycle-cancel-on-available"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after Available, got %v", err)
	}
}

func TestAutoSelectStrictCancelledAfterUnavailable(t *testing.T) {
	ResetProviders()
	defer func() {
		ResetProviders()
		RegisterProvider(noopProvider{})
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	RegisterProvider(cancelOnAvailableProvider{cancel: cancel, available: false})

	if _, err := AutoSelectStrict(ctx, Policy{}, []string{"lifecycle-cancel-on-available"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after the loop, got %v", err)
	}
}

// TestPathResolutionErrorsPropagate covers the canonicalPath error branches in
// seatbeltProfile, SeatbeltSandbox.Setup and LandlockSandbox.Execute.
// canonicalPath only fails when filepath.Abs cannot resolve a relative path,
// which happens when the process working directory is unavailable. The test
// unlinks a temporary working directory, exercises the relative-path error
// paths, then restores the original directory. It is sequential (no t.Parallel
// in this package) and POSIX-specific.
func TestPathResolutionErrorsPropagate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unlinking the working directory is POSIX-specific")
	}
	orig, err := os.Getwd()
	if err != nil {
		t.Skipf("cannot determine working directory: %v", err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Skipf("cannot chdir: %v", err)
	}
	if err := os.Remove(dir); err != nil {
		_ = os.Chdir(orig)
		t.Skipf("cannot unlink working directory: %v", err)
	}
	defer func() { _ = os.Chdir(orig) }()

	// Sanity: a relative path can no longer be resolved.
	if _, absErr := filepath.Abs("relative"); absErr == nil {
		t.Skip("working directory still resolvable; cannot exercise the error path")
	}

	if _, err := seatbeltProfile(Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{"relative-root"}},
	}); err == nil {
		t.Fatal("seatbeltProfile must propagate a writable-root resolution error")
	}

	if _, err := seatbeltProfile(Policy{
		FileSystem: FileSystemPolicy{Mode: FSReadOnly, DenyPaths: []string{"relative-deny"}},
	}); err == nil {
		t.Fatal("seatbeltProfile must propagate a deny-path resolution error")
	}

	sb := &SeatbeltSandbox{}
	if err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{"relative-root"}},
	}); err == nil {
		t.Fatal("Setup must propagate a profile resolution error")
	}

	if runtime.GOOS != "windows" {
		ls := &LandlockSandbox{
			helperPath: writeFakeHelper(t, "exit 0"),
			policy:     Policy{FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{"relative-root"}}},
		}
		if _, err := ls.Execute(context.Background(), &ExecRequest{Command: "echo"}); err == nil {
			t.Fatal("Execute must propagate a writable-root resolution error")
		}
	}
}
