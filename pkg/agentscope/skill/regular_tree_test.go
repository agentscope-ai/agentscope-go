package skill

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestCheckRegularTree(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "SKILL.md"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckRegularTree(root); err != nil {
		t.Fatalf("regular tree rejected: %v", err)
	}

	outside := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "sub", "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := CheckRegularTree(root); err == nil {
		t.Fatal("interior symlink should be rejected")
	}

	linkedRoot := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(root, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if err := CheckRegularTree(linkedRoot); err == nil {
		t.Fatal("symlinked root should be rejected")
	}
}

func TestCheckRegularTree_IrregularEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fifo not available on windows")
	}
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckRegularTree(root); err == nil {
		t.Fatal("fifo should be rejected")
	}
}

func TestStore_RemoveDirIdentity(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")
	writeSkillDir(t, partition, "dir-a", "shared-name", "body a")
	writeSkillDir(t, partition, "dir-b", "shared-name", "body b")

	if err := store.RemoveDir("agent-1", "dir-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(partition, "dir-a")); !os.IsNotExist(err) {
		t.Fatal("dir-a should be removed")
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Markdown != "body b" {
		t.Fatalf("identity removal hit the wrong directory: %+v", skills)
	}
}

func TestStore_RemoveDirGuards(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")

	for _, name := range []string{"", "..", ".hidden", "a/b", "a\\b"} {
		if err := store.RemoveDir("agent-1", name); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("name %q: want ErrInvalidInput, got %v", name, err)
		}
	}
	if err := store.RemoveDir("agent-1", "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing dir: want ErrNotFound, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(partition, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveDir("agent-1", "file.txt"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("non-directory: want ErrInvalidInput, got %v", err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(partition, "link")); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveDir("agent-1", "link"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("symlink: want ErrInvalidInput, got %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("symlink target must not be touched")
	}
}
