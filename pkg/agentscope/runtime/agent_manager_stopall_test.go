package runtime

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// TestPriorityQueueStopAllNeverAdmitsQueued pins the shutdown guarantee: an
// executor queued when StopAll begins is never started, even though stopping
// the running agent frees its concurrency slot before StopAll reaches the
// queued waiter. Two blockers hold the two slots: the fast one frees a slot
// as soon as it is stopped, while the slow one keeps StopAll busy for its
// shutdown grace, widening the admission window whenever the fast blocker is
// stopped first. StopAll visits agents in map order, so the scenario repeats
// to cover that interleaving. Admission is observed through the start hook:
// an admitted executor counts as started even if its canceled model call
// never runs.
func TestPriorityQueueStopAllNeverAdmitsQueued(t *testing.T) {
	for round := 0; round < 32; round++ {
		bt := NewBudgetTracker(Budget{MaxConcurrency: 2})
		hooks := NewSessionHookManager()
		am := NewPriorityAgentManager(bt, hooks, 4)
		rec := &priorityRecorder{}
		var startMu sync.Mutex
		var starts []string
		hooks.Register(&FuncHook{
			Fn: func(_ SessionHookEvent, payload any) error {
				name, _ := payload.(map[string]any)["agent_name"].(string)
				startMu.Lock()
				starts = append(starts, name)
				startMu.Unlock()
				return nil
			},
			Evts: []SessionHookEvent{HookSubagentStart},
		})
		if _, err := am.Spawn(context.Background(),
			&priorityRecordingModel{label: "fast", rec: rec, delay: time.Hour},
			&AgentConfig{Name: "fast", Background: true}, "block"); err != nil {
			t.Fatalf("round %d fast Spawn: %v", round, err)
		}
		if _, err := am.Spawn(context.Background(),
			&slowCancelModel{label: "slow", rec: rec, grace: 50 * time.Millisecond},
			&AgentConfig{Name: "slow", Background: true}, "block"); err != nil {
			t.Fatalf("round %d slow Spawn: %v", round, err)
		}
		waitForRecorder(t, rec, "fast")
		waitForRecorder(t, rec, "slow")
		queued, err := am.Spawn(context.Background(),
			&priorityRecordingModel{label: "queued", rec: rec},
			&AgentConfig{Name: "queued", Background: true}, "task")
		if err != nil {
			t.Fatalf("round %d queued Spawn: %v", round, err)
		}
		if queued.Info().Status != AgentStatusQueued {
			t.Fatalf("round %d: queued status = %v, want Queued before shutdown", round, queued.Info().Status)
		}
		am.StopAll()
		waitAllWithTimeout(t, am)
		startMu.Lock()
		started := append([]string(nil), starts...)
		startMu.Unlock()
		for _, name := range started {
			if name == "queued" {
				t.Fatalf("round %d: queued executor was admitted during StopAll (starts %v)", round, started)
			}
		}
		for _, name := range rec.snapshot() {
			if name == "queued" {
				t.Fatalf("round %d: queued executor ran during StopAll: %v", round, rec.snapshot())
			}
		}
		if got := queued.Info().Status; got != AgentStatusStopped {
			t.Fatalf("round %d: queued status after StopAll = %v, want Stopped", round, got)
		}
	}
}

// waitForRecorder blocks until label was recorded, so shutdown starts with
// the blocker actually executing rather than merely admitted.
func waitForRecorder(t *testing.T, rec *priorityRecorder, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, got := range rec.snapshot() {
			if got == label {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never started", label)
		}
		time.Sleep(time.Millisecond)
	}
}

// slowCancelModel records its call and, once canceled, keeps the reply alive
// for grace before returning, stretching the window between a slot freeing
// and StopAll moving on.
type slowCancelModel struct {
	label string
	rec   *priorityRecorder
	grace time.Duration
}

func (m *slowCancelModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.rec.record(m.label)
	select {
	case <-ctx.Done():
		time.Sleep(m.grace)
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}},
			IsLast:  true,
		}, nil
	}
}

