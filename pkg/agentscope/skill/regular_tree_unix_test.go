//go:build !windows

package skill

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestCheckRegularTree_IrregularEntry(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckRegularTree(root); err == nil {
		t.Fatal("fifo should be rejected")
	}
}
