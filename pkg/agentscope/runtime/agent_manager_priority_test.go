package runtime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

type priorityRecorder struct {
	mu    sync.Mutex
	order []string
}

func (r *priorityRecorder) record(label string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, label)
}

func (r *priorityRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

type priorityRecordingModel struct {
	label string
	rec   *priorityRecorder
	delay time.Duration
}

func (m *priorityRecordingModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.rec.record(m.label)
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}},
		IsLast:  true,
	}, nil
}

func (m *priorityRecordingModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...model.CallOption) (<-chan model.ChatResponse, error) {
	resp, err := m.Chat(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	ch := make(chan model.ChatResponse, 1)
	ch <- *resp
	close(ch)
	return ch, nil
}

func (m *priorityRecordingModel) CountTokens(_ []*message.Msg, _ []model.ToolSchema) int {
	return 0
}

func waitAllWithTimeout(t *testing.T, am *AgentManager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	am.WaitAll(ctx)
	if ctx.Err() != nil {
		t.Fatal("WaitAll timed out; agents did not terminate")
	}
}

func TestPriorityManagerImmediateAdmission(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)

	ma, err := am.Spawn(context.Background(), &amMockChatModel{delay: 100 * time.Millisecond},
		&AgentConfig{Name: "immediate", Background: true}, "task")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	info := ma.Info()
	if info.Status != AgentStatusRunning {
		t.Fatalf("status = %v, want Running when a slot is free", info.Status)
	}
	if info.StartedAt.IsZero() {
		t.Fatal("StartedAt must be set at admission")
	}
	if am.QueuedCount() != 0 {
		t.Fatalf("QueuedCount = %d, want 0", am.QueuedCount())
	}
	if err := ma.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ma.Info().Status != AgentStatusDone {
		t.Fatalf("final status = %v, want Done", ma.Info().Status)
	}
	if bt.ActiveAgents() != 0 {
		t.Fatalf("ActiveAgents = %d, want 0 after completion", bt.ActiveAgents())
	}
}

func TestPriorityQueueOrdersByPriority(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 8)
	rec := &priorityRecorder{}

	blocker, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "blocker", rec: rec, delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block")
	if err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}

	spawnWaiter := func(name string, priority int) *ManagedAgent {
		t.Helper()
		ma, err := am.Spawn(context.Background(),
			&priorityRecordingModel{label: name, rec: rec, delay: 20 * time.Millisecond},
			&AgentConfig{Name: name, Background: true, Priority: priority}, "task")
		if err != nil {
			t.Fatalf("%s Spawn: %v", name, err)
		}
		info := ma.Info()
		if info.Status != AgentStatusQueued {
			t.Fatalf("%s status = %v, want Queued while the slot is held", name, info.Status)
		}
		if !info.StartedAt.IsZero() {
			t.Fatalf("%s StartedAt must be zero while queued", name)
		}
		return ma
	}
	spawnWaiter("low", 1)
	spawnWaiter("high", 5)
	spawnWaiter("mid", 3)

	if am.QueuedCount() != 3 {
		t.Fatalf("QueuedCount = %d, want 3", am.QueuedCount())
	}
	if am.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1 (queued agents hold no slot)", am.ActiveCount())
	}

	if err := blocker.Wait(context.Background()); err != nil {
		t.Fatalf("blocker Wait: %v", err)
	}
	waitAllWithTimeout(t, am)

	got := rec.snapshot()
	want := []string{"blocker", "high", "mid", "low"}
	if len(got) != len(want) {
		t.Fatalf("execution order = %v, want %v", got, want)
	}
	for idx := range want {
		if got[idx] != want[idx] {
			t.Fatalf("execution order = %v, want %v", got, want)
		}
	}
	if am.QueuedCount() != 0 || bt.ActiveAgents() != 0 {
		t.Fatalf("queue/budget not drained: queued=%d active=%d", am.QueuedCount(), bt.ActiveAgents())
	}
}

func TestPriorityQueueFIFOForEqualPriority(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 8)
	rec := &priorityRecorder{}

	if _, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "blocker", rec: rec, delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	for _, name := range []string{"first", "second", "third"} {
		if _, err := am.Spawn(context.Background(),
			&priorityRecordingModel{label: name, rec: rec, delay: 20 * time.Millisecond},
			&AgentConfig{Name: name, Background: true}, "task"); err != nil {
			t.Fatalf("%s Spawn: %v", name, err)
		}
	}
	waitAllWithTimeout(t, am)

	got := rec.snapshot()
	want := []string{"blocker", "first", "second", "third"}
	if len(got) != len(want) {
		t.Fatalf("execution order = %v, want %v", got, want)
	}
	for idx := range want {
		if got[idx] != want[idx] {
			t.Fatalf("execution order = %v, want %v (FIFO tie-break)", got, want)
		}
	}
}

