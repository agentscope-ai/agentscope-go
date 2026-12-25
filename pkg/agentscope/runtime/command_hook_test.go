package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

func skipWithoutPOSIXShell(t *testing.T) {
	t.Helper()
	if goruntime.GOOS == "windows" {
		t.Skip("command hooks require a POSIX shell in these tests")
	}
}

func TestCommandHookReceivesPayload(t *testing.T) {
	skipWithoutPOSIXShell(t)
	path := filepath.Join(t.TempDir(), "payload.json")
	h, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "cat > '" + path + "'", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.On(HookPreToolUse, map[string]any{"tool": "bash", "input": "ls"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("stdin must be JSON: %v (%s)", err, data)
	}
	if got.Event != "pre_tool_use" {
		t.Errorf("event = %q, want pre_tool_use", got.Event)
	}
	if got.Payload["tool"] != "bash" || got.Payload["input"] != "ls" {
		t.Errorf("payload not forwarded: %v", got.Payload)
	}
}

func TestCommandHookNonZeroExitBlocks(t *testing.T) {
	skipWithoutPOSIXShell(t)
	h, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo boom >&2; exit 3", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = h.On(HookPreToolUse, map[string]any{})
	if err == nil {
		t.Fatal("non-zero exit must return an error so Fire can block")
	}
	if !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("error must surface stderr and exit status, got %v", err)
	}
}

func TestCommandHookSuccess(t *testing.T) {
	skipWithoutPOSIXShell(t)
	h, err := NewCommandHook(HookPostTurn, []config.HookConfig{{Command: "exit 0", Timeout: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.On(HookPostTurn, nil); err != nil {
		t.Fatalf("exit 0 must succeed: %v", err)
	}
}

func TestCommandHookTimeoutIsolated(t *testing.T) {
	skipWithoutPOSIXShell(t)
	// "sleep 5 & wait" forces the shell to fork a child that inherits stdout,
	// so a timeout must kill the whole process group (not just the shell) or
	// the child holds the output pipe open and blocks the caller.
	h, err := NewCommandHook(HookPreTurn, []config.HookConfig{{Command: "sleep 5 & wait", Timeout: 1}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = h.On(HookPreTurn, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a timed-out command must return an error")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout must kill the command promptly, took %v", elapsed)
	}
}

func TestCommandHookDefaultTimeoutFastCommand(t *testing.T) {
	skipWithoutPOSIXShell(t)
	h, err := NewCommandHook(HookSessionStart, []config.HookConfig{{Command: "exit 0"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.On(HookSessionStart, nil); err != nil {
		t.Fatalf("unset timeout must default and run a fast command: %v", err)
	}
}

func TestCommandHookStopsAtFirstFailure(t *testing.T) {
	skipWithoutPOSIXShell(t)
	marker := filepath.Join(t.TempDir(), "ran")
	h, err := NewCommandHook(HookPreTurn, []config.HookConfig{
		{Command: "touch '" + marker + "'", Timeout: 5},
		{Command: "exit 1", Timeout: 5},
		{Command: "touch '" + marker + ".second'", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.On(HookPreTurn, nil); err == nil {
		t.Fatal("second command failure must surface")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("first command must have run: %v", err)
	}
	if _, err := os.Stat(marker + ".second"); !os.IsNotExist(err) {
		t.Fatal("commands after the first failure must not run")
	}
}

func TestCommandHookEmptyCommand(t *testing.T) {
	if _, err := NewCommandHook(HookPreTurn, []config.HookConfig{{Command: "  "}}); err == nil {
		t.Fatal("empty command must error")
	}
}

func TestNewCommandHooksUnknownEvent(t *testing.T) {
	_, err := NewCommandHooks(map[string][]config.HookConfig{
		"not_an_event": {{Command: "exit 0"}},
	})
	if err == nil {
		t.Fatal("unknown event name must error")
	}
}

func TestNewCommandHooksSkipsEmpty(t *testing.T) {
	hs, err := NewCommandHooks(map[string][]config.HookConfig{"pre_turn": {}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 0 {
		t.Fatalf("empty command list must be skipped, got %d hooks", len(hs))
	}
}

func TestNewCommandHooksMapsEvents(t *testing.T) {
	hs, err := NewCommandHooks(map[string][]config.HookConfig{
		"pre_turn":      {{Command: "exit 0"}},
		"session_start": {{Command: "exit 0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 2 {
		t.Fatalf("expected 2 hooks, got %d", len(hs))
	}
	seen := map[SessionHookEvent]bool{}
	for _, h := range hs {
		for _, e := range h.Events() {
			seen[e] = true
		}
	}
	if !seen[HookPreTurn] || !seen[HookSessionStart] {
		t.Fatalf("events not mapped: %v", seen)
	}
}

func TestRegisterCommandHooksBlocking(t *testing.T) {
	skipWithoutPOSIXShell(t)
	m := NewSessionHookManager()
	err := RegisterCommandHooks(m, map[string][]config.HookConfig{
		"pre_tool_use": {{Command: "exit 1", Timeout: 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fire(HookPreToolUse, map[string]any{"tool": "bash"}); err == nil {
		t.Fatal("a failing pre_tool_use hook must block via Fire")
	}

	ok := NewSessionHookManager()
	if err := RegisterCommandHooks(ok, map[string][]config.HookConfig{
		"pre_tool_use": {{Command: "exit 0", Timeout: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ok.Fire(HookPreToolUse, map[string]any{}); err != nil {
		t.Fatalf("a passing hook must not block: %v", err)
	}
}

func TestRegisterCommandHooksNilManager(t *testing.T) {
	if err := RegisterCommandHooks(nil, nil); err == nil {
		t.Fatal("nil manager must error")
	}
}

func TestCommandHookEnvExposure(t *testing.T) {
	skipWithoutPOSIXShell(t)
	path := filepath.Join(t.TempDir(), "env.txt")
	h, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "printf 'EVENT=%s\\nPAYLOAD=%s\\n' \"$AGENTSCOPE_HOOK_EVENT\" \"$AGENTSCOPE_HOOK_PAYLOAD\" > '" + path + "'", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.On(HookPreToolUse, map[string]any{"tool": "bash"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "EVENT=pre_tool_use") {
		t.Fatalf("AGENTSCOPE_HOOK_EVENT must be the event name, got %q", text)
	}
	if !strings.Contains(text, "PAYLOAD={") || !strings.Contains(text, `"tool":"bash"`) {
		t.Fatalf("AGENTSCOPE_HOOK_PAYLOAD must carry the JSON envelope, got %q", text)
	}
}
