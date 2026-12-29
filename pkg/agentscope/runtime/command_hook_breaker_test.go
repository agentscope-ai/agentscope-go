package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

type fakeHookClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *fakeHookClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeHookClock) Advance(delta time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(delta)
	clock.mu.Unlock()
}

func newFakeHookClock() *fakeHookClock {
	return &fakeHookClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func hookRunCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "run")
}

func TestCommandHookBreakerOpensAfterThreshold(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("failure %d must surface while the circuit is closed", attempt+1)
		}
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("after 3 consecutive failures the circuit must skip fail-open, got %v", err)
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("command ran %d times, want 3 (skipped while open)", count)
	}
}

func TestCommandHookBreakerHalfOpenRecovers(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	heal := filepath.Join(dir, "heal")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; [ -f '" + heal + "' ] && exit 0; kill -9 $$", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeHookClock()
	hook.now = clock.Now

	for attempt := 0; attempt < 3; attempt++ {
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("failure %d must surface", attempt+1)
		}
	}
	clock.Advance(29 * time.Second)
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("within cooldown the command must be skipped, got %v", err)
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("command ran %d times during cooldown, want 3", count)
	}

	clock.Advance(2 * time.Second)
	if err := os.WriteFile(heal, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("half-open probe must run and succeed: %v", err)
	}
	if count := hookRunCount(t, counter); count != 4 {
		t.Fatalf("probe did not run: %d runs, want 4", count)
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("circuit must be closed after a successful probe: %v", err)
	}
	if count := hookRunCount(t, counter); count != 5 {
		t.Fatalf("closed circuit must run normally: %d runs, want 5", count)
	}
}

func TestCommandHookBreakerHalfOpenFailureReopens(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPreTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5, FailureThreshold: 1, Cooldown: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeHookClock()
	hook.now = clock.Now

	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("first failure must surface with threshold 1")
	}
	clock.Advance(10 * time.Second)
	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("half-open probe must surface its failure")
	}
	clock.Advance(9 * time.Second)
	if err := hook.On(HookPreTurn, nil); err != nil {
		t.Fatalf("failed probe must re-open the circuit for a fresh cooldown: %v", err)
	}
	if count := hookRunCount(t, counter); count != 2 {
		t.Fatalf("command ran %d times, want 2 (skipped after re-open)", count)
	}
	clock.Advance(1 * time.Second)
	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("after the fresh cooldown a new probe must run")
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("second probe did not run: %d runs, want 3", count)
	}
}

func TestCommandHookBreakerSuccessResetsFailures(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	heal := filepath.Join(dir, "heal")
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; [ -f '" + heal + "' ] && exit 0; kill -9 $$", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := hook.On(HookPostTurn, nil); err == nil {
			t.Fatalf("failure %d must surface", attempt+1)
		}
	}
	if err := os.WriteFile(heal, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatalf("success must reset the failure count: %v", err)
	}
	if err := os.Remove(heal); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := hook.On(HookPostTurn, nil); err == nil {
			t.Fatalf("post-reset failure %d must surface (count restarted)", attempt+1)
		}
	}
	if count := hookRunCount(t, counter); count != 5 {
		t.Fatalf("command ran %d times, want 5 (no skip before 3 consecutive)", count)
	}
	if err := hook.On(HookPostTurn, nil); err == nil {
		t.Fatal("third consecutive failure must surface and open the circuit")
	}
	if err := hook.On(HookPostTurn, nil); err != nil {
		t.Fatalf("circuit must now skip fail-open: %v", err)
	}
	if count := hookRunCount(t, counter); count != 6 {
		t.Fatalf("command ran %d times, want 6", count)
	}
}

func TestCommandHookBreakerDisabled(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5, FailureThreshold: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 5; attempt++ {
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("failure %d must keep surfacing with the breaker disabled", attempt+1)
		}
	}
	if count := hookRunCount(t, counter); count != 5 {
		t.Fatalf("command ran %d times, want 5 (never skipped)", count)
	}
}

