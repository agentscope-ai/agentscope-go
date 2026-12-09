//go:build windows

package tool

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/platform"
)

// On Windows the cmd read-only table must also reject tree write flags
// (board #239 item 1); plain tree stays read-only.
func TestWindowsReadOnlyTreeFlags(t *testing.T) {
	for _, cmd := range []string{"tree -o out.txt", "tree -ao out.txt", "tree --output=out.txt"} {
		if checkWindowsReadOnly(cmd, platform.ShellCmd) {
			t.Errorf("checkWindowsReadOnly(%q) = true, want false", cmd)
		}
	}
	if !checkWindowsReadOnly("tree C:\\some\\dir", platform.ShellCmd) {
		t.Error("plain tree should stay read-only on cmd")
	}
}
