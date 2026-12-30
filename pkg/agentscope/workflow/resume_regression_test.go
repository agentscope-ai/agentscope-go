package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/runtime"
)

// stepsJSON renders the stored checkpoints for failure messages regardless of
// the checkpoint representation.
func stepsJSON(t *testing.T, steps any) string {
	t.Helper()
	data, err := json.Marshal(steps)
	if err != nil {
		t.Fatalf("marshal steps: %v", err)
	}
	return string(data)
}

// TestWorkflowResumeRetriesFailedStepWithoutShifting is the B5-5 regression:
// a failed call the script catches consumes a step number but is not saved.
// Resume must retry that step and replay later steps by their step number,
// not shift them into the failed call's slot.
func TestWorkflowResumeRetriesFailedStepWithoutShifting(t *testing.T) {
	store := NewMemoryStore()
	a := &mockAgent{id: "id-a", output: "answer-of-a"}
	b := &mockAgent{id: "id-b", output: "answer-of-b"}
	engine := NewEngine(store)
	engine.Register("a", a)
	engine.Register("b", b)
	script := `let first; try { first = ask("missing","q").output } catch(e){ first="caught" }
const x = ask("a","qa").output
const y = ask("late","ql").output
first+"|"+x+"|"+y`
	run, err := engine.Run(context.Background(), script)
	if err == nil {
		t.Fatal("expected the run to fail on the unregistered agent \"late\"")
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed (error=%s)", run.Status, run.Error)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("a calls = %d, want 1", a.calls.Load())
	}

	// Address the cause and resume.
	engine.Register("late", b)
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s)", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "caught|answer-of-a|answer-of-b" {
		t.Fatalf("resumed result = %q, want caught|answer-of-a|answer-of-b", got)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("checkpointed agent a was re-invoked on resume: calls = %d, want 1", a.calls.Load())
	}
	if b.calls.Load() != 1 {
		t.Fatalf("late agent calls = %d, want 1", b.calls.Load())
	}
	// The still-failing first step is retried, not checkpointed; the two
	// successful calls keep their checkpoints.
	if len(resumed.Steps) != 2 {
		t.Fatalf("checkpoints = %d, want 2 (%s)", len(resumed.Steps), stepsJSON(t, resumed.Steps))
	}
}

// TestWorkflowResumeInterruptedReplayKeepsCheckpoints is the J1 regression:
// interrupting a replay after the first of two cached calls must not drop the
// unreplayed checkpoint from the stored run.
func TestWorkflowResumeInterruptedReplayKeepsCheckpoints(t *testing.T) {
	store := NewMemoryStore()
	m1 := &mockAgent{id: "m1", output: "one"}
	m2 := &mockAgent{id: "m2", output: "two"}
	engine := NewEngine(store)
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	script := `const a = ask("m1", "t1").output; log("between"); const b = ask("m2", "t2").output; a + "|" + b;`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := resultString(t, run); got != "one|two" {
		t.Fatalf("result = %q", got)
	}

	// Rewind to "interrupted after both calls were checkpointed".
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Status = RunRunning
	crashed.Result = nil
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}

	// Resume, canceling between the two replayed calls. The pause lets the
	// interrupt land before the second call replays.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	paused := NewEngine(store, WithLogger(func(string) {
		cancel()
		time.Sleep(100 * time.Millisecond)
	}))
	paused.Register("m1", m1)
	paused.Register("m2", m2)
	resumed, err := paused.Resume(ctx, run.ID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if resumed.Status != RunFailed {
		t.Fatalf("status = %s, want failed", resumed.Status)
	}

	// Both checkpoints must survive the interrupted replay.
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 2 {
		t.Fatalf("interrupted replay dropped checkpoints: got %d, want 2 (%s)",
			len(stored.Steps), stepsJSON(t, stored.Steps))
	}

	// A later resume replays both calls without re-invoking either agent.
	fresh1 := &mockAgent{id: "m1", output: "one"}
	fresh2 := &mockAgent{id: "m2", output: "two"}
	restarted := NewEngine(store)
	restarted.Register("m1", fresh1)
	restarted.Register("m2", fresh2)
	final, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("final Resume: %v", err)
	}
	if final.Status != RunCompleted || resultString(t, final) != "one|two" {
		t.Fatalf("final = %s %q", final.Status, final.Result)
	}
	if fresh1.calls.Load() != 0 || fresh2.calls.Load() != 0 {
		t.Fatalf("resume re-invoked checkpointed agents: m1=%d m2=%d, want 0/0",
			fresh1.calls.Load(), fresh2.calls.Load())
	}
}