func TestPriorityQueueBounded(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 2)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	for _, name := range []string{"q1", "q2"} {
		if _, err := am.Spawn(context.Background(), &amMockChatModel{},
			&AgentConfig{Name: name, Background: true}, "task"); err != nil {
			t.Fatalf("%s Spawn: %v", name, err)
		}
	}
	_, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "overflow", Background: true}, "task")
	if err == nil {
		t.Fatal("spawn beyond the queue bound must error")
	}
	if !errors.Is(err, agenterrors.ErrBudgetExceeded) {
		t.Fatalf("overflow error = %v, want ErrBudgetExceeded", err)
	}
	if am.QueuedCount() != 2 {
		t.Fatalf("QueuedCount = %d, want 2", am.QueuedCount())
	}
	if len(am.List()) != 3 {
		t.Fatalf("List size = %d, want 3 (rejected spawn must not register)", len(am.List()))
	}
	am.StopAll()
	waitAllWithTimeout(t, am)
}

func TestPriorityQueueDefaultBound(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 0)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	for idx := 0; idx < defaultMaxQueuedAgents; idx++ {
		if _, err := am.Spawn(context.Background(), &amMockChatModel{},
			&AgentConfig{Background: true}, "task"); err != nil {
			t.Fatalf("spawn %d within default bound: %v", idx, err)
		}
	}
	if am.QueuedCount() != defaultMaxQueuedAgents {
		t.Fatalf("QueuedCount = %d, want %d", am.QueuedCount(), defaultMaxQueuedAgents)
	}
	if _, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Background: true}, "task"); !errors.Is(err, agenterrors.ErrBudgetExceeded) {
		t.Fatalf("spawn past default bound: err = %v, want ErrBudgetExceeded", err)
	}
	am.StopAll()
	waitAllWithTimeout(t, am)
}

func TestPriorityManagerSyncSpawnFailsFast(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	_, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "sync", Priority: 99}, "task")
	if !errors.Is(err, agenterrors.ErrBudgetExceeded) {
		t.Fatalf("sync spawn err = %v, want fail-fast ErrBudgetExceeded", err)
	}
	if am.QueuedCount() != 0 {
		t.Fatalf("sync spawns must not queue: QueuedCount = %d", am.QueuedCount())
	}
	am.StopAll()
	waitAllWithTimeout(t, am)
}

func TestPriorityQueueStopQueued(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)
	rec := &priorityRecorder{}

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 300 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	queued, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "queued", rec: rec},
		&AgentConfig{Name: "queued", Background: true, Priority: 1}, "task")
	if err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	if queued.Info().Status != AgentStatusQueued {
		t.Fatalf("status = %v, want Queued", queued.Info().Status)
	}

	if err := am.Stop(queued.ID); err != nil {
		t.Fatalf("Stop queued: %v", err)
	}
	info := queued.Info()
	if info.Status != AgentStatusStopped {
		t.Fatalf("status after Stop = %v, want Stopped", info.Status)
	}
	if info.FinishedAt.IsZero() {
		t.Fatal("FinishedAt must be set when a queued agent is stopped")
	}
	if err := queued.Wait(context.Background()); err != nil {
		t.Fatalf("Wait on stopped queued agent: %v", err)
	}
	if am.QueuedCount() != 0 {
		t.Fatalf("QueuedCount = %d, want 0 after Stop", am.QueuedCount())
	}
	am.StopAll()
	waitAllWithTimeout(t, am)
	if len(rec.snapshot()) != 0 {
		t.Fatalf("stopped queued agent must never execute: %v", rec.snapshot())
	}
}

func TestPriorityQueueStopAllCoversQueued(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 300 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	for _, name := range []string{"q1", "q2"} {
		if _, err := am.Spawn(context.Background(), &amMockChatModel{},
			&AgentConfig{Name: name, Background: true}, "task"); err != nil {
			t.Fatalf("%s Spawn: %v", name, err)
		}
	}
	am.StopAll()
	waitAllWithTimeout(t, am)

	if am.ActiveCount() != 0 || am.QueuedCount() != 0 {
		t.Fatalf("not drained: active=%d queued=%d", am.ActiveCount(), am.QueuedCount())
	}
	for _, info := range am.List() {
		if info.Status == AgentStatusRunning || info.Status == AgentStatusQueued {
			t.Fatalf("agent %s still %v after StopAll", info.Name, info.Status)
		}
	}
}

