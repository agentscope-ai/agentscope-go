package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSeatbeltProviderMetadata(t *testing.T) {
	p := seatbeltProvider{}
	if p.Name() != "seatbelt" {
		t.Fatalf("Name = %q", p.Name())
	}
	if p.Priority() <= 0 {
		t.Fatalf("Priority = %d, want > 0", p.Priority())
	}
	sb, err := p.Create(nil)
	if err != nil || sb.Type() != "seatbelt" {
		t.Fatalf("Create = %v, %v", sb, err)
	}
	if p.Available() != sb.Available() {
		t.Fatal("provider Available must match sandbox Available")
	}
}

func TestLandlockProviderMetadata(t *testing.T) {
	p := landlockProvider{}
	if p.Name() != "landlock" {
		t.Fatalf("Name = %q", p.Name())
	}
	if p.Priority() <= 0 {
		t.Fatalf("Priority = %d, want > 0", p.Priority())
	}
	sb, err := p.Create(nil)
	if err != nil || sb.Type() != "landlock" {
		t.Fatalf("Create = %v, %v", sb, err)
	}
	if p.Available() != sb.Available() {
		t.Fatal("provider Available must match sandbox Available")
	}
}

func TestLandlockConstructorAndTeardown(t *testing.T) {
	sb := NewLandlockSandbox("/nonexistent/helper")
	if sb.Type() != "landlock" {
		t.Fatalf("Type = %q", sb.Type())
	}
	if err := sb.Teardown(context.Background()); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, ok := LandlockABI(); runtime.GOOS != "linux" && ok {
		t.Fatal("LandlockABI must be unavailable off Linux")
	}
}

func TestLandlockResolveHelper(t *testing.T) {
	sb := NewLandlockSandbox("")
	if _, err := sb.resolveHelper(); err == nil {
		t.Fatal("expected error when the helper is absent")
	}
	if runtime.GOOS == "windows" {
		t.Skip("executable-bit semantics differ on Windows")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "fake-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sb = NewLandlockSandbox(helper)
	resolved, err := sb.resolveHelper()
	if err != nil || resolved != helper {
		t.Fatalf("resolveHelper = %q, %v", resolved, err)
	}
}

func TestLandlockExecuteGuards(t *testing.T) {
	sb := &LandlockSandbox{}
	if _, err := sb.Execute(context.Background(), &ExecRequest{Command: "true"}); err == nil {
		t.Fatal("expected not-set-up error")
	}
	sb = NewLandlockSandbox("helper")
	if _, err := sb.Execute(context.Background(), nil); err == nil {
		t.Fatal("expected nil-request error")
	}
}

// TestLandlockExecuteBuildsConfig exercises the parent-side config generation
// with a fake helper that echoes the config, so it runs on any Unix host even
// without Landlock in the kernel. Confinement itself is the helper's job and is
// covered by the Linux-only acceptance test.
func TestLandlockExecuteBuildsConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "fake-helper")
	script := "#!/bin/sh\nprintf '%s' \"$" + LandlockConfigEnv + "\"\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(dir, "work")
	if err := os.MkdirAll(writable, 0o755); err != nil {
		t.Fatal(err)
	}
	sb := &LandlockSandbox{
		helperPath: helper,
		policy: Policy{
			FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{writable}},
			Network:    NetworkPolicy{Mode: NetDisabled},
		},
	}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo", Args: []string{"hi"}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(result.Stdout, `"block_tcp":true`) {
		t.Fatalf("config missing block_tcp: %s", result.Stdout)
	}
	if !strings.Contains(result.Stdout, `"args":["hi"]`) {
		t.Fatalf("config missing args: %s", result.Stdout)
	}
	if !strings.Contains(result.Stdout, "work") {
		t.Fatalf("config missing writable root: %s", result.Stdout)
	}
}

func TestSeatbeltExecuteGuards(t *testing.T) {
	sb := &SeatbeltSandbox{}
	if _, err := sb.Execute(context.Background(), nil); err == nil {
		t.Fatal("expected nil-request error")
	}
	if _, err := sb.Execute(context.Background(), &ExecRequest{Command: "true"}); err == nil {
		t.Fatal("expected not-set-up error")
	}
	if err := sb.Teardown(context.Background()); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
}