// TestWorkflowCanceledAskIsNotCheckpointed is the J2 regression: canceling
// the run while ask waits for an agent must fail the run without saving the
// cancellation as a completed step, so resume retries the agent.
func TestWorkflowCanceledAskIsNotCheckpointed(t *testing.T) {
	store := NewMemoryStore()
	slow := &mockAgent{id: "slow", output: "never", delay: 5 * time.Second}
	engine := NewEngine(store)
	engine.Register("slow", slow)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	run, err := engine.Run(ctx, `ask("slow", "q").output`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed", run.Status)
	}
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 0 {
		t.Fatalf("cancellation was checkpointed as a completed step: %s", stepsJSON(t, stored.Steps))
	}

	// Resume retries the agent instead of replaying the cancellation.
	fast := &mockAgent{id: "slow", output: "retried-answer"}
	restarted := NewEngine(store)
	restarted.Register("slow", fast)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s)", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "retried-answer" {
		t.Fatalf("resumed result = %q, want retried-answer", got)
	}
	if fast.calls.Load() != 1 {
		t.Fatalf("resume must retry the canceled call: calls = %d, want 1", fast.calls.Load())
	}
}

// TestWorkflowCanceledFanoutIsNotCheckpointed is the B5-6 regression: a
// fanout whose agents are canceled must not be saved as a finished step.
func TestWorkflowCanceledFanoutIsNotCheckpointed(t *testing.T) {
	store := NewMemoryStore()
	s1 := &mockAgent{id: "s1", output: "never", delay: 5 * time.Second}
	s2 := &mockAgent{id: "s2", output: "never", delay: 5 * time.Second}
	engine := NewEngine(store)
	engine.Register("s1", s1)
	engine.Register("s2", s2)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	run, err := engine.Run(ctx, `fanout("t", ["s1", "s2"]).map(x => x.output).join("|")`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed", run.Status)
	}
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 0 {
		t.Fatalf("canceled fanout was checkpointed as a completed step: %s", stepsJSON(t, stored.Steps))
	}

	// Resume retries both agents.
	f1 := &mockAgent{id: "s1", output: "one"}
	f2 := &mockAgent{id: "s2", output: "two"}
	restarted := NewEngine(store)
	restarted.Register("s1", f1)
	restarted.Register("s2", f2)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s)", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "one|two" {
		t.Fatalf("resumed result = %q, want one|two", got)
	}
	if f1.calls.Load() != 1 || f2.calls.Load() != 1 {
		t.Fatalf("resume must retry canceled fanout agents: s1=%d s2=%d, want 1/1",
			f1.calls.Load(), f2.calls.Load())
	}
}