func TestCommandHookBreakerConfigurableThresholdCooldown(t *testing.T) {
	skipWithoutPOSIXShell(t)
	counter := filepath.Join(t.TempDir(), "runs")
	hook, err := NewCommandHook(HookPreTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5, FailureThreshold: 2, Cooldown: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeHookClock()
	hook.now = clock.Now

	for attempt := 0; attempt < 2; attempt++ {
		if err := hook.On(HookPreTurn, nil); err == nil {
			t.Fatalf("failure %d must surface with threshold 2", attempt+1)
		}
	}
	if err := hook.On(HookPreTurn, nil); err != nil {
		t.Fatalf("threshold 2 must open after two failures: %v", err)
	}
	clock.Advance(5 * time.Second)
	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("cooldown 5s must admit a probe at exactly +5s")
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("command ran %d times, want 3", count)
	}
}

func TestCommandHookBreakerSkipsOnlyFailingCommand(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	healthy := filepath.Join(dir, "healthy")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; kill -9 $$", Timeout: 5},
		{Command: "touch '" + healthy + "'", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("failure %d must surface", attempt+1)
		}
	}
	if _, err := os.Stat(healthy); !os.IsNotExist(err) {
		t.Fatal("healthy command must not run while the first command fails closed")
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("open circuit must let the chain continue: %v", err)
	}
	if _, err := os.Stat(healthy); err != nil {
		t.Fatalf("healthy command must run once the failing one is skipped: %v", err)
	}
}

func TestCommandHookBreakerHalfOpenSingleProbe(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	gate := filepath.Join(dir, "gate")
	if err := os.WriteFile(gate, []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}
	hook, err := NewCommandHook(HookPreTurn, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; while [ ! -f '" + gate + "' ]; do sleep 0.02; done; kill -9 $$",
			Timeout: 10, FailureThreshold: 1, Cooldown: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeHookClock()
	hook.now = clock.Now
	spec := hook.commands[0]
	probing := func() bool {
		spec.mu.Lock()
		defer spec.mu.Unlock()
		return spec.probing
	}

	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("first failure must open the circuit")
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Second)

	probeDone := make(chan error, 1)
	go func() { probeDone <- hook.On(HookPreTurn, nil) }()
	waitForHookCondition(t, 5*time.Second, func() bool {
		return probing() && hookRunCount(t, counter) == 2
	})

	clock.Advance(100 * time.Second)
	if err := hook.On(HookPreTurn, nil); err != nil {
		t.Fatalf("a second probe must be skipped while one is in flight: %v", err)
	}
	if count := hookRunCount(t, counter); count != 2 {
		t.Fatalf("concurrent probe ran: %d runs, want 2", count)
	}

	if err := os.WriteFile(gate, []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-probeDone; err == nil {
		t.Fatal("the in-flight probe must surface its failure")
	}
	if probing() {
		t.Fatal("probe flag must clear after the probe completes")
	}
	clock.Advance(2 * time.Second)
	if err := hook.On(HookPreTurn, nil); err == nil {
		t.Fatal("after the probe failed a fresh cooldown must admit a new probe")
	}
	if count := hookRunCount(t, counter); count != 3 {
		t.Fatalf("new probe did not run: %d runs, want 3", count)
	}
}

func TestCommandHookBreakerConcurrentFailures(t *testing.T) {
	skipWithoutPOSIXShell(t)
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "kill -9 $$", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt < 25; attempt++ {
				_ = hook.On(HookPreToolUse, nil)
			}
		}()
	}
	wg.Wait()
	spec := hook.commands[0]
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.failures != defaultHookFailureThreshold {
		t.Fatalf("failures = %d, want clamped at %d", spec.failures, defaultHookFailureThreshold)
	}
	if spec.openedAt.IsZero() {
		t.Fatal("circuit must be open after concurrent failures")
	}
}