func TestPriorityQueueHooksOnAdmission(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	hooks := NewSessionHookManager()
	am := NewPriorityAgentManager(bt, hooks, 4)

	var mu sync.Mutex
	var events []string
	hooks.Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			name, _ := payload.(map[string]any)["agent_name"].(string)
			mu.Lock()
			events = append(events, e.String()+":"+name)
			mu.Unlock()
			return nil
		},
		Evts: []SessionHookEvent{HookSubagentStart, HookSubagentEnd},
	})

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 100 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	if _, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "queued", Background: true, Priority: 1}, "task"); err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	waitAllWithTimeout(t, am)

	mu.Lock()
	defer mu.Unlock()
	want := []string{"subagent_start:blocker", "subagent_end:blocker", "subagent_start:queued", "subagent_end:queued"}
	if len(events) != len(want) {
		t.Fatalf("hook events = %v, want %v", events, want)
	}
	for idx := range want {
		if events[idx] != want[idx] {
			t.Fatalf("hook events = %v, want %v", events, want)
		}
	}
}

func TestPriorityQueueStoppedQueuedSkipsHooks(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	hooks := NewSessionHookManager()
	am := NewPriorityAgentManager(bt, hooks, 4)

	var mu sync.Mutex
	var events []string
	hooks.Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			name, _ := payload.(map[string]any)["agent_name"].(string)
			mu.Lock()
			events = append(events, e.String()+":"+name)
			mu.Unlock()
			return nil
		},
		Evts: []SessionHookEvent{HookSubagentStart, HookSubagentEnd},
	})

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 100 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	queued, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "queued", Background: true}, "task")
	if err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	if err := am.Stop(queued.ID); err != nil {
		t.Fatalf("Stop queued: %v", err)
	}
	waitAllWithTimeout(t, am)

	mu.Lock()
	defer mu.Unlock()
	want := []string{"subagent_start:blocker", "subagent_end:blocker"}
	if len(events) != len(want) {
		t.Fatalf("hook events = %v, want only the blocker's %v", events, want)
	}
	for idx := range want {
		if events[idx] != want[idx] {
			t.Fatalf("hook events = %v, want %v", events, want)
		}
	}
}

func TestPriorityQueueCanceledContextReaped(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)
	rec := &priorityRecorder{}

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	queued, err := am.Spawn(canceledCtx,
		&priorityRecordingModel{label: "queued", rec: rec},
		&AgentConfig{Name: "queued", Background: true}, "task")
	if err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	if queued.Info().Status != AgentStatusQueued {
		t.Fatalf("status = %v, want Queued", queued.Info().Status)
	}
	waitAllWithTimeout(t, am)

	info := queued.Info()
	if info.Status != AgentStatusStopped {
		t.Fatalf("status = %v, want Stopped for a canceled queued agent", info.Status)
	}
	if info.FinishedAt.IsZero() {
		t.Fatal("FinishedAt must be set when a canceled queued agent is reaped")
	}
	if len(rec.snapshot()) != 0 {
		t.Fatalf("canceled queued agent must never execute: %v", rec.snapshot())
	}
	if am.QueuedCount() != 0 || bt.ActiveAgents() != 0 {
		t.Fatalf("not drained: queued=%d active=%d", am.QueuedCount(), bt.ActiveAgents())
	}
}

func TestPriorityQueueTimeoutStartsAtAdmission(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 300 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	queued, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "queued", Background: true, Timeout: 100 * time.Millisecond}, "task")
	if err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	if queued.Info().Status != AgentStatusQueued {
		t.Fatalf("status = %v, want Queued", queued.Info().Status)
	}
	waitAllWithTimeout(t, am)

	if queued.Info().Status != AgentStatusDone {
		t.Fatalf("status = %v, want Done: the timeout clock must start at admission, not enqueue",
			queued.Info().Status)
	}
}

func TestPriorityManagerWithoutBudget(t *testing.T) {
	am := NewPriorityAgentManager(nil, nil, 2)

	ma, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "bg", Background: true, Priority: 3}, "task")
	if err != nil {
		t.Fatalf("background Spawn: %v", err)
	}
	if err := ma.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ma.Info().Status != AgentStatusDone {
		t.Fatalf("status = %v, want Done", ma.Info().Status)
	}
	if am.QueuedCount() != 0 {
		t.Fatalf("QueuedCount = %d, want 0 without a budget", am.QueuedCount())
	}

	syncMa, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "sync"}, "task")
	if err != nil {
		t.Fatalf("sync Spawn: %v", err)
	}
	if syncMa.Info().Status != AgentStatusDone {
		t.Fatalf("sync status = %v, want Done", syncMa.Info().Status)
	}
}