// TestWorkflowResumeDetectsDivergentScript checks that a checkpoint whose
// function or arguments no longer match the current call fails the run with a
// clear error instead of returning another call's answer.
func TestWorkflowResumeDetectsDivergentScript(t *testing.T) {
	cases := []struct {
		name      string
		script    string
		divergent string
	}{
		{
			name:      "different args",
			script:    `ask("a", "q1").output`,
			divergent: `ask("a", "q2").output`,
		},
		{
			name:      "different function",
			script:    `ask("a", "q1").output`,
			divergent: `fanout("q1", ["a"])[0].output`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			m := &mockAgent{id: "a", output: "answer"}
			engine := NewEngine(store)
			engine.Register("a", m)
			run, err := engine.Run(context.Background(), tc.script)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			crashed, err := store.Load(context.Background(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			crashed.Status = RunRunning
			crashed.Result = nil
			crashed.Script = tc.divergent
			if err := store.Save(context.Background(), crashed); err != nil {
				t.Fatal(err)
			}
			resumed, err := engine.Resume(context.Background(), run.ID)
			if err == nil {
				t.Fatal("expected a non-determinism error")
			}
			if !strings.Contains(err.Error(), "non-deterministic") {
				t.Fatalf("error = %v, want non-deterministic script detection", err)
			}
			if resumed.Status != RunFailed {
				t.Fatalf("status = %s, want failed", resumed.Status)
			}
			if m.calls.Load() != 1 {
				t.Fatalf("divergent step must not re-invoke the agent: calls = %d", m.calls.Load())
			}
		})
	}
}

// TestWorkflowResumeRetriedStepIsCheckpointed checks that a step which failed
// on the first execution and succeeded on resume is checkpointed, so a further
// resume replays every step without re-invoking agents.
func TestWorkflowResumeRetriedStepIsCheckpointed(t *testing.T) {
	store := NewMemoryStore()
	stable := &mockAgent{id: "stable", output: "stable-answer"}
	engine := NewEngine(store)
	engine.Register("stable", stable)
	script := `ask("flaky", "q").output + "|" + ask("stable", "q").output`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure on unregistered flaky, got status=%s err=%v", run.Status, err)
	}

	fixed := &mockAgent{id: "flaky", output: "fixed-answer"}
	engine.Register("flaky", fixed)
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := resultString(t, resumed); got != "fixed-answer|stable-answer" {
		t.Fatalf("resumed result = %q", got)
	}
	if stable.calls.Load() != 1 {
		t.Fatalf("stable was re-invoked: calls = %d, want 1", stable.calls.Load())
	}
	if len(resumed.Steps) != 2 {
		t.Fatalf("checkpoints = %d, want 2", len(resumed.Steps))
	}

	// Rewind again: both steps now replay, no agent runs.
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Status = RunRunning
	crashed.Result = nil
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}
	freshFixed := &mockAgent{id: "flaky", output: "unused"}
	freshStable := &mockAgent{id: "stable", output: "unused"}
	restarted := NewEngine(store)
	restarted.Register("flaky", freshFixed)
	restarted.Register("stable", freshStable)
	final, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("final Resume: %v", err)
	}
	if got := resultString(t, final); got != "fixed-answer|stable-answer" {
		t.Fatalf("final result = %q", got)
	}
	if freshFixed.calls.Load() != 0 || freshStable.calls.Load() != 0 {
		t.Fatalf("final resume re-invoked agents: flaky=%d stable=%d",
			freshFixed.calls.Load(), freshStable.calls.Load())
	}
}

// TestWorkflowFileStoreResumeAcrossRestart exercises the checkpoint format
// through the on-disk store: a fresh process (new engine, new FileStore over
// the same directory) resumes a failed run and retries only the failed step.
func TestWorkflowFileStoreResumeAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &mockAgent{id: "id-a", output: "answer-of-a"}
	b := &mockAgent{id: "id-b", output: "answer-of-b"}
	engine := NewEngine(store)
	engine.Register("a", a)
	engine.Register("b", b)
	script := `let first; try { first = ask("missing","q").output } catch(e){ first="caught" }
const x = ask("a","qa").output
const y = ask("late","ql").output
first+"|"+x+"|"+y`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure on unregistered late, got status=%s err=%v", run.Status, err)
	}

	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	freshA := &mockAgent{id: "id-a", output: "answer-of-a"}
	freshB := &mockAgent{id: "id-b", output: "answer-of-b"}
	restarted := NewEngine(reopened)
	restarted.Register("a", freshA)
	restarted.Register("b", freshB)
	restarted.Register("late", freshB)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := resultString(t, resumed); got != "caught|answer-of-a|answer-of-b" {
		t.Fatalf("resumed result = %q, want caught|answer-of-a|answer-of-b", got)
	}
	if freshA.calls.Load() != 0 {
		t.Fatalf("checkpointed a re-invoked across restart: calls = %d", freshA.calls.Load())
	}
	if freshB.calls.Load() != 1 {
		t.Fatalf("late calls = %d, want 1", freshB.calls.Load())
	}
}