func (m *slowCancelModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...model.CallOption) (<-chan model.ChatResponse, error) {
	resp, err := m.Chat(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	ch := make(chan model.ChatResponse, 1)
	ch <- *resp
	close(ch)
	return ch, nil
}

func (m *slowCancelModel) CountTokens(_ []*message.Msg, _ []model.ToolSchema) int { return 0 }

// TestPriorityManagerReuseAfterStopAll checks StopAll drains the current
// agents without closing the manager: later spawns still run.
func TestPriorityManagerReuseAfterStopAll(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	am := NewPriorityAgentManager(bt, nil, 4)
	rec := &priorityRecorder{}
	if _, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "blocker", rec: rec, delay: time.Hour},
		&AgentConfig{Name: "blocker", Background: true}, "block"); err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	if _, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "queued", rec: rec},
		&AgentConfig{Name: "queued", Background: true}, "task"); err != nil {
		t.Fatalf("queued Spawn: %v", err)
	}
	am.StopAll()
	waitAllWithTimeout(t, am)

	ma, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "after", rec: rec},
		&AgentConfig{Name: "after", Background: true}, "task")
	if err != nil {
		t.Fatalf("spawn after StopAll: %v", err)
	}
	waitAllWithTimeout(t, am)
	if ma.Info().Status != AgentStatusDone {
		t.Fatalf("post-StopAll agent status = %v, want Done", ma.Info().Status)
	}
}

// TestPriorityQueueSpawnDuringStopAllRunsAfter checks a background spawn
// arriving while StopAll is draining is not stopped with the shutdown batch
// and is admitted once StopAll returns instead of stranding in the queue.
// The drain is held open deterministically: the blocker's End hook runs in
// its cleanup before done closes, so while the hook blocks, StopAll cannot
// return and the shutdown gate queues the late spawn regardless of slot
// timing. Blocking the model call alone is not enough: on cancellation the
// reply's event forwarder can end the stream while the call still runs,
// freeing the slot and letting StopAll finish early.
// The spawn-and-release window after hookEntered must fit inside Stop's 5s
// wait on done; it is a few microseconds of work in practice.
func TestPriorityQueueSpawnDuringStopAllRunsAfter(t *testing.T) {
	bt := NewBudgetTracker(Budget{MaxConcurrency: 1})
	hooks := NewSessionHookManager()
	am := NewPriorityAgentManager(bt, hooks, 4)

	hookEntered := make(chan struct{})
	hookRelease := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hookRelease) }) }
	t.Cleanup(release)
	hooks.Register(&FuncHook{
		Fn: func(_ SessionHookEvent, payload any) error {
			if name, _ := payload.(map[string]any)["agent_name"].(string); name != "blocker" {
				return nil
			}
			enterOnce.Do(func() { close(hookEntered) })
			select {
			case <-hookRelease:
			case <-time.After(10 * time.Second):
			}
			return nil
		},
		Evts: []SessionHookEvent{HookSubagentEnd},
	})

	rec := &priorityRecorder{}
	blocker, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "blocker", rec: rec, delay: time.Hour},
		&AgentConfig{Name: "blocker", Background: true}, "block")
	if err != nil {
		t.Fatalf("blocker Spawn: %v", err)
	}
	waitForRecorder(t, rec, "blocker")

	stopAllDone := make(chan struct{})
	go func() {
		am.StopAll()
		close(stopAllDone)
	}()
	select {
	case <-hookEntered: // StopAll canceled the blocker and is held in its End hook
	case <-time.After(5 * time.Second):
		t.Fatal("blocker End hook never ran; StopAll did not reach the blocker")
	}

	lateRec := &priorityRecorder{}
	ma, err := am.Spawn(context.Background(),
		&priorityRecordingModel{label: "late", rec: lateRec},
		&AgentConfig{Name: "late", Background: true}, "task")
	if err != nil {
		t.Fatalf("late Spawn: %v", err)
	}
	if ma.Info().Status != AgentStatusQueued {
		t.Fatalf("late spawn status = %v, want Queued while StopAll drains", ma.Info().Status)
	}
	release()
	<-stopAllDone
	waitAllWithTimeout(t, am)
	if got := blocker.Info().Status; got != AgentStatusStopped {
		t.Fatalf("blocker status = %v, want Stopped with the shutdown batch", got)
	}
	if ma.Info().Status != AgentStatusDone {
		t.Fatalf("late agent status = %v, want Done after StopAll", ma.Info().Status)
	}
	if got := lateRec.snapshot(); len(got) != 1 || got[0] != "late" {
		t.Fatalf("late executor runs = %v, want exactly one", got)
	}
}
