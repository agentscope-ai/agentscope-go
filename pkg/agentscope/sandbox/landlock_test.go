package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLandlockType(t *testing.T) {
	if got := (&LandlockSandbox{}).Type(); got != "landlock" {
		t.Fatalf("Type() = %q, want landlock", got)
	}
}

func TestLandlockUnavailableOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("platform-specific assertion for non-Linux hosts")
	}
	if (&LandlockSandbox{}).Available() {
		t.Fatalf("landlock must be unavailable on %s", runtime.GOOS)
	}
	if err := (&LandlockSandbox{}).Setup(context.Background(), Policy{}); err == nil {
		t.Fatal("Setup must fail on non-Linux hosts")
	}
}

// buildLandlockHelper compiles the helper binary for tests that exercise it.
func buildLandlockHelper(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH to build the landlock helper")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("cannot locate source directory")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file))))
	out := filepath.Join(t.TempDir(), LandlockHelperName)
	cmd := exec.Command(goBin, "build", "-o", out, "./internal/landlockexec")
	cmd.Dir = root
	if buildOut, buildErr := cmd.CombinedOutput(); buildErr != nil {
		t.Skipf("build landlock helper: %v\n%s", buildErr, buildOut)
	}
	return out
}

// TestLandlockHelperFailClosed verifies the helper refuses to run without a
// valid config, so it can never launch an unconfined command by accident. This
// runs on any Linux host, even without Landlock enabled in the kernel.
func TestLandlockHelperFailClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock helper is Linux-only")
	}
	helper := buildLandlockHelper(t)

	cases := []struct {
		name string
		env  []string
	}{
		{"no config", []string{}},
		{"invalid json", []string{LandlockConfigEnv + "=not-json"}},
		{"empty command", []string{LandlockConfigEnv + `={"command":""}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(helper)
			cmd.Env = tc.env
			err := cmd.Run()
			exitErr, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("expected exit error, got %v", err)
			}
			if exitErr.ExitCode() != 2 {
				t.Fatalf("exit = %d, want 2", exitErr.ExitCode())
			}
		})
	}
}

// TestLandlockConfinesWrites is the A8 light-backend acceptance on Linux. It
// skips unless the kernel supports Landlock and the helper can be built.
func TestLandlockConfinesWrites(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock is Linux-only")
	}
	if _, ok := LandlockABI(); !ok {
		t.Skip("landlock not supported by this kernel")
	}
	helper := buildLandlockHelper(t)

	allowedDir := t.TempDir()
	deniedDir := t.TempDir()
	sb := NewLandlockSandbox(helper)
	if err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{allowedDir}},
	}); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(allowedDir, "in.txt")
	outside := filepath.Join(deniedDir, "out.txt")
	script := "echo ok > " + shellQuote(inside) + "; echo no > " + shellQuote(outside) + "; true"
	result, err := sb.Execute(context.Background(), &ExecRequest{Command: "/bin/sh", Args: []string{"-c", script}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit = %d, stderr = %s", result.ExitCode, result.Stderr)
	}
	if data, readErr := os.ReadFile(inside); readErr != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("write inside writable root should succeed (data=%q err=%v)", data, readErr)
	}
	if _, statErr := os.Stat(outside); !os.IsNotExist(statErr) {
		t.Fatalf("write outside writable root must be confined (stat err=%v)", statErr)
	}
}