// TestWorkflowCancellationEscapesScriptCatch checks that a script cannot
// swallow run cancellation with try/catch: the run fails and nothing is
// checkpointed even when the script handles exceptions.
func TestWorkflowCancellationEscapesScriptCatch(t *testing.T) {
	store := NewMemoryStore()
	slow := &mockAgent{id: "slow", output: "never", delay: 5 * time.Second}
	engine := NewEngine(store)
	engine.Register("slow", slow)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	script := `let out; try { out = ask("slow", "q").output } catch(e) { out = "swallowed" } out`
	run, err := engine.Run(ctx, script)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v (result=%s)", err, run.Result)
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed", run.Status)
	}
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 0 {
		t.Fatalf("cancellation checkpointed despite script catch: %s", stepsJSON(t, stored.Steps))
	}
}

// TestWorkflowResumeRejectsCorruptCheckpoints checks that invalid stored
// checkpoints fail the resume with a clear error instead of replaying garbage.
func TestWorkflowResumeRejectsCorruptCheckpoints(t *testing.T) {
	valid := StepCheckpoint{Step: 0, Func: "ask", Args: json.RawMessage(`["a","q"]`), Result: json.RawMessage(`{"output":"x","error":null}`)}
	cases := []struct {
		name   string
		steps  []StepCheckpoint
		errSub string
	}{
		{"unknown func", []StepCheckpoint{{Step: 0, Func: "bogus", Result: valid.Result}}, "invalid checkpoint"},
		{"negative step", []StepCheckpoint{{Step: -1, Func: "ask", Result: valid.Result}}, "invalid checkpoint"},
		{"empty result", []StepCheckpoint{{Step: 0, Func: "ask"}}, "invalid checkpoint"},
		{"duplicate step", []StepCheckpoint{valid, valid}, "duplicate checkpoint"},
		{"malformed result", []StepCheckpoint{{Step: 0, Func: "ask", Args: valid.Args, Result: json.RawMessage(`{broken`)}}, "decode cached step"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			m := &mockAgent{id: "a", output: "x"}
			engine := NewEngine(store)
			engine.Register("a", m)
			run, err := engine.Run(context.Background(), `ask("a", "q").output`)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			crashed, err := store.Load(context.Background(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			crashed.Status = RunRunning
			crashed.Result = nil
			crashed.Steps = tc.steps
			if err := store.Save(context.Background(), crashed); err != nil {
				t.Fatal(err)
			}
			_, err = engine.Resume(context.Background(), run.ID)
			if err == nil || !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("expected error containing %q, got %v", tc.errSub, err)
			}
			if m.calls.Load() != 1 {
				t.Fatalf("corrupt checkpoint must not re-invoke the agent: calls = %d", m.calls.Load())
			}
		})
	}
}

