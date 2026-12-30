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
)

// transientAgent fails its first failCalls invocations with err, then answers
// with output. It models a provider that returns a transient error (a 503)
// once and recovers, which is the situation thomeal reported on PR #333.
type transientAgent struct {
	id        string
	output    string
	err       error
	failCalls int64
	calls     atomic.Int64
}

func (a *transientAgent) ID() string { return a.id }

func (a *transientAgent) Reply(context.Context, ...any) (*message.Msg, error) {
	if a.calls.Add(1) <= a.failCalls {
		return nil, a.err
	}
	return message.NewMsg(a.id, message.RoleAssistant, a.output), nil
}

func (a *transientAgent) Observe(context.Context, []*message.Msg) error { return nil }
func (a *transientAgent) Interrupt(context.Context, *message.Msg) error { return nil }
func (a *transientAgent) SetConsoleOutputEnabled(bool)                  {}

// checkpointError extracts the error value stored in an ask checkpoint, or ""
// when the checkpoint records a success.
func checkpointError(t *testing.T, cp StepCheckpoint) string {
	t.Helper()
	var entry struct {
		Error *string `json:"error"`
	}
	if err := json.Unmarshal(cp.Result, &entry); err != nil {
		t.Fatalf("decode checkpoint result %s: %v", cp.Result, err)
	}
	if entry.Error == nil {
		return ""
	}
	return *entry.Error
}

// TestWorkflowResumeRetriesLastAskError is the thomeal repro: an agent returns
// a 503 once, the script throws on the error value, and the run fails with the
// error checkpointed. Once the agent works again, resume must re-invoke that
// last error step instead of replaying the frozen error.
func TestWorkflowResumeRetriesLastAskError(t *testing.T) {
	store := NewMemoryStore()
	a := &transientAgent{
		id:        "a",
		output:    "recovered-answer",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 1,
	}
	engine := NewEngine(store)
	engine.Register("a", a)
	script := `const r = ask('a','q'); if (r.error) throw new Error(r.error); r.output`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected the run to fail on the 503, got status=%s err=%v", run.Status, err)
	}
	if !strings.Contains(run.Error, "503") {
		t.Fatalf("run error = %q, want the 503", run.Error)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", a.calls.Load())
	}
	saved, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Steps) != 1 {
		t.Fatalf("the error-value step must be checkpointed: %s", stepsJSON(t, saved.Steps))
	}
	if got := checkpointError(t, saved.Steps[0]); !strings.Contains(got, "503") {
		t.Fatalf("checkpoint error = %q, want the frozen 503", got)
	}

	// The agent works again: resume re-invokes the last error step.
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s), want completed", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "recovered-answer" {
		t.Fatalf("resumed result = %q, want recovered-answer", got)
	}
	if a.calls.Load() != 2 {
		t.Fatalf("resume must re-invoke the last error step: calls = %d, want 2", a.calls.Load())
	}
	saved, err = store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := checkpointError(t, saved.Steps[0]); got != "" {
		t.Fatalf("retried checkpoint still carries error %q, want success", got)
	}

	// A further resume replays the now-successful step without re-invoking.
	fresh := &transientAgent{id: "a", output: "unused"}
	restarted := NewEngine(store)
	restarted.Register("a", fresh)
	final, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("final Resume: %v", err)
	}
	if final.Status != RunCompleted || resultString(t, final) != "recovered-answer" {
		t.Fatalf("final = %s %q", final.Status, final.Result)
	}
	if fresh.calls.Load() != 0 {
		t.Fatalf("final resume re-invoked a completed step: calls = %d", fresh.calls.Load())
	}
}