func TestCommandHookBreakerConcurrentSuccesses(t *testing.T) {
	skipWithoutPOSIXShell(t)
	hook, err := NewCommandHook(HookPostTurn, []config.HookConfig{
		{Command: "exit 0", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt < 25; attempt++ {
				if err := hook.On(HookPostTurn, nil); err != nil {
					t.Errorf("success must never be skipped: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	spec := hook.commands[0]
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.failures != 0 || spec.probing {
		t.Fatalf("healthy command state corrupted: failures=%d probing=%v", spec.failures, spec.probing)
	}
}

// Regression (PR #323 review): a non-zero exit is a decision, not an
// infrastructure failure. The old breaker counted denials as failures and
// skipped the guard fail-open after 3, so a model retrying a blocked call got
// past a denying pre_turn/pre_tool_use hook within one turn. A denying guard
// must keep blocking no matter how often it denies.
func TestCommandHookGuardDenialsNeverOpenBreaker(t *testing.T) {
	skipWithoutPOSIXShell(t)
	for _, event := range []SessionHookEvent{HookPreToolUse, HookPreTurn} {
		t.Run(event.String(), func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "runs")
			hook, err := NewCommandHook(event, []config.HookConfig{
				{Command: "echo run >> '" + counter + "'; exit 1", Timeout: 5},
			})
			if err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 8; attempt++ {
				if err := hook.On(event, nil); err == nil {
					t.Fatalf("denial %d must keep blocking (the breaker must never skip a denying guard)", attempt)
				}
			}
			if count := hookRunCount(t, counter); count != 8 {
				t.Fatalf("guard ran %d times, want 8 (never skipped)", count)
			}
			spec := hook.commands[0]
			spec.mu.Lock()
			defer spec.mu.Unlock()
			if spec.failures != 0 || !spec.openedAt.IsZero() {
				t.Fatalf("denials must not feed the breaker: failures=%d openedAt=%v", spec.failures, spec.openedAt)
			}
		})
	}
}

// A missing command exits non-zero through the shell (127): that is a
// decision too, so it keeps blocking instead of tripping the breaker.
func TestCommandHookMissingCommandKeepsBlocking(t *testing.T) {
	skipWithoutPOSIXShell(t)
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "agentscope-no-such-command-323", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 6; attempt++ {
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("a missing command must keep blocking on call %d", attempt)
		}
	}
}

// A decision between infrastructure failures resets the consecutive-failure
// count: the command demonstrably still runs, so the circuit stays closed.
func TestCommandHookDecisionResetsInfraFailures(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	deny := filepath.Join(dir, "deny")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; [ -f '" + deny + "' ] && exit 1; kill -9 $$", Timeout: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for cycle := 0; cycle < 2; cycle++ {
		if err := os.Remove(deny); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			if err := hook.On(HookPreToolUse, nil); err == nil {
				t.Fatalf("cycle %d: infrastructure failure %d must surface", cycle, attempt+1)
			}
		}
		if err := os.WriteFile(deny, []byte("deny"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := hook.On(HookPreToolUse, nil); err == nil {
			t.Fatalf("cycle %d: the denial must surface, not be skipped", cycle)
		}
	}
	if count := hookRunCount(t, counter); count != 6 {
		t.Fatalf("command ran %d times, want 6 (never skipped)", count)
	}
	spec := hook.commands[0]
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.failures != 0 {
		t.Fatalf("a completed decision must reset the failure count, got %d", spec.failures)
	}
}

// A timeout says nothing about the call: it is an infrastructure failure and
// must still trip the breaker, so the guard fix does not disable the breaker.
func TestCommandHookBreakerTimeoutTrips(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	counter := filepath.Join(dir, "runs")
	heal := filepath.Join(dir, "heal")
	hook, err := NewCommandHook(HookPreToolUse, []config.HookConfig{
		{Command: "echo run >> '" + counter + "'; [ -f '" + heal + "' ] && exit 0; sleep 5",
			Timeout: 1, FailureThreshold: 1, Cooldown: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeHookClock()
	hook.now = clock.Now
	if err := hook.On(HookPreToolUse, nil); err == nil {
		t.Fatal("a timed-out run must surface its failure")
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("one timeout must open the circuit at threshold 1, got %v", err)
	}
	if count := hookRunCount(t, counter); count != 1 {
		t.Fatalf("command ran %d times, want 1 (skipped while open)", count)
	}
	clock.Advance(10 * time.Second)
	if err := os.WriteFile(heal, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hook.On(HookPreToolUse, nil); err != nil {
		t.Fatalf("the half-open probe must run and recover: %v", err)
	}
	if count := hookRunCount(t, counter); count != 2 {
		t.Fatalf("probe did not run: %d runs, want 2", count)
	}
}
