package team

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func startLoop(t *testing.T, run func(context.Context) error) (context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx) }()
	return cancel, errCh
}

func expectLoopResult(t *testing.T, errCh chan error, want error) {
	t.Helper()
	select {
	case err := <-errCh:
		if want == nil {
			if err != nil {
				t.Fatalf("loop returned %v, want nil", err)
			}
			return
		}
		if !errors.Is(err, want) {
			t.Fatalf("loop returned %v, want %v", err, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("loop did not terminate")
	}
}

func TestRunLeaderLoop_AssignsAndCompletes(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "shared task", "")
	if err != nil {
		t.Fatal(err)
	}

	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, task Task) (string, error) {
			return "finished " + task.ID, nil
		})
	})

	expectLoopResult(t, leaderErr, nil)
	done, ok := tm.Board().Get(task.ID)
	if !ok || done.Status != TaskCompleted || done.Assignee != "worker1" || done.Result != "finished "+task.ID {
		t.Fatalf("unexpected final task: %+v", done)
	}
	cancelWorker()
	expectLoopResult(t, workerErr, context.Canceled)
}

func TestRunLeaderLoop_TwoWorkersOneDispatchCycle(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	for _, name := range []string{"worker1", "worker2"} {
		if _, err := tm.AddMember(name, "w"); err != nil {
			t.Fatal(err)
		}
	}
	for _, title := range []string{"task one", "task two"} {
		if _, err := tm.AddTask("leader", title, ""); err != nil {
			t.Fatal(err)
		}
	}

	var handled atomic.Int32
	worker := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			return RunWorkerLoop(ctx, tm, name, func(_ context.Context, _ Task) (string, error) {
				handled.Add(1)
				return "ok", nil
			})
		}
	}
	cancelOne, errOne := startLoop(t, worker("worker1"))
	defer cancelOne()
	cancelTwo, errTwo := startLoop(t, worker("worker2"))
	defer cancelTwo()
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()

	expectLoopResult(t, leaderErr, nil)
	if handled.Load() != 2 {
		t.Fatalf("want both tasks handled, got %d", handled.Load())
	}
	for _, task := range tm.Board().Tasks() {
		if task.Status != TaskCompleted {
			t.Fatalf("task not completed: %+v", task)
		}
	}
	cancelOne()
	cancelTwo()
	expectLoopResult(t, errOne, context.Canceled)
	expectLoopResult(t, errTwo, context.Canceled)
}

func TestRunWorkerLoop_StartsAfterAssignment(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "already assigned", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}

	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			return "late but done", nil
		})
	})
	waitForCondition(t, 5*time.Second, func() bool {
		done, ok := tm.Board().Get(task.ID)
		return ok && done.Status == TaskCompleted
	})
	cancelWorker()
	expectLoopResult(t, workerErr, context.Canceled)

	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()
	expectLoopResult(t, leaderErr, nil)
}

func TestRunLeaderLoop_FailedTask(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AddTask("leader", "doomed", ""); err != nil {
		t.Fatal(err)
	}
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			return "", errors.New("boom")
		})
	})
	defer func() {
		cancelWorker()
		expectLoopResult(t, workerErr, context.Canceled)
	}()
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()

	select {
	case err := <-leaderErr:
		var failed *TasksFailedError
		if !errors.As(err, &failed) {
			t.Fatalf("want TasksFailedError, got %v", err)
		}
		if len(failed.Failed) != 1 || failed.Failed[0].Result != "boom" {
			t.Fatalf("unexpected failure report: %+v", failed.Failed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("leader loop did not terminate")
	}
}

func TestRunLeaderLoop_StrandedTaskReassigned(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "leaving"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "stranded", "")
	if err != nil {
		t.Fatal(err)
	}
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()

	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(task.ID)
		return ok && current.Status == TaskAssigned && current.Assignee == "worker1"
	})
	if _, err := tm.AddMember("worker2", "replacement"); err != nil {
		t.Fatal(err)
	}
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker2", func(_ context.Context, _ Task) (string, error) {
			return "rescued", nil
		})
	})
	defer func() {
		cancelWorker()
		expectLoopResult(t, workerErr, context.Canceled)
	}()
	if err := tm.RemoveMember("worker1"); err != nil {
		t.Fatal(err)
	}

	expectLoopResult(t, leaderErr, nil)
	done, _ := tm.Board().Get(task.ID)
	if done.Assignee != "worker2" || done.Status != TaskCompleted {
		t.Fatalf("stranded task not rescued: %+v", done)
	}
}

