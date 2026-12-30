package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/runtime"
)

// mockAgent is a deterministic agent.Agent for workflow tests.
type mockAgent struct {
	id     string
	output string
	err    error
	usage  *message.Usage
	delay  time.Duration
	calls  atomic.Int64
}

func (m *mockAgent) ID() string { return m.id }

func (m *mockAgent) Reply(ctx context.Context, _ ...any) (*message.Msg, error) {
	m.calls.Add(1)
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	msg := message.NewMsg(m.id, message.RoleAssistant, m.output)
	msg.Usage = m.usage
	return msg, nil
}

func (m *mockAgent) Observe(context.Context, []*message.Msg) error { return nil }
func (m *mockAgent) Interrupt(context.Context, *message.Msg) error { return nil }
func (m *mockAgent) SetConsoleOutputEnabled(bool)                  {}

func resultString(t *testing.T, run *Run) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(run.Result, &s); err != nil {
		t.Fatalf("result is not a string: %s (%v)", run.Result, err)
	}
	return s
}

func TestWorkflowFanoutOrchestration(t *testing.T) {
	m1 := &mockAgent{id: "m1", output: "answer-m1"}
	m2 := &mockAgent{id: "m2", output: "answer-m2"}
	engine := NewEngine(NewMemoryStore())
	engine.Register("m1", m1)
	engine.Register("m2", m2)

	script := `const r = fanout("solve this", ["m1", "m2"]); r.map(x => x.output).sort().join("|");`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != RunCompleted {
		t.Fatalf("status = %s, error = %s", run.Status, run.Error)
	}
	if got := resultString(t, run); got != "answer-m1|answer-m2" {
		t.Fatalf("result = %q, want answer-m1|answer-m2", got)
	}
	if m1.calls.Load() != 1 || m2.calls.Load() != 1 {
		t.Fatalf("calls = m1:%d m2:%d, want 1 each", m1.calls.Load(), m2.calls.Load())
	}
	if len(run.Steps) != 1 {
		t.Fatalf("expected 1 memoized step, got %d", len(run.Steps))
	}
}

// TestWorkflowResumeAfterRestart is the B5 acceptance: a workflow orchestrates
// fan-out, and after a simulated restart a fresh engine resumes the run from the
// store without re-invoking agents.
func TestWorkflowResumeAfterRestart(t *testing.T) {
	store := NewMemoryStore()
	m1 := &mockAgent{id: "m1", output: "a"}
	m2 := &mockAgent{id: "m2", output: "b"}
	engine := NewEngine(store)
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	script := `const r = fanout("t", ["m1", "m2"]); r.map(x => x.output).sort().join("|");`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := resultString(t, run)

	// Simulate restart: a brand-new engine + fresh agents over the same store.
	fresh1 := &mockAgent{id: "m1", output: "a"}
	fresh2 := &mockAgent{id: "m2", output: "b"}
	restarted := NewEngine(store)
	restarted.Register("m1", fresh1)
	restarted.Register("m2", fresh2)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s", resumed.Status)
	}
	if got := resultString(t, resumed); got != want {
		t.Fatalf("resumed result = %q, want %q", got, want)
	}
	if fresh1.calls.Load() != 0 || fresh2.calls.Load() != 0 {
		t.Fatalf("resume must not re-invoke agents for a completed run (m1:%d m2:%d)",
			fresh1.calls.Load(), fresh2.calls.Load())
	}
}

// TestWorkflowResumeReplaysCompletedSteps simulates a crash after the first
// fan-out step: resume replays the checkpointed step and only runs the rest.
func TestWorkflowResumeReplaysCompletedSteps(t *testing.T) {
	store := NewMemoryStore()
	m1 := &mockAgent{id: "m1", output: "one"}
	m2 := &mockAgent{id: "m2", output: "two"}
	engine := NewEngine(store)
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	script := `const a = fanout("t", ["m1"]); const b = fanout("t", ["m2"]); a[0].output + "|" + b[0].output;`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := resultString(t, run)
	if want != "one|two" {
		t.Fatalf("result = %q", want)
	}

	// Rewind to "crashed after step 0".
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Status = RunRunning
	crashed.Steps = crashed.Steps[:1]
	crashed.Result = nil
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}

	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted || resultString(t, resumed) != want {
		t.Fatalf("resumed = %s %q, want completed %q", resumed.Status, resultString(t, resumed), want)
	}
	if m1.calls.Load() != 1 {
		t.Fatalf("step 0 must be replayed, not re-run (m1 calls=%d)", m1.calls.Load())
	}
	if m2.calls.Load() != 2 {
		t.Fatalf("step 1 must run once more on resume (m2 calls=%d)", m2.calls.Load())
	}
}

