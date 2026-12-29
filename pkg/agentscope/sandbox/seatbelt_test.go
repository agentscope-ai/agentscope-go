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

func TestSeatbeltType(t *testing.T) {
	if got := (&SeatbeltSandbox{}).Type(); got != "seatbelt" {
		t.Fatalf("Type() = %q, want seatbelt", got)
	}
}

func TestSeatbeltProfileReadOnly(t *testing.T) {
	profile, err := seatbeltProfile(Policy{FileSystem: FileSystemPolicy{Mode: FSReadOnly}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "(deny file-write* (subpath \"/\"))") {
		t.Fatalf("read-only profile must deny writes: %s", profile)
	}
	if strings.Contains(profile, "(allow file-write* (subpath") {
		t.Fatalf("read-only profile must not allow writable roots: %s", profile)
	}
}

func TestSeatbeltProfileWorkspaceOnly(t *testing.T) {
	dir := t.TempDir()
	profile, err := seatbeltProfile(Policy{
		FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly, WritableRoots: []string{dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	canon, err := canonicalPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "(allow file-write* (subpath "+sbplQuote(canon)+"))") {
		t.Fatalf("profile must allow the canonical writable root %q: %s", canon, profile)
	}
}

func TestSeatbeltProfileNetDisabled(t *testing.T) {
	profile, err := seatbeltProfile(Policy{Network: NetworkPolicy{Mode: NetDisabled}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "(deny network*)") {
		t.Fatalf("NetDisabled profile must deny network: %s", profile)
	}
}

func TestSBPLQuoteEscapes(t *testing.T) {
	got := sbplQuote(`/tmp/a"b\c`)
	want := `"/tmp/a\"b\\c"`
	if got != want {
		t.Fatalf("sbplQuote = %s, want %s", got, want)
	}
}

func TestSeatbeltAvailableMatchesPlatform(t *testing.T) {
	available := (&SeatbeltSandbox{}).Available()
	if runtime.GOOS != "darwin" && available {
		t.Fatalf("seatbelt must be unavailable on %s", runtime.GOOS)
	}
	if runtime.GOOS == "darwin" {
		_, err := exec.LookPath("sandbox-exec")
		if available != (err == nil) {
			t.Fatalf("Available() = %v, but sandbox-exec lookup err = %v", available, err)
		}
	}
}

// TestSeatbeltConfinesWrites is the A8 light-backend acceptance on macOS: a
// filesystem-only profile confines writes to the writable root. It skips where
// sandbox-exec is unavailable.
func TestSeatbeltConfinesWrites(t *testing.T) {
	sb := &SeatbeltSandbox{}
	if !sb.Available() {
		t.Skip("sandbox-exec not available on this host")
	}
	allowedDir := t.TempDir()
	deniedDir := t.TempDir()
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

func TestSeatbeltReadOnlyDeniesWrites(t *testing.T) {
	sb := &SeatbeltSandbox{}
	if !sb.Available() {
		t.Skip("sandbox-exec not available on this host")
	}
	dir := t.TempDir()
	if err := sb.Setup(context.Background(), Policy{FileSystem: FileSystemPolicy{Mode: FSReadOnly}}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "out.txt")
	script := "echo no > " + shellQuote(target) + "; true"
	if _, err := sb.Execute(context.Background(), &ExecRequest{Command: "/bin/sh", Args: []string{"-c", script}}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("read-only profile must deny writes (stat err=%v)", statErr)
	}
}

// shellQuote renders a path as a single-quoted POSIX shell word.
func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
