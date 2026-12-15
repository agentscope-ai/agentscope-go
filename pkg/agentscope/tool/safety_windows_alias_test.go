//go:build windows

package tool

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDangerousPathWindowsExistingAliases(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".env")
	if err := os.WriteFile(target, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".ENV", ".env.", ".env ", ".env::$DATA"} {
		t.Run(name, func(t *testing.T) {
			alias := filepath.Join(dir, name)
			got, err := os.Stat(alias)
			if err != nil || !os.SameFile(want, got) {
				t.Skipf("alias unavailable on this filesystem: %v", err)
			}
			if dangerous, _ := CheckDangerousPath(alias); !dangerous {
				t.Errorf("existing alias %q bypassed dangerous-path check", name)
			}
		})
	}
}

func TestDangerousPathWindowsShortName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".gitconfig")
	if err := os.WriteFile(target, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("fsutil", "file", "setshortname", target, "GITCF~1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create short alias in fixture: %v: %s", err, output)
	}
	alias := filepath.Join(dir, "GITCF~1")
	longInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	shortInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(longInfo, shortInfo) {
		t.Fatalf("short alias does not address fixture: %v", err)
	}
	if dangerous, _ := CheckDangerousPath(alias); !dangerous {
		t.Fatal("short alias bypassed dangerous-path check")
	}
}

func TestDangerousPathWindowsShortDirectoryWithNewLeaf(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".ssh")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("fsutil", "file", "setshortname", target, "SSH~1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create short directory alias: %v: %s", err, output)
	}
	alias := filepath.Join(dir, "SSH~1", "not-created")
	if dangerous, _ := CheckDangerousPath(alias); !dangerous {
		t.Fatal("new leaf under short dangerous directory bypassed check")
	}
}

func TestDangerousPathWindowsShortNameWithoutTilde(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".gitconfig")
	if err := os.WriteFile(target, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("fsutil", "file", "setshortname", target, "ALIAS83")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create fixture short name: %v: %s", err, output)
	}
	longInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "ALIAS83")
	shortInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(longInfo, shortInfo) {
		t.Fatalf("short alias does not address fixture: %v", err)
	}
	if dangerous, _ := CheckDangerousPath(alias); !dangerous {
		t.Fatal("short alias without tilde bypassed dangerous-path check")
	}
	throughMissing := dir + `\missing\..\ALIAS83`
	if info, err := os.Stat(throughMissing); err == nil && os.SameFile(longInfo, info) {
		if dangerous, _ := CheckDangerousPath(throughMissing); !dangerous {
			t.Fatal("parent traversal bypassed alias check")
		}
	} else {
		t.Fatalf("expected Win32 to normalize fixture path: %v", err)
	}
}

func TestDangerousPathWindowsConservativeCases(t *testing.T) {
	for _, tc := range []struct {
		path      string
		dangerous bool
	}{
		{`C:\safe\notes.txt`, false},
		{`C:\safe\.ENV::$DATA`, true},
		{`\\server\share\.SSH. \config`, true},
		{`C:\missing\NOPE~1\file.txt`, true},
		{`\\?\C:\safe\notes.txt`, true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if got, _ := CheckDangerousPath(tc.path); got != tc.dangerous {
				t.Errorf("got %v, want %v", got, tc.dangerous)
			}
		})
	}
}

func TestDangerousPathWindowsCustomProtectedNames(t *testing.T) {
	files, dirs := DangerousFiles, DangerousDirectories
	t.Cleanup(func() { DangerousFiles, DangerousDirectories = files, dirs })
	DangerousFiles = append(append([]string(nil), files...), "SECRET.TXT")
	DangerousDirectories = append(append([]string(nil), dirs...), "Private")
	for _, path := range []string{`C:\safe\Secret.txt`, `C:\private\notes.txt`} {
		if dangerous, _ := CheckDangerousPath(path); !dangerous {
			t.Errorf("custom protected path was not detected: %s", path)
		}
	}
}