func TestRunLeaderLoop_NoMembers(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddTask("leader", "orphan", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := RunLeaderLoop(ctx, tm, nil); !errors.Is(err, ErrNoMembers) {
		t.Fatalf("want ErrNoMembers, got %v", err)
	}
}

func TestRunLeaderLoop_EmptyBoardWaits(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := RunLeaderLoop(ctx, tm, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
}

func TestRunLeaderLoop_DisbandTerminatesLoops(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "in flight", "")
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			<-gate
			return "done", nil
		})
	})
	defer cancelWorker()
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelLeader()

	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(task.ID)
		return ok && current.Status == TaskAssigned
	})
	tm.Disband()
	close(gate)

	select {
	case err := <-leaderErr:
		if !errors.Is(err, ErrBoardClosed) && !errors.Is(err, ErrNoMembers) {
			t.Fatalf("leader: want ErrBoardClosed or ErrNoMembers, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("leader loop survived Disband")
	}
	select {
	case err := <-workerErr:
		if !errors.Is(err, ErrNotMember) && !errors.Is(err, ErrMemberRemoved) && !errors.Is(err, ErrBoardClosed) {
			t.Fatalf("worker: want removal/closed error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker loop survived Disband")
	}
}

func TestRunLeaderLoop_OwnershipEnforced(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	cancelFirst, firstErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, nil) })
	defer cancelFirst()
	waitForCondition(t, 5*time.Second, func() bool {
		tm.mu.RLock()
		defer tm.mu.RUnlock()
		return tm.leaderLoopToken != ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := RunLeaderLoop(ctx, tm, nil); !errors.Is(err, ErrLoopRunning) {
		t.Fatalf("want ErrLoopRunning, got %v", err)
	}
	cancelFirst()
	expectLoopResult(t, firstErr, context.Canceled)
}

func TestRunWorkerLoop_OwnershipEnforced(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	handler := func(_ context.Context, _ Task) (string, error) { return "ok", nil }
	cancelFirst, firstErr := startLoop(t, func(ctx context.Context) error { return RunWorkerLoop(ctx, tm, "worker1", handler) })
	defer cancelFirst()
	waitForCondition(t, 5*time.Second, func() bool {
		tm.mu.RLock()
		defer tm.mu.RUnlock()
		return tm.memberLoopTokens["worker1"] != ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := RunWorkerLoop(ctx, tm, "worker1", handler); !errors.Is(err, ErrLoopRunning) {
		t.Fatalf("want ErrLoopRunning, got %v", err)
	}
	cancelFirst()
	expectLoopResult(t, firstErr, context.Canceled)
}

func TestRunWorkerLoop_RemovedMemberExits(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			return "ok", nil
		})
	})
	defer cancelWorker()
	waitForCondition(t, 5*time.Second, func() bool {
		tm.mu.RLock()
		defer tm.mu.RUnlock()
		return tm.memberLoopTokens["worker1"] != ""
	})
	if err := tm.RemoveMember("worker1"); err != nil {
		t.Fatal(err)
	}
	expectLoopResult(t, workerErr, ErrMemberRemoved)
}

func TestRunWorkerLoop_CompletionErrorAfterRemoveExits(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	gate := make(chan struct{})
	var calls atomic.Int32
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			<-gate
			return "done", nil
		})
	})
	defer cancelWorker()
	<-started
	if err := tm.RemoveMember("worker1"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	expectLoopResult(t, workerErr, ErrNotMember)
	if calls.Load() != 1 {
		t.Fatalf("handler should run exactly once, ran %d times", calls.Load())
	}
}