func TestWorkflowAskAndLog(t *testing.T) {
	var logged []string
	m := &mockAgent{id: "solo", output: "hello"}
	engine := NewEngine(NewMemoryStore(), WithLogger(func(s string) { logged = append(logged, s) }))
	engine.Register("solo", m)
	run, err := engine.Run(context.Background(), `log("start"); const r = ask("solo", "hi"); r.output;`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if resultString(t, run) != "hello" {
		t.Fatalf("result = %q", resultString(t, run))
	}
	if len(logged) != 1 || logged[0] != "start" {
		t.Fatalf("log sink = %v", logged)
	}
}

func TestWorkflowBudgetBridge(t *testing.T) {
	m1 := &mockAgent{id: "m1", output: "a", usage: &message.Usage{InputTokens: 3, OutputTokens: 4}}
	m2 := &mockAgent{id: "m2", output: "b"}
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{MaxTurns: 1}))
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	// Two agents race for a single turn: exactly one is rejected by the budget.
	run, err := engine.Run(context.Background(), `const r = fanout("t", ["m1", "m2"]); r.filter(x => x.error).length;`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var errorsCount int
	if err := json.Unmarshal(run.Result, &errorsCount); err != nil {
		t.Fatalf("result not a number: %s", run.Result)
	}
	if errorsCount != 1 {
		t.Fatalf("expected exactly 1 budget-rejected agent, got %d", errorsCount)
	}
}

func TestWorkflowBudgetExceededHalts(t *testing.T) {
	m1 := &mockAgent{id: "m1", output: "a"}
	m2 := &mockAgent{id: "m2", output: "b"}
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{MaxTurns: 1}))
	engine.Register("m1", m1)
	engine.Register("m2", m2)
	run, err := engine.Run(context.Background(), `fanout("t", ["m1"]); fanout("t", ["m2"]);`)
	if !errors.Is(err, context.DeadlineExceeded) && err == nil {
		t.Fatalf("expected a budget error, got nil (status=%s)", run.Status)
	}
	if run.Status != RunFailed || !strings.Contains(run.Error, "budget") {
		t.Fatalf("expected failed run with budget error, got status=%s error=%q", run.Status, run.Error)
	}
}

func TestWorkflowCancellation(t *testing.T) {
	engine := NewEngine(NewMemoryStore())
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	run, err := engine.Run(ctx, `while (true) {}`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if run.Status != RunFailed {
		t.Fatalf("status = %s, want failed", run.Status)
	}
}

func TestWorkflowJSException(t *testing.T) {
	engine := NewEngine(NewMemoryStore())
	run, err := engine.Run(context.Background(), `throw new Error("boom");`)
	if err == nil {
		t.Fatal("expected an error")
	}
	if run.Status != RunFailed || !strings.Contains(run.Error, "boom") {
		t.Fatalf("status=%s error=%q", run.Status, run.Error)
	}
}

func TestWorkflowUnknownAgent(t *testing.T) {
	engine := NewEngine(NewMemoryStore())
	run, err := engine.Run(context.Background(), `fanout("t", ["ghost"]);`)
	if err == nil || run.Status != RunFailed || !strings.Contains(run.Error, "ghost") {
		t.Fatalf("expected unknown-agent failure, got status=%s error=%q err=%v", run.Status, run.Error, err)
	}
}

func TestWorkflowBudgetInfo(t *testing.T) {
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{MaxTokens: 100}))
	engine.Register("m", &mockAgent{id: "m", output: "x", usage: &message.Usage{InputTokens: 2, OutputTokens: 3}})
	run, err := engine.Run(context.Background(), `ask("m", "t"); const b = budget(); b.tokensUsed;`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var tokens int
	if err := json.Unmarshal(run.Result, &tokens); err != nil {
		t.Fatalf("result not a number: %s", run.Result)
	}
	if tokens != 5 {
		t.Fatalf("tokensUsed = %d, want 5", tokens)
	}
}