func TestSeatbeltProfileFullAccessAndDenyPaths(t *testing.T) {
	full, err := seatbeltProfile(Policy{FileSystem: FileSystemPolicy{Mode: FSFullAccess}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(full, "deny file-write*") {
		t.Fatalf("full access must not deny writes: %s", full)
	}
	dir := t.TempDir()
	deny := filepath.Join(dir, "secret")
	profile, err := seatbeltProfile(Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{dir}, DenyPaths: []string{deny}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "(deny file-read* (subpath") {
		t.Fatalf("deny path must deny reads: %s", profile)
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{"A=1", "B=2"}
	merged := mergeEnv(base, map[string]string{"B": "two", "C": "3"})
	want := map[string]string{"A": "1", "B": "two", "C": "3"}
	got := make(map[string]string)
	for _, entry := range merged {
		parts := strings.SplitN(entry, "=", 2)
		got[parts[0]] = parts[1]
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("merged[%s] = %q, want %q (all=%v)", key, got[key], value, merged)
		}
	}
	if len(merged) != 3 {
		t.Fatalf("merged has %d entries, want 3: %v", len(merged), merged)
	}
}

func TestCanonicalPath(t *testing.T) {
	dir := t.TempDir()
	canon, err := canonicalPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(canon) {
		t.Fatalf("canonical path not absolute: %q", canon)
	}
	// A not-yet-existing child resolves via its existing ancestor.
	child := filepath.Join(dir, "missing", "leaf")
	canonChild, err := canonicalPath(child)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(canonChild, filepath.Join("missing", "leaf")) {
		t.Fatalf("canonical child lost its tail: %q", canonChild)
	}
	if !strings.HasPrefix(canonChild, canon) {
		t.Fatalf("canonical child %q not under canonical parent %q", canonChild, canon)
	}
}

func writeFakeHelper(t *testing.T, script string) string {
	t.Helper()
	helper := filepath.Join(t.TempDir(), "fake-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return helper
}

func TestLandlockExecuteCommandNotFound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	sb := &LandlockSandbox{helperPath: writeFakeHelper(t, "exit 0")}
	if _, err := sb.Execute(context.Background(), &ExecRequest{Command: "no-such-binary-xyz-123"}); err == nil {
		t.Fatal("expected command-resolution error")
	}
}

func TestLandlockExecuteHelperExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	sb := &LandlockSandbox{helperPath: writeFakeHelper(t, "exit 7")}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode != 7 {
		t.Fatalf("ExitCode = %d, want 7", result.ExitCode)
	}
}

func TestLandlockExecuteTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	sb := &LandlockSandbox{helperPath: writeFakeHelper(t, "sleep 5")}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo", Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode == 0 {
		t.Fatalf("expected non-zero exit on timeout, got %+v", result)
	}
}

func TestSeatbeltExitCodeAndEnv(t *testing.T) {
	sb := &SeatbeltSandbox{}
	if !sb.Available() {
		t.Skip("sandbox-exec not available on this host")
	}
	dir := t.TempDir()
	if err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{dir}},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := sb.Execute(context.Background(), &ExecRequest{
		Command: "/bin/sh", Args: []string{"-c", "echo $SB_TEST_VAR; exit 3"},
		Dir: dir, Env: map[string]string{"SB_TEST_VAR": "hello-env"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode != 3 {
		t.Fatalf("ExitCode = %d, want 3", result.ExitCode)
	}
	if !strings.Contains(result.Stdout, "hello-env") {
		t.Fatalf("env not passed through: %q", result.Stdout)
	}
}

func TestLandlockExecutePolicyTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helper script requires a Unix shell")
	}
	sb := &LandlockSandbox{
		helperPath: writeFakeHelper(t, "exit 0"),
		policy:     Policy{Resources: ResourcePolicy{TimeoutSec: 5}},
	}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "echo"})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
}

func TestSeatbeltPolicyTimeout(t *testing.T) {
	sb := &SeatbeltSandbox{}
	if !sb.Available() {
		t.Skip("sandbox-exec not available on this host")
	}
	if err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSFullAccess},
		Resources:  ResourcePolicy{TimeoutSec: 5},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "/bin/sh", Args: []string{"-c", "true"}})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
}