func TestRunLeaderLoop_CustomPolicy(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	for _, name := range []string{"worker1", "worker2"} {
		if _, err := tm.AddMember(name, "w"); err != nil {
			t.Fatal(err)
		}
	}
	task, err := tm.AddTask("leader", "pick second", "")
	if err != nil {
		t.Fatal(err)
	}
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker2", func(_ context.Context, _ Task) (string, error) {
			return "ok", nil
		})
	})
	defer func() {
		cancelWorker()
		expectLoopResult(t, workerErr, context.Canceled)
	}()
	policy := func(_ Task, idle []string) string {
		for _, name := range idle {
			if name == "worker2" {
				return name
			}
		}
		return ""
	}
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, policy) })
	defer cancelLeader()
	expectLoopResult(t, leaderErr, nil)
	done, _ := tm.Board().Get(task.ID)
	if done.Assignee != "worker2" {
		t.Fatalf("policy ignored: %+v", done)
	}
}

func TestRunLeaderLoop_TerminalResultPrecedesClosedBoard(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	task, err := tm.AddTask("leader", "done before close", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Board().Assign(task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Board().Complete(task.ID, "worker1", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := tm.Board().Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := RunLeaderLoop(ctx, tm, nil); err != nil {
		t.Fatalf("terminal snapshot should win over closed board, got %v", err)
	}
}

func TestRunWorkerLoop_ReassignSameMemberReruns(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "retry me", "")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			if calls.Add(1) == 1 {
				return "", errors.New("first attempt fails")
			}
			return "second attempt works", nil
		})
	})
	defer func() {
		cancelWorker()
		expectLoopResult(t, workerErr, context.Canceled)
	}()

	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(task.ID)
		return ok && current.Status == TaskFailed
	})
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(task.ID)
		return ok && current.Status == TaskCompleted
	})
	if calls.Load() != 2 {
		t.Fatalf("want 2 handler runs, got %d", calls.Load())
	}
}

func TestRunWorkerLoop_DisbandReuseDoesNotCompleteNewBoardTask(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	oldTask, err := tm.AddTask("leader", "OLD task", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", oldTask.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	oldBoard := tm.Board()

	started := make(chan struct{})
	gate := make(chan struct{})
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			close(started)
			<-gate
			return "OLD-RESULT", nil
		})
	})
	defer cancelWorker()
	<-started

	tm.Disband()
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	newTask, err := tm.AddTask("leader", "NEW task", "")
	if err != nil {
		t.Fatal(err)
	}
	if newTask.ID != oldTask.ID {
		t.Fatalf("expected colliding IDs, old=%s new=%s", oldTask.ID, newTask.ID)
	}
	newBoard := tm.Board()
	if newBoard == oldBoard {
		t.Fatal("expected a recreated board")
	}
	close(gate)

	select {
	case err := <-workerErr:
		if !errors.Is(err, ErrBoardClosed) && !errors.Is(err, ErrNotMember) && !errors.Is(err, ErrMemberRemoved) {
			t.Fatalf("worker: want closed/removed error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker loop did not exit after Disband")
	}
	got, ok := newBoard.Get(newTask.ID)
	if !ok {
		t.Fatal("new task missing")
	}
	if got.Status != TaskPending || got.Assignee != "" || got.Result != "" {
		t.Fatalf("old worker contaminated the recreated board: %+v", got)
	}
}

