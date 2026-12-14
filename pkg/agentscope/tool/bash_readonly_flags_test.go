package tool

import (
	"runtime"
	"testing"
)

// Name-only read-only commands must not be auto-allowed when a flag writes a
// file or runs a subprocess (board #239 item 1, upstream Python #3765).
func TestIsReadOnlyCommandRejectsWriteExecuteFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash classification semantics; the cmd path is tracked separately")
	}
	notReadOnly := []string{
		"rg --pre evil pattern",
		"rg --pre=evil pattern",
		"tree -o out.txt",
		"tree -oout.txt",
		"tree --output=out.txt",
		"tree -ao out.txt /tmp",
		"tree -do out.txt /tmp",
		"tree -Ho out.txt /tmp",
		"cat x | rg --pre evil p",
		`rg --pre="$PWD/hook" x`,
		`tree -o"$OUT" .`,
		`X='--pre=/tmp/hook'; rg $X x`,
	}
	for _, cmd := range notReadOnly {
		if IsReadOnlyCommand(cmd) {
			t.Errorf("IsReadOnlyCommand(%q) = true, want false (write/execute flag)", cmd)
		}
	}
	readOnly := []string{
		"rg pattern",
		"rg --files",
		"tree /some/dir",
		"tree -L 2",
		"tree -a -d",
		"tree -L2 -f",
		"rg 'foo'",
		"cat x | rg pattern",
		"git status",
	}
	for _, cmd := range readOnly {
		if !IsReadOnlyCommand(cmd) {
			t.Errorf("IsReadOnlyCommand(%q) = false, want true", cmd)
		}
	}
}
