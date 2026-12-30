package workflow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/runtime"
)

// TestWorkflowFanoutRegisteredNamesAndOrder is the B5-7 regression: fanout
// entries carry the registered name (not the agent ID) and are ordered by the
// requested names, not by completion order.
func TestWorkflowFanoutRegisteredNamesAndOrder(t *testing.T) {
	store := NewMemoryStore()
	fast := &mockAgent{id: "id-222", output: "fast-answer"}
	slow := &mockAgent{id: "id-111", output: "slow-answer", delay: 30 * time.Millisecond}
	engine := NewEngine(store)
	engine.Register("reviewer", slow)
	engine.Register("tester", fast)
	script := `fanout("q", ["reviewer", "tester"]).map(x => x.name + "=" + x.output).join("|")`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "reviewer=slow-answer|tester=fast-answer"
	if got := resultString(t, run); got != want {
		t.Fatalf("fanout mapping = %q, want %q", got, want)
	}

	// The checkpointed fanout replays with the same names and order.
	crashed, err := store.Load(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	crashed.Status = RunRunning
	crashed.Result = nil
	if err := store.Save(context.Background(), crashed); err != nil {
		t.Fatal(err)
	}
	freshFast := &mockAgent{id: "id-222", output: "fast-answer"}
	freshSlow := &mockAgent{id: "id-111", output: "slow-answer"}
	restarted := NewEngine(store)
	restarted.Register("reviewer", freshSlow)
	restarted.Register("tester", freshFast)
	resumed, err := restarted.Resume(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := resultString(t, resumed); got != want {
		t.Fatalf("replayed fanout mapping = %q, want %q", got, want)
	}
	if freshFast.calls.Load() != 0 || freshSlow.calls.Load() != 0 {
		t.Fatalf("resume re-invoked checkpointed fanout agents")
	}
}

// TestWorkflowFanoutDuplicateNames checks that requesting the same registered
// name twice yields one entry per request, each under the registered name.
func TestWorkflowFanoutDuplicateNames(t *testing.T) {
	m := &mockAgent{id: "d", output: "x"}
	engine := NewEngine(NewMemoryStore())
	engine.Register("dup", m)
	run, err := engine.Run(context.Background(),
		`const r = fanout("q", ["dup", "dup"]); r.length + ":" + r.map(x => x.name).join(",")`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := resultString(t, run); got != "2:dup,dup" {
		t.Fatalf("duplicate fanout = %q, want 2:dup,dup", got)
	}
	if m.calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", m.calls.Load())
	}
}

// probeGroup tracks concurrent executions across a set of probes.
type probeGroup struct {
	inFlight atomic.Int64
	peak     atomic.Int64
}

type concurrencyProbe struct {
	*mockAgent
	group *probeGroup
}

func (c *concurrencyProbe) Reply(ctx context.Context, args ...any) (*message.Msg, error) {
	n := c.group.inFlight.Add(1)
	for {
		p := c.group.peak.Load()
		if n <= p || c.group.peak.CompareAndSwap(p, n) {
			break
		}
	}
	defer c.group.inFlight.Add(-1)
	return c.mockAgent.Reply(ctx, args...)
}

// TestWorkflowFanoutConcurrencyWaits is the B5-8 regression: MaxConcurrency
// makes excess agents wait for a slot instead of failing them with
// "budget exceeded".
func TestWorkflowFanoutConcurrencyWaits(t *testing.T) {
	group := &probeGroup{}
	probes := make([]*concurrencyProbe, 4)
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{MaxConcurrency: 2}))
	names := make([]string, len(probes))
	for i := range probes {
		probes[i] = &concurrencyProbe{
			mockAgent: &mockAgent{
				id:     "p" + string(rune('1'+i)),
				output: "o" + string(rune('1'+i)),
				delay:  25 * time.Millisecond,
			},
			group: group,
		}
		names[i] = probes[i].id
		engine.Register(names[i], probes[i])
	}
	script := `const r = fanout("t", ["p1", "p2", "p3", "p4"]);
r.map(x => x.error ? "ERR:" + x.error : x.output).join("|") + "|turns=" + budget().turnsUsed`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != RunCompleted {
		t.Fatalf("status = %s (error=%s)", run.Status, run.Error)
	}
	if got := resultString(t, run); got != "o1|o2|o3|o4|turns=4" {
		t.Fatalf("result = %q, want o1|o2|o3|o4|turns=4", got)
	}
	for i, p := range probes {
		if p.calls.Load() != 1 {
			t.Fatalf("probe %d calls = %d, want 1", i+1, p.calls.Load())
		}
	}
	if peak := group.peak.Load(); peak > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2", peak)
	}
}