func TestRunLeaderLoop_DisbandReuseDoesNotDispatchNewBoardTask(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	oldTask, err := tm.AddTask("leader", "OLD task", "")
	if err != nil {
		t.Fatal(err)
	}
	oldBoard := tm.Board()

	gate := make(chan struct{})
	policy := func(_ Task, idle []string) string {
		<-gate
		if len(idle) == 0 {
			return ""
		}
		return idle[0]
	}
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error { return RunLeaderLoop(ctx, tm, policy) })
	defer cancelLeader()
	waitForCondition(t, 5*time.Second, func() bool {
		tm.mu.RLock()
		defer tm.mu.RUnlock()
		return tm.leaderLoopToken != ""
	})

	tm.Disband()
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	newTask, err := tm.AddTask("leader", "NEW task", "")
	if err != nil {
		t.Fatal(err)
	}
	if newTask.ID != oldTask.ID {
		t.Fatalf("expected colliding IDs, old=%s new=%s", oldTask.ID, newTask.ID)
	}
	newBoard := tm.Board()
	if newBoard == oldBoard {
		t.Fatal("expected a recreated board")
	}
	close(gate)

	select {
	case err := <-leaderErr:
		if !errors.Is(err, ErrBoardClosed) && !errors.Is(err, ErrNoMembers) {
			t.Fatalf("leader: want closed/no-members error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("leader loop did not exit after Disband")
	}
	got, ok := newBoard.Get(newTask.ID)
	if !ok {
		t.Fatal("new task missing")
	}
	if got.Status != TaskPending || got.Assignee != "" {
		t.Fatalf("old leader dispatched onto the recreated board: %+v", got)
	}
}

func TestRunWorkerLoop_DisbandBeforeBoardCaptureDoesNotCompleteNewBoardTask(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var newTaskID string
	workerLoopHook = func() {
		tm.Disband()
		if _, err := tm.AddMember("worker1", "w"); err != nil {
			t.Errorf("re-add member: %v", err)
			return
		}
		task, err := tm.AddTask("leader", "NEW task", "")
		if err != nil {
			t.Errorf("add task: %v", err)
			return
		}
		newTaskID = task.ID
		if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
			t.Errorf("assign task: %v", err)
		}
	}
	defer func() { workerLoopHook = nil }()

	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(_ context.Context, _ Task) (string, error) {
			calls.Add(1)
			return "OLD-WORKER-RESULT", nil
		})
	})
	defer cancelWorker()

	select {
	case err := <-workerErr:
		if !errors.Is(err, ErrMemberRemoved) && !errors.Is(err, ErrBoardClosed) {
			t.Fatalf("worker: want removed/closed error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker loop did not exit after Disband")
	}
	if calls.Load() != 0 {
		t.Fatalf("old worker ran the handler %d times on the recreated board", calls.Load())
	}
	task, ok := tm.Board().Get(newTaskID)
	if !ok {
		t.Fatal("new task missing")
	}
	if task.Status != TaskAssigned || task.Assignee != "worker1" || task.Result != "" {
		t.Fatalf("old worker contaminated the recreated board: %+v", task)
	}
}

func TestRunLeaderLoop_DisbandBeforeBoardCaptureDoesNotDispatchToNewBoard(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}

	var newTaskID string
	leaderLoopHook = func() {
		tm.Disband()
		if _, err := tm.AddMember("worker1", "w"); err != nil {
			t.Errorf("re-add member: %v", err)
			return
		}
		task, err := tm.AddTask("leader", "NEW task", "")
		if err != nil {
			t.Errorf("add task: %v", err)
			return
		}
		newTaskID = task.ID
	}
	defer func() { leaderLoopHook = nil }()

	dispatched := make(chan Task, 1)
	policy := func(task Task, idle []string) string {
		if len(idle) == 0 {
			return ""
		}
		select {
		case dispatched <- task:
		default:
		}
		return idle[0]
	}
	cancelLeader, leaderErr := startLoop(t, func(ctx context.Context) error {
		return RunLeaderLoop(ctx, tm, policy)
	})
	defer cancelLeader()

	select {
	case err := <-leaderErr:
		if !errors.Is(err, ErrBoardClosed) {
			t.Fatalf("leader: want ErrBoardClosed, got %v", err)
		}
	case task := <-dispatched:
		t.Fatalf("old leader dispatched onto the recreated board: %+v", task)
	case <-time.After(10 * time.Second):
		t.Fatal("leader loop did not exit after Disband")
	}
	task, ok := tm.Board().Get(newTaskID)
	if !ok {
		t.Fatal("new task missing")
	}
	if task.Status != TaskPending || task.Assignee != "" {
		t.Fatalf("old leader dispatched onto the recreated board: %+v", task)
	}
}

