package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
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

// TestWorkflowFanoutMaxTokensStopsQueuedAgents checks that once a completed
// agent reaches or exceeds MaxTokens, queued fanout agents waiting on
// MaxConcurrency fail with ErrBudgetExceeded without running or consuming turns.
func TestWorkflowFanoutMaxTokensStopsQueuedAgents(t *testing.T) {
	type summary struct {
		OK           int      `json:"ok"`
		Errs         []string `json:"errs"`
		TurnsUsed    int      `json:"turnsUsed"`
		TokensUsed   int      `json:"tokensUsed"`
		ActiveAgents int      `json:"activeAgents"`
		Exceeded     bool     `json:"exceeded"`
	}
	cases := []struct {
		name      string
		maxTokens int
		inTokens  int
		outTokens int
	}{
		{name: "over limit", maxTokens: 10, inTokens: 6, outTokens: 5},
		{name: "exact limit", maxTokens: 10, inTokens: 5, outTokens: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{
				MaxConcurrency: 1,
				MaxTokens:      tc.maxTokens,
			}))
			agents := make([]*mockAgent, 3)
			for i := range agents {
				agents[i] = &mockAgent{
					id:     fmt.Sprintf("a%d", i+1),
					output: "ok",
					usage:  &message.Usage{InputTokens: tc.inTokens, OutputTokens: tc.outTokens},
				}
				engine.Register(agents[i].id, agents[i])
			}
			script := `const r = fanout("t", ["a1", "a2", "a3"]);
const errs = r.filter(x => x.error).map(x => x.error);
const b = budget();
({ok: r.length - errs.length, errs: errs, turnsUsed: b.turnsUsed, tokensUsed: b.tokensUsed, activeAgents: b.activeAgents, exceeded: b.exceeded})`
			run, err := engine.Run(context.Background(), script)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if run.Status != RunCompleted {
				t.Fatalf("status = %s (error=%s)", run.Status, run.Error)
			}
			var totalCalls int64
			for _, a := range agents {
				totalCalls += a.calls.Load()
			}
			if totalCalls != 1 {
				t.Fatalf("total agent calls = %d, want 1 (queued agents must not run after token budget is exceeded)", totalCalls)
			}
			var got summary
			if err := json.Unmarshal(run.Result, &got); err != nil {
				t.Fatalf("unmarshal result %s: %v", run.Result, err)
			}
			wantTokens := tc.inTokens + tc.outTokens
			wantErr := agenterrors.ErrBudgetExceeded.Error()
			if got.OK != 1 || got.TurnsUsed != 1 || got.TokensUsed != wantTokens || got.ActiveAgents != 0 || !got.Exceeded {
				t.Fatalf("summary = %+v, want ok=1 turns=1 tokens=%d active=0 exceeded=true", got, wantTokens)
			}
			if len(got.Errs) != 2 || got.Errs[0] != wantErr || got.Errs[1] != wantErr {
				t.Fatalf("errs = %q, want [%q %q]", got.Errs, wantErr, wantErr)
			}
		})
	}
}

// TestWorkflowFanoutMaxDurationStopsQueuedAgents checks that once elapsed time
// reaches MaxDuration, queued fanout agents waiting on MaxConcurrency fail with
// ErrBudgetExceeded without running or consuming turns.
func TestWorkflowFanoutMaxDurationStopsQueuedAgents(t *testing.T) {
	type summary struct {
		OK           int      `json:"ok"`
		Errs         []string `json:"errs"`
		TurnsUsed    int      `json:"turnsUsed"`
		ActiveAgents int      `json:"activeAgents"`
		Exceeded     bool     `json:"exceeded"`
	}
	engine := NewEngine(NewMemoryStore(), WithBudget(runtime.Budget{
		MaxConcurrency: 1,
		MaxDuration:    20 * time.Millisecond,
	}))
	agents := make([]*mockAgent, 3)
	for i := range agents {
		agents[i] = &mockAgent{
			id:     fmt.Sprintf("d%d", i+1),
			output: "ok",
			delay:  60 * time.Millisecond,
		}
		engine.Register(agents[i].id, agents[i])
	}
	script := `const r = fanout("t", ["d1", "d2", "d3"]);
const errs = r.filter(x => x.error).map(x => x.error);
const b = budget();
({ok: r.length - errs.length, errs: errs, turnsUsed: b.turnsUsed, activeAgents: b.activeAgents, exceeded: b.exceeded})`
	run, err := engine.Run(context.Background(), script)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != RunCompleted {
		t.Fatalf("status = %s (error=%s)", run.Status, run.Error)
	}
	var totalCalls int64
	for _, a := range agents {
		totalCalls += a.calls.Load()
	}
	if totalCalls != 1 {
		t.Fatalf("total agent calls = %d, want 1 (queued agents must not run after duration budget is exceeded)", totalCalls)
	}
	var got summary
	if err := json.Unmarshal(run.Result, &got); err != nil {
		t.Fatalf("unmarshal result %s: %v", run.Result, err)
	}
	wantErr := agenterrors.ErrBudgetExceeded.Error()
	if got.OK != 1 || got.TurnsUsed != 1 || got.ActiveAgents != 0 || !got.Exceeded {
		t.Fatalf("summary = %+v, want ok=1 turns=1 active=0 exceeded=true", got)
	}
	if len(got.Errs) != 2 || got.Errs[0] != wantErr || got.Errs[1] != wantErr {
		t.Fatalf("errs = %q, want [%q %q]", got.Errs, wantErr, wantErr)
	}
}

// TestBudgetAgentAcquireFailureDoesNotInvokeAgent checks that budgetAgent.Reply
// fails with ErrBudgetExceeded without invoking the wrapped agent or leaking an
// active-agent slot when AcquireAgent fails.
func TestBudgetAgentAcquireFailureDoesNotInvokeAgent(t *testing.T) {
	tracker := runtime.NewBudgetTracker(runtime.Budget{MaxConcurrency: 1})
	if err := tracker.AcquireAgent(); err != nil {
		t.Fatalf("setup AcquireAgent: %v", err)
	}
	defer tracker.ReleaseAgent()

	m := &mockAgent{id: "blocked", output: "should-not-run"}
	ba := &budgetAgent{Agent: m, tracker: tracker}
	if _, err := ba.Reply(context.Background(), "t"); !errors.Is(err, agenterrors.ErrBudgetExceeded) {
		t.Fatalf("Reply err = %v, want ErrBudgetExceeded", err)
	}
	if m.calls.Load() != 0 {
		t.Fatalf("agent calls = %d, want 0", m.calls.Load())
	}
	if got := tracker.ActiveAgents(); got != 1 {
		t.Fatalf("active agents = %d, want 1", got)
	}
}
