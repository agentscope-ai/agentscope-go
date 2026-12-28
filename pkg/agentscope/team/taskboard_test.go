package team

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestTaskBoard_AddAssignComplete(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()

	task, err := board.Add("write report", "quarterly numbers")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskPending || task.ID != "1" || task.Version != 1 {
		t.Fatalf("unexpected new task: %+v", task)
	}

	assigned, err := board.Assign(task.ID, "worker1")
	if err != nil {
		t.Fatal(err)
	}
	if assigned.Status != TaskAssigned || assigned.Assignee != "worker1" || assigned.Version != 2 {
		t.Fatalf("unexpected assigned task: %+v", assigned)
	}

	done, err := board.Complete(task.ID, "worker1", "report attached")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != TaskCompleted || done.Result != "report attached" || done.Version != 3 {
		t.Fatalf("unexpected completed task: %+v", done)
	}
	if !done.UpdatedAt.After(assigned.UpdatedAt) && !done.UpdatedAt.Equal(assigned.UpdatedAt) {
		t.Fatal("UpdatedAt should not move backwards")
	}
}

func TestTaskBoard_AddEmptyTitle(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()
	if _, err := board.Add("   ", ""); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("want ErrInvalidTask, got %v", err)
	}
}

func TestTaskBoard_AssignErrors(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()

	if _, err := board.Assign("99", "worker1"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("want ErrTaskNotFound, got %v", err)
	}
	task, err := board.Add("task", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := board.Assign(task.ID, " "); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("want ErrInvalidTask, got %v", err)
	}
	if _, err := board.Complete(task.ID, "worker1", ""); !errors.Is(err, ErrInvalidTaskState) {
		t.Fatalf("completing a pending task should fail, got %v", err)
	}
	if _, err := board.Assign(task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	if _, err := board.Complete(task.ID, "intruder", ""); !errors.Is(err, ErrNotAssignee) {
		t.Fatalf("want ErrNotAssignee, got %v", err)
	}
	if _, err := board.Complete(task.ID, "worker1", "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := board.Assign(task.ID, "worker2"); !errors.Is(err, ErrInvalidTaskState) {
		t.Fatalf("assigning a completed task should fail, got %v", err)
	}
}

func TestTaskBoard_FailAndRetry(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()

	task, err := board.Add("flaky", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := board.Assign(task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	failed, err := board.Fail(task.ID, "worker1", "timeout")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != TaskFailed || failed.Result != "timeout" {
		t.Fatalf("unexpected failed task: %+v", failed)
	}
	retried, err := board.Assign(task.ID, "worker2")
	if err != nil {
		t.Fatal(err)
	}
	if retried.Status != TaskAssigned || retried.Assignee != "worker2" || retried.Result != "" {
		t.Fatalf("retry should clear result: %+v", retried)
	}
}

func TestTaskBoard_ReassignWhileAssigned(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()
	task, err := board.Add("task", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := board.Assign(task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	reassigned, err := board.Assign(task.ID, "worker2")
	if err != nil {
		t.Fatal(err)
	}
	if reassigned.Assignee != "worker2" {
		t.Fatalf("reassignment failed: %+v", reassigned)
	}
	if _, err := board.Complete(task.ID, "worker1", ""); !errors.Is(err, ErrNotAssignee) {
		t.Fatalf("old assignee should be rejected, got %v", err)
	}
}

func TestTaskBoard_ReadsReturnCopies(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()
	if _, err := board.Add("task", ""); err != nil {
		t.Fatal(err)
	}
	tasks := board.Tasks()
	tasks[0].Title = "mutated"
	got, ok := board.Get("1")
	if !ok || got.Title != "task" {
		t.Fatalf("board mutated through returned slice: %+v", got)
	}
	got.Title = "mutated again"
	again, _ := board.Get("1")
	if again.Title != "task" {
		t.Fatal("board mutated through returned task")
	}
}

func TestTaskBoard_CloseSemantics(t *testing.T) {
	board := NewTaskBoard()
	if _, err := board.Add("task", ""); err != nil {
		t.Fatal(err)
	}
	if err := board.Close(); err != nil {
		t.Fatal(err)
	}
	if err := board.Close(); err != nil {
		t.Fatalf("Close should be idempotent, got %v", err)
	}
	if _, err := board.Add("another", ""); !errors.Is(err, ErrBoardClosed) {
		t.Fatalf("want ErrBoardClosed, got %v", err)
	}
	select {
	case <-board.Done():
	default:
		t.Fatal("Done should be closed after Close")
	}
	select {
	case <-board.Changes():
	default:
		t.Fatal("Changes should be closed after Close")
	}
	select {
	case <-board.Changes():
	default:
		t.Fatal("Changes must stay closed forever after Close")
	}
	if tasks := board.Tasks(); len(tasks) != 1 {
		t.Fatalf("closed board should stay readable, got %d tasks", len(tasks))
	}
}

func TestTaskBoard_ConcurrentAddsSerialized(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()

	const writers = 8
	const perWriter = 25
	var wg sync.WaitGroup
	for writer := 0; writer < writers; writer++ {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for index := 0; index < perWriter; index++ {
				if _, err := board.Add(fmt.Sprintf("task-%d-%d", writer, index), ""); err != nil {
					t.Errorf("add failed: %v", err)
					return
				}
			}
		}(writer)
	}
	wg.Wait()

	tasks := board.Tasks()
	if len(tasks) != writers*perWriter {
		t.Fatalf("want %d tasks, got %d", writers*perWriter, len(tasks))
	}
	seen := make(map[string]bool, len(tasks))
	for index, task := range tasks {
		if seen[task.ID] {
			t.Fatalf("duplicate ID %s", task.ID)
		}
		seen[task.ID] = true
		if task.ID != fmt.Sprint(index+1) {
			t.Fatalf("IDs should be sequential in order, got %s at %d", task.ID, index)
		}
	}
}

func TestTaskBoard_ConcurrentCompleteSingleWinner(t *testing.T) {
	board := NewTaskBoard()
	defer func() { _ = board.Close() }()
	task, err := board.Add("race", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := board.Assign(task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}

	const racers = 16
	var wg sync.WaitGroup
	results := make(chan error, racers)
	for racer := 0; racer < racers; racer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := board.Complete(task.ID, "worker1", "done")
			results <- err
		}()
	}
	wg.Wait()
	close(results)

	winners := 0
	for err := range results {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, ErrInvalidTaskState) {
			t.Fatalf("unexpected loser error: %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("want exactly one winner, got %d", winners)
	}
}

func TestTaskBoard_ConcurrentCloseAndOps(t *testing.T) {
	board := NewTaskBoard()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for index := 0; index < 50; index++ {
					_, _ = board.Add("task", "")
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = board.Close()
		}()
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent Close and ops deadlocked")
	}
}

func TestTeam_TaskWrappers(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "does work"); err != nil {
		t.Fatal(err)
	}

	if _, err := tm.AddTask("worker1", "nope", ""); err == nil {
		t.Fatal("non-leader should not add tasks")
	}
	task, err := tm.AddTask("leader", "shared task", "details")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", task.ID, "ghost"); !errors.Is(err, ErrNotMember) {
		t.Fatalf("want ErrNotMember, got %v", err)
	}
	if _, err := tm.AssignTask("worker1", task.ID, "worker1"); err == nil {
		t.Fatal("non-leader should not assign tasks")
	}
	if _, err := tm.AssignTask("leader", task.ID, "worker1"); err != nil {
		t.Fatal(err)
	}

	member := tm.GetMember("worker1")
	select {
	case msg := <-member.Inbox:
		if msg == nil {
			t.Fatal("expected assignment notification")
		}
	default:
		t.Fatal("assignment should notify the member inbox")
	}

	if _, err := tm.CompleteTask("leader", task.ID, "done"); !errors.Is(err, ErrNotMember) {
		t.Fatalf("leader is not a member: %v", err)
	}
	done, err := tm.CompleteTask("worker1", task.ID, "finished")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != TaskCompleted {
		t.Fatalf("want completed, got %+v", done)
	}
}

func TestTeam_AssignTaskDisbandStress(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := 0; round < 20; round++ {
			tm := NewTeam("alpha", "desc", "leader")
			_, _ = tm.AddMember("worker1", "w")
			task, err := tm.AddTask("leader", "task", "")
			if err != nil {
				t.Errorf("add: %v", err)
				return
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = tm.AssignTask("leader", task.ID, "worker1")
			}()
			go func() {
				defer wg.Done()
				tm.Disband()
			}()
			wg.Wait()
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("AssignTask vs Disband deadlocked")
	}
}

func TestTeam_BoardRecreatedAfterDisband(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	first := tm.Board()
	if _, err := first.Add("task", ""); err != nil {
		t.Fatal(err)
	}
	tm.Disband()
	select {
	case <-first.Done():
	default:
		t.Fatal("Disband should close the board")
	}
	second := tm.Board()
	if second == first {
		t.Fatal("Board should be recreated after Disband")
	}
	if tasks := second.Tasks(); len(tasks) != 0 {
		t.Fatalf("fresh board should be empty, got %d tasks", len(tasks))
	}
}