func TestRunWorkerLoop_StaleSnapshotDoesNotRerunReassignedTask(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	for _, name := range []string{"amy", "bob"} {
		if _, err := tm.AddMember(name, "w"); err != nil {
			t.Fatal(err)
		}
	}
	first, err := tm.AddTask("leader", "first", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := tm.AddTask("leader", "second", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first.ID, second.ID} {
		if _, err := tm.AssignTask("leader", id, "amy"); err != nil {
			t.Fatal(err)
		}
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var secondRuns atomic.Int32
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "amy", func(_ context.Context, task Task) (string, error) {
			switch task.ID {
			case first.ID:
				close(started)
				<-release
				return "first done", nil
			case second.ID:
				secondRuns.Add(1)
				return "amy ran the reassigned task", nil
			default:
				return "barrier done", nil
			}
		})
	})
	defer cancelWorker()
	<-started

	// While amy is busy with the first task, the leader reassigns the second
	// task to bob and bob completes it. Amy's scan snapshot still lists the
	// second task as assigned to her at the old version.
	if _, err := tm.AssignTask("leader", second.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.CompleteTask("bob", second.ID, "bob done"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(first.ID)
		return ok && current.Status == TaskCompleted
	})

	// A third task assigned to amy is dispatched by a later scan of the same
	// loop goroutine, so its completion proves the stale second-task slot was
	// already passed.
	barrier, err := tm.AddTask("leader", "barrier", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", barrier.ID, "amy"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		current, ok := tm.Board().Get(barrier.ID)
		return ok && current.Status == TaskCompleted
	})
	if runs := secondRuns.Load(); runs != 0 {
		t.Fatalf("reassigned task ran %d times for the old assignee, want 0", runs)
	}
	current, ok := tm.Board().Get(second.ID)
	if !ok || current.Result != "bob done" || current.Assignee != "bob" {
		t.Fatalf("second task state was contaminated: %+v", current)
	}
	cancelWorker()
	expectLoopResult(t, workerErr, context.Canceled)
}

func TestRunWorkerLoop_RemoveMemberCancelsRunningHandler(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "long running", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	causes := make(chan error, 1)
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(hctx context.Context, _ Task) (string, error) {
			close(started)
			<-hctx.Done()
			causes <- context.Cause(hctx)
			return "", hctx.Err()
		})
	})
	defer cancelWorker()
	<-started
	if err := tm.RemoveMember("worker1"); err != nil {
		t.Fatal(err)
	}
	select {
	case cause := <-causes:
		if !errors.Is(cause, ErrMemberRemoved) {
			t.Fatalf("handler context cause: want ErrMemberRemoved, got %v", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("running handler context was not canceled after RemoveMember")
	}
	select {
	case err := <-workerErr:
		if !errors.Is(err, ErrNotMember) && !errors.Is(err, ErrMemberRemoved) {
			t.Fatalf("loop exit: want removal error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker loop did not exit after RemoveMember")
	}
}

func TestRunWorkerLoop_DisbandCancelsRunningHandler(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "long running", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	causes := make(chan error, 1)
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(hctx context.Context, _ Task) (string, error) {
			close(started)
			<-hctx.Done()
			causes <- context.Cause(hctx)
			return "", hctx.Err()
		})
	})
	defer cancelWorker()
	<-started
	tm.Disband()
	select {
	case cause := <-causes:
		if !errors.Is(cause, ErrMemberRemoved) && !errors.Is(cause, ErrBoardClosed) {
			t.Fatalf("handler context cause: want removal/closed cause, got %v", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("running handler context was not canceled after Disband")
	}
	select {
	case err := <-workerErr:
		if !errors.Is(err, ErrNotMember) && !errors.Is(err, ErrMemberRemoved) && !errors.Is(err, ErrBoardClosed) {
			t.Fatalf("loop exit: want removal/closed error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker loop did not exit after Disband")
	}
}

func TestRunWorkerLoop_BoardCloseCancelsRunningHandler(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "long running", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	causes := make(chan error, 1)
	cancelWorker, workerErr := startLoop(t, func(ctx context.Context) error {
		return RunWorkerLoop(ctx, tm, "worker1", func(hctx context.Context, _ Task) (string, error) {
			close(started)
			<-hctx.Done()
			causes <- context.Cause(hctx)
			return "", hctx.Err()
		})
	})
	defer cancelWorker()
	<-started
	if err := tm.Board().Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case cause := <-causes:
		if !errors.Is(cause, ErrBoardClosed) {
			t.Fatalf("handler context cause: want ErrBoardClosed, got %v", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("running handler context was not canceled after board Close")
	}
	expectLoopResult(t, workerErr, ErrBoardClosed)
}