// TestWorkflowResumeRetriesLastFanoutError is the fanout half of the repro: a
// fanout whose entry carries a transient error is the last saved step, so
// resume re-invokes the whole fanout step (step granularity) and can succeed.
func TestWorkflowResumeRetriesLastFanoutError(t *testing.T) {
	store := NewMemoryStore()
	ok := &mockAgent{id: "ok", output: "ok-answer"}
	flaky := &transientAgent{
		id:        "flaky",
		output:    "flaky-answer",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 1,
	}
	engine := NewEngine(store)
	engine.Register("ok", ok)
	engine.Register("flaky", flaky)
	script := `const r = fanout('t', ['ok','flaky']);
const bad = r.find(x => x.error); if (bad) throw new Error(bad.error);
r.map(x => x.output).join('|')`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure on the 503 entry, got status=%s err=%v", run.Status, err)
	}
	if ok.calls.Load() != 1 || flaky.calls.Load() != 1 {
		t.Fatalf("first run calls = ok:%d flaky:%d, want 1/1", ok.calls.Load(), flaky.calls.Load())
	}

	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s), want completed", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "ok-answer|flaky-answer" {
		t.Fatalf("resumed result = %q, want ok-answer|flaky-answer", got)
	}
	// Retry is at step granularity: the whole fanout runs again, so the
	// previously-successful agent is re-invoked too.
	if ok.calls.Load() != 2 || flaky.calls.Load() != 2 {
		t.Fatalf("resume must re-invoke the fanout step: ok:%d flaky:%d, want 2/2",
			ok.calls.Load(), flaky.calls.Load())
	}
}

// TestWorkflowResumeReplaysHandledEarlierError checks that an error the script
// handled and moved past keeps its replayed path: it is not the last saved
// step, so resume replays the error value rather than retrying it, even though
// the agent would now succeed.
func TestWorkflowResumeReplaysHandledEarlierError(t *testing.T) {
	store := NewMemoryStore()
	a := &transientAgent{
		id:        "a",
		output:    "a-recovered",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 1,
	}
	b := &mockAgent{id: "b", output: "b-answer"}
	engine := NewEngine(store)
	engine.Register("a", a)
	engine.Register("b", b)
	script := `const r = ask('a','q1');
const first = r.error ? 'handled' : r.output;
const second = ask('b','q2').output;
const third = ask('late','q3').output;
first + '|' + second + '|' + third`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure on unregistered late, got status=%s err=%v", run.Status, err)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("a calls = %d, want 1", a.calls.Load())
	}

	engine.Register("late", &mockAgent{id: "late", output: "late-answer"})
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != RunCompleted {
		t.Fatalf("resumed status = %s (error=%s), want completed", resumed.Status, resumed.Error)
	}
	if got := resultString(t, resumed); got != "handled|b-answer|late-answer" {
		t.Fatalf("resumed result = %q, want handled|b-answer|late-answer", got)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("the handled earlier error must replay, not retry: a calls = %d, want 1", a.calls.Load())
	}
	if b.calls.Load() != 1 {
		t.Fatalf("checkpointed b re-invoked: calls = %d, want 1", b.calls.Load())
	}
	// The earlier error checkpoint is untouched.
	var handled *StepCheckpoint
	for i := range resumed.Steps {
		if resumed.Steps[i].Step == 0 {
			handled = &resumed.Steps[i]
		}
	}
	if handled == nil {
		t.Fatalf("handled error checkpoint dropped: %s", stepsJSON(t, resumed.Steps))
	}
	if got := checkpointError(t, *handled); !strings.Contains(got, "503") {
		t.Fatalf("handled checkpoint error = %q, want the replayed 503", got)
	}
}