// TestWorkflowResumeCanceledContext checks that resuming with an already
// canceled context fails without touching the stored checkpoints.
func TestWorkflowResumeCanceledContext(t *testing.T) {
	store := NewMemoryStore()
	m := &mockAgent{id: "a", output: "x"}
	engine := NewEngine(store)
	engine.Register("a", m)
	run, err := engine.Run(context.Background(), `ask("a", "q1").output + ask("a", "q2").output`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Status = RunRunning
	crashed.Result = nil
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resumed, err := engine.Resume(ctx, run.ID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if resumed.Status != RunFailed {
		t.Fatalf("status = %s, want failed", resumed.Status)
	}
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 2 {
		t.Fatalf("checkpoints lost on canceled resume: %d, want 2", len(stored.Steps))
	}
}

// failOnceStore fails one Save call to exercise the checkpoint-save error path.
type failOnceStore struct {
	*MemoryStore
	failAt int
	calls  int
}

func (s *failOnceStore) Save(ctx context.Context, run *Run) error {
	s.calls++
	if s.calls == s.failAt {
		return errors.New("store: transient save failure")
	}
	return s.MemoryStore.Save(ctx, run)
}

// TestWorkflowStepSaveFailureKeepsComputedCheckpoint checks that a checkpoint
// computed before a transient save failure is still persisted by the final
// save, so resume does not re-invoke the agent whose result was computed.
func TestWorkflowStepSaveFailureKeepsComputedCheckpoint(t *testing.T) {
	store := &failOnceStore{MemoryStore: NewMemoryStore(), failAt: 2}
	m1 := &mockAgent{id: "m1", output: "one"}
	m2 := &mockAgent{id: "m2", output: "two"}
	engine := NewEngine(store)
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	run, err := engine.Run(context.Background(), `ask("m1", "t").output + "|" + ask("m2", "t").output`)
	if err == nil || !strings.Contains(err.Error(), "transient save failure") {
		t.Fatalf("expected transient save failure, got %v", err)
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed", run.Status)
	}
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := resultString(t, resumed); got != "one|two" {
		t.Fatalf("resumed result = %q, want one|two", got)
	}
	if m1.calls.Load() != 1 {
		t.Fatalf("m1 re-invoked despite computed checkpoint: calls = %d", m1.calls.Load())
	}
	if m2.calls.Load() != 1 {
		t.Fatalf("m2 calls = %d, want 1", m2.calls.Load())
	}
}

// TestWorkflowFanoutCancelWhileWaitingForSlot checks that an agent waiting for
// a concurrency slot observes cancellation, and the fanout is not checkpointed.
func TestWorkflowFanoutCancelWhileWaitingForSlot(t *testing.T) {
	store := NewMemoryStore()
	s1 := &mockAgent{id: "s1", output: "never", delay: 5 * time.Second}
	s2 := &mockAgent{id: "s2", output: "never", delay: 5 * time.Second}
	engine := NewEngine(store, WithBudget(runtime.Budget{MaxConcurrency: 1}))
	engine.Register("s1", s1)
	engine.Register("s2", s2)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	run, err := engine.Run(ctx, `fanout("t", ["s1", "s2"]).map(x => x.output).join("|")`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	stored, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Steps) != 0 {
		t.Fatalf("canceled fanout checkpointed: %s", stepsJSON(t, stored.Steps))
	}
	f1 := &mockAgent{id: "s1", output: "one"}
	f2 := &mockAgent{id: "s2", output: "two"}
	restarted := NewEngine(store, WithBudget(runtime.Budget{MaxConcurrency: 1}))
	restarted.Register("s1", f1)
	restarted.Register("s2", f2)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := resultString(t, resumed); got != "one|two" {
		t.Fatalf("resumed result = %q, want one|two", got)
	}
}

// TestWorkflowAskBudgetExceeded checks that ask propagates an exceeded turn
// budget as a run failure rather than an agent result.
func TestWorkflowAskBudgetExceeded(t *testing.T) {
	m := &mockAgent{id: "m", output: "x"}
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{MaxTurns: 1}))
	engine.Register("m", m)
	run, err := engine.Run(context.Background(), `ask("m", "q1"); ask("m", "q2").output`)
	if err == nil {
		t.Fatal("expected a budget error")
	}
	if run.Status != RunFailed || !strings.Contains(run.Error, "budget") {
		t.Fatalf("status=%s error=%q, want failed with budget error", run.Status, run.Error)
	}
	if m.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", m.calls.Load())
	}
}
