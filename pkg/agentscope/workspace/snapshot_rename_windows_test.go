package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSnapshotRestoresReadOnlyFileWithHardLink(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	const name = "selected"
	if err := w.WriteFile(ctx, name, []byte("original")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := w.Snapshot(ctx, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(w.BasePath(), name)
	sibling := filepath.Join(w.BasePath(), "sibling")
	if err := os.WriteFile(target, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, sibling); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sibling, 0600) })
	if err := os.Chmod(target, 0400); err != nil {
		t.Fatal(err)
	}

	restored, err := w.Restore(ctx, snapshot)
	if err != nil || len(restored) != 1 || restored[0] != name {
		t.Fatalf("restore: %v %v", restored, err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "original" {
		t.Fatalf("selected file: %q %v", got, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm()&0200 == 0 {
		t.Fatalf("selected file should be writable: %v %v", info, err)
	}
	got, err = os.ReadFile(sibling)
	if err != nil || string(got) != "changed" {
		t.Fatalf("sibling: %q %v", got, err)
	}
	info, err = os.Stat(sibling)
	if err != nil || info.Mode().Perm()&0200 != 0 {
		t.Fatalf("sibling should stay read-only: %v %v", info, err)
	}
}

func TestSnapshotPreservesMissingCaseVariantsInSensitiveDirectory(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	parent := filepath.Join(w.BasePath(), "exact")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	flags := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
	err = windows.SetFileInformationByHandle(h, windows.FileCaseSensitiveInfo,
		(*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	_ = windows.CloseHandle(h)
	if err != nil {
		t.Skipf("cannot enable case sensitivity on this test directory: %v", err)
	}
	paths := []string{"exact/Report.txt", "exact/report.txt"}
	snap, err := w.Snapshot(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if err := w.WriteFile(ctx, path, []byte(path)); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := w.Diff(ctx, snap)
	if err != nil || len(changes) != 2 {
		t.Fatalf("diffing distinct files: %v, %v", changes, err)
	}
	if done, err := w.Restore(ctx, snap); err != nil || len(done) != 2 {
		t.Fatalf("restoring distinct files: %v, %v", done, err)
	}
}