// TestWorkflowResumeRetryRepeatedFailure checks that a still-failing last error
// step is retried on every resume (and re-checkpointed with the new error),
// rather than being frozen after the first failure.
func TestWorkflowResumeRetryRepeatedFailure(t *testing.T) {
	store := NewMemoryStore()
	a := &transientAgent{
		id:        "a",
		output:    "finally",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 2,
	}
	engine := NewEngine(store)
	engine.Register("a", a)
	script := `const r = ask('a','q'); if (r.error) throw new Error(r.error); r.output`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("first run: status=%s err=%v, want failed", run.Status, err)
	}
	// Second attempt still fails, but the agent is called again.
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err == nil || resumed.Status != RunFailed {
		t.Fatalf("second attempt: status=%s err=%v, want failed", resumed.Status, err)
	}
	if a.calls.Load() != 2 {
		t.Fatalf("second attempt must re-invoke: calls = %d, want 2", a.calls.Load())
	}
	// Third attempt succeeds.
	final, err := engine.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("third Resume: %v", err)
	}
	if final.Status != RunCompleted || resultString(t, final) != "finally" {
		t.Fatalf("final = %s %q, want completed finally", final.Status, final.Result)
	}
	if a.calls.Load() != 3 {
		t.Fatalf("third attempt must re-invoke: calls = %d, want 3", a.calls.Load())
	}
}

// TestWorkflowResumeRetryLastErrorChecksIdentity checks that the step-number/
// func/args identity check still applies to the retried last error step: a
// divergent script fails before the agent is re-invoked.
func TestWorkflowResumeRetryLastErrorChecksIdentity(t *testing.T) {
	store := NewMemoryStore()
	a := &transientAgent{
		id:        "a",
		output:    "recovered",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 1,
	}
	engine := NewEngine(store)
	engine.Register("a", a)
	script := `const r = ask('a','q1'); if (r.error) throw new Error(r.error); r.output`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure, got status=%s err=%v", run.Status, err)
	}
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Script = `const r = ask('a','q2'); if (r.error) throw new Error(r.error); r.output`
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}
	resumed, err := engine.Resume(context.Background(), run.ID)
	if err == nil || !strings.Contains(err.Error(), "non-deterministic") {
		t.Fatalf("expected non-deterministic detection, got %v", err)
	}
	if resumed.Status != RunFailed {
		t.Fatalf("status = %s, want failed", resumed.Status)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("divergent retry must not re-invoke the agent: calls = %d", a.calls.Load())
	}
}

// TestWorkflowResumeRetryCanceledKeepsCheckpoint checks that canceling the
// re-invocation of a last error step does not checkpoint the cancellation and
// leaves the prior error checkpoint intact for a later resume.
func TestWorkflowResumeRetryCanceledKeepsCheckpoint(t *testing.T) {
	store := NewMemoryStore()
	a := &transientAgent{
		id:        "a",
		output:    "recovered",
		err:       errors.New("agent: 503 service unavailable"),
		failCalls: 1,
	}
	engine := NewEngine(store)
	engine.Register("a", a)
	script := `const r = ask('a','q'); if (r.error) throw new Error(r.error); r.output`
	run, err := engine.Run(context.Background(), script)
	if err == nil || run.Status != RunFailed {
		t.Fatalf("expected failure, got status=%s err=%v", run.Status, err)
	}

	// Resume with a slow agent and a short deadline: the retry is canceled.
	slow := &mockAgent{id: "a", output: "never", delay: 5 * time.Second}
	paused := NewEngine(store)
	paused.Register("a", slow)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resumed, err := paused.Resume(ctx, run.ID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if resumed.Status != RunFailed {
		t.Fatalf("status = %s, want failed", resumed.Status)
	}
	saved, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Steps) != 1 {
		t.Fatalf("canceled retry must keep the prior checkpoint: %s", stepsJSON(t, saved.Steps))
	}
	if got := checkpointError(t, saved.Steps[0]); !strings.Contains(got, "503") {
		t.Fatalf("prior error checkpoint altered: %q", got)
	}

	// A later resume with a working agent recovers.
	working := &mockAgent{id: "a", output: "recovered-answer"}
	restarted := NewEngine(store)
	restarted.Register("a", working)
	final, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("final Resume: %v", err)
	}
	if final.Status != RunCompleted || resultString(t, final) != "recovered-answer" {
		t.Fatalf("final = %s %q, want completed recovered-answer", final.Status, final.Result)
	}
	if working.calls.Load() != 1 {
		t.Fatalf("final resume must retry: calls = %d, want 1", working.calls.Load())
	}
}