func TestPriorityManagerPlainIgnoresPriority(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewAgentManager(bt, nil)

	if _, err := am.Spawn(context.Background(), &amMockChatModel{delay: 200 * time.Millisecond},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	_, err := am.Spawn(context.Background(), &amMockChatModel{},
		&AgentConfig{Name: "high", Background: true, Priority: 999}, "task")
	if !errors.Is(err, agenterrors.ErrBudgetExceeded) {
		t.Fatalf("plain manager must stay fail-fast: err = %v", err)
	}
	if am.QueuedCount() != 0 {
		t.Fatalf("plain manager must not queue: QueuedCount = %d", am.QueuedCount())
	}
	am.StopAll()
	waitAllWithTimeout(t, am)
}

func TestPriorityQueueConcurrentSpawns(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 2})
	am := NewPriorityAgentManager(bt, nil, 64)

	const spawnCount = 40
	var mu sync.Mutex
	handles := make([]*ManagedAgent, 0, spawnCount)
	var spawnErrs []error
	var wg sync.WaitGroup
	for idx := 0; idx < spawnCount; idx++ {
		wg.Add(1)
		go func(priority int) {
			defer wg.Done()
			ma, err := am.Spawn(context.Background(), &amMockChatModel{delay: 5 * time.Millisecond},
				&AgentConfig{Background: true, Priority: priority}, "task")
			mu.Lock()
			if err != nil {
				spawnErrs = append(spawnErrs, err)
			} else {
				handles = append(handles, ma)
			}
			mu.Unlock()
		}(idx % 5)
	}
	wg.Wait()

	for _, err := range spawnErrs {
		if !errors.Is(err, agenterrors.ErrBudgetExceeded) {
			t.Fatalf("unexpected spawn error: %v", err)
		}
	}
	if len(handles)+len(spawnErrs) != spawnCount {
		t.Fatalf("lost spawns: handles=%d errs=%d", len(handles), len(spawnErrs))
	}
	waitAllWithTimeout(t, am)

	if am.ActiveCount() != 0 || am.QueuedCount() != 0 || bt.ActiveAgents() != 0 {
		t.Fatalf("not drained: active=%d queued=%d budget=%d",
			am.ActiveCount(), am.QueuedCount(), bt.ActiveAgents())
	}
	for _, ma := range handles {
		info := ma.Info()
		if info.Status == AgentStatusRunning || info.Status == AgentStatusQueued {
			t.Fatalf("agent %s still %v after WaitAll", info.Name, info.Status)
		}
	}
}

// TestPriorityManagerSteerableSteerAndAdmitsWaiter reproduces the PR #321
// merge finding: on a priority-enabled manager, a steerable background agent
// must run through the steerable executor (it stays running after its first
// answer and Steer reaches the model), and when it ends, its freed slot must
// admit queued waiters just like a one-shot agent's does.
func TestPriorityManagerSteerableSteerAndAdmitsWaiter(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)
	defer am.StopAll()
	mock := &recordingModel{}

	steerable, err := am.Spawn(context.Background(), mock, &AgentConfig{
		Name: "steerable", Background: true, Steerable: true, Timeout: 10 * time.Second,
	}, "task1")
	if err != nil {
		t.Fatal(err)
	}

	// The steerable agent holds the only concurrency slot, so a plain
	// background agent must wait in the priority queue.
	waiter, err := am.Spawn(context.Background(), mock, &AgentConfig{
		Name: "waiter", Background: true, Timeout: 10 * time.Second,
	}, "waiter-task")
	if err != nil {
		t.Fatal(err)
	}
	if got := waiter.Info().Status; got != AgentStatusQueued {
		t.Fatalf("waiter status = %v, want queued", got)
	}
	if got := am.QueuedCount(); got != 1 {
		t.Fatalf("QueuedCount = %d, want 1", got)
	}

	// After its first answer the steerable agent keeps running, and steered
	// input drives a second turn.
	steerWaitFor(t, func() bool { return mock.saw("task1") })
	if got := steerable.Info().Status; got != AgentStatusRunning {
		t.Fatalf("steerable status after first answer = %v, want running", got)
	}
	if err := am.Steer(steerable.ID, "task2"); err != nil {
		t.Fatalf("Steer on priority manager: %v", err)
	}
	steerWaitFor(t, func() bool { return mock.saw("task2") })

	// Stopping the steerable agent frees the slot; the queued waiter must be
	// admitted and run to completion.
	if err := am.Stop(steerable.ID); err != nil {
		t.Fatalf("Stop steerable: %v", err)
	}
	if got := steerable.Info().Status; got != AgentStatusStopped {
		t.Fatalf("steerable status after Stop = %v, want stopped", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waiter.Wait(ctx); err != nil {
		t.Fatalf("queued waiter not admitted after steerable agent ended: %v", err)
	}
	info := waiter.Info()
	if info.Status != AgentStatusDone {
		t.Fatalf("waiter status = %v, want done (err=%v)", info.Status, info.Err)
	}
	if got := am.QueuedCount(); got != 0 {
		t.Fatalf("QueuedCount after admission = %d, want 0", got)
	}
	if !mock.saw("waiter-task") {
		t.Fatal("waiter task never reached the model")
	}
}
