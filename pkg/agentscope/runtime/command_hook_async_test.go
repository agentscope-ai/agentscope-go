package runtime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

func waitForHookCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

func TestCommandHookAsyncDoesNotBlockFire(t *testing.T) {
	skipWithoutPOSIXShell(t)
	marker := filepath.Join(t.TempDir(), "done")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "sleep 0.3; touch '" + marker + "'", Timeout: 5, Async: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatalf("async hook must not surface errors: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("On waited for the async command: %v", elapsed)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("async command must not have completed before On returned")
	}
	waitForHookCondition(t, 5*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
}

func TestCommandHookAsyncFailureNeverBlocks(t *testing.T) {
	skipWithoutPOSIXShell(t)
	manager := NewSessionHookManager()
	if err := RegisterCommandHooks(manager, map[string][]config.HookConfig{
		"pre_tool_use": {{Command: "exit 1", Timeout: 5, Async: true}},
	}); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 5; attempt++ {
		if err := manager.Fire(HookPreToolUse, map[string]any{"tool": "bash"}); err != nil {
			t.Fatalf("async pre_tool_use opted out of blocking, Fire must pass: %v", err)
		}
	}
}

func TestCommandHookAsyncOrderingIndependent(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	asyncMarker := filepath.Join(dir, "async")
	syncMarker := filepath.Join(dir, "sync")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "sleep 0.3; touch '" + asyncMarker + "'", Timeout: 5, Async: true},
		{Command: "touch '" + syncMarker + "'", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(syncMarker); err != nil {
		t.Fatalf("sync command after an async one must run before On returns: %v", err)
	}
	if _, err := os.Stat(asyncMarker); !os.IsNotExist(err) {
		t.Fatal("async command must still be in flight when On returns")
	}
	waitForHookCondition(t, 5*time.Second, func() bool {
		_, err := os.Stat(asyncMarker)
		return err == nil
	})
}

func TestCommandHookAsyncInFlightBounded(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	dones := filepath.Join(dir, "dones")
	gate := filepath.Join(dir, "gate")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "echo start >> '" + starts + "'; while [ ! -f '" + gate + "' ]; do sleep 0.02; done; echo done >> '" + dones + "'",
			Timeout: 10, Async: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := func(path string) int {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		count := 0
		for _, ch := range data {
			if ch == '\n' {
				count++
			}
		}
		return count
	}
	for attempt := 0; attempt < maxAsyncHookRuns+4; attempt++ {
		if err := hook.On(HookPostTurn, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitForHookCondition(t, 5*time.Second, func() bool { return lines(starts) == maxAsyncHookRuns })
	time.Sleep(150 * time.Millisecond)
	if count := lines(starts); count != maxAsyncHookRuns {
		t.Fatalf("in-flight runs = %d, want capped at %d (excess dropped)", count, maxAsyncHookRuns)
	}
	if err := os.WriteFile(gate, []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForHookCondition(t, 5*time.Second, func() bool { return lines(dones) == maxAsyncHookRuns })
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatal(err)
	}
	waitForHookCondition(t, 5*time.Second, func() bool { return lines(dones) == maxAsyncHookRuns+1 })
}

func TestCommandHookAsyncFeedsBreaker(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5, Async: true, FailureThreshold: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatal(err)
	}
	spec := hook.commands[0]
	waitForHookCondition(t, 5*time.Second, func() bool {
		spec.mu.Lock()
		defer spec.mu.Unlock()
		return spec.failures >= 1 && spec.asyncInFlight == 0
	})
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatalf("async failure must open the circuit fail-open: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if count := hookRunCount(t, counter); count != 1 {
		t.Fatalf("command ran %d times, want 1 (skipped while open)", count)
	}
}

// An async non-zero exit is a decision, not an infrastructure failure: it
// must not open the breaker either.
func TestCommandHookAsyncDecisionDoesNotOpenBreaker(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; exit 1", Timeout: 5, Async: true, FailureThreshold: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := hook.commands[0]
	for attempt := 0; attempt < 3; attempt++ {
		if err := hook.On(HookPostTurn, nil); err != nil {
			t.Fatal(err)
		}
		waitForHookCondition(t, 5*time.Second, func() bool {
			spec.mu.Lock()
			defer spec.mu.Unlock()
			return spec.asyncInFlight == 0
		})
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("async decisions must not open the breaker: %d runs, want 3", count)
	}
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.failures != 0 {
		t.Fatalf("async decisions must not feed the breaker: failures=%d", spec.failures)
	}
}
