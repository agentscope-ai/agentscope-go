package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// TestA8DefaultPathShellWriteDenied is the A8-1 regression on the default reply
// path: WithSandboxPolicy must reject a Shell write exactly like a Bash write,
// and the file must never be created.
func TestA8DefaultPathShellWriteDenied(t *testing.T) {
	// Persistent shell sessions require a POSIX shell; NewShellManager fails on
	// Windows (cmd). The sandbox policy denies this Shell write BEFORE the tool
	// executes, so the manager is never used on Windows and a nil one is safe
	// there (a bypass regression would reach Execute and panic loudly). POSIX
	// keeps a real manager so the execute-and-stat regression signal is kept.
	var mgr *tool.ShellManager
	if runtime.GOOS != "windows" {
		var err error
		mgr, err = tool.NewShellManager()
		if err != nil {
			t.Fatalf("shell manager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
	}
	target := filepath.Join(t.TempDir(), "shell-pwned.txt")
	input, err := json.Marshal(map[string]any{"command": "echo pwned > " + target})
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{},
		WithToolkit(tool.NewToolkit(tool.ShellTool(mgr))),
		WithSandboxPolicy(&sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
			Process:    sandbox.ProcessPolicy{AllowExec: false},
			Network:    sandbox.NetworkPolicy{Mode: sandbox.NetDisabled},
		}),
	)
	tc := message.ToolCallBlock{
		Type: "tool_call", ID: "a8-shell", Name: "Shell",
		Input: string(input), State: message.ToolCallPending,
	}
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultError {
		t.Fatalf("expected policy denial for Shell write, got state=%v text=%q", outcome.state, outcome.text)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("policy-denied Shell write must not create the file (stat err=%v)", statErr)
	}
}

// TestA8DefaultPathUnknownToolFailClosed (evaluator P1-2): with a restrictive
// policy, a call naming a tool that is not registered must be rejected by the
// policy gate (fail-closed), not fall through to the generic not-found path.
func TestA8DefaultPathUnknownToolFailClosed(t *testing.T) {
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{},
		WithToolkit(tool.NewToolkit(tool.ReadTool())),
		WithSandboxPolicy(&sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
		}),
	)
	tc := message.ToolCallBlock{
		Type: "tool_call", ID: "a8-unknown", Name: "NoSuchTool",
		Input: `{}`, State: message.ToolCallPending,
	}
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultError || !strings.Contains(outcome.text, "sandbox policy") {
		t.Fatalf("unknown tool under restrictive policy must be policy-denied, got state=%v text=%q", outcome.state, outcome.text)
	}
}
