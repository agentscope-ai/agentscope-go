package team

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// TaskStatus is the lifecycle state of a shared task.
type TaskStatus string

const (
	// TaskPending marks a task that has not been assigned yet.
	TaskPending TaskStatus = "pending"
	// TaskAssigned marks a task owned by a member.
	TaskAssigned TaskStatus = "assigned"
	// TaskCompleted marks a task finished by its assignee.
	TaskCompleted TaskStatus = "completed"
	// TaskFailed marks a task whose assignee reported failure.
	TaskFailed TaskStatus = "failed"
)

// Sentinel errors returned by task board operations.
var (
	// ErrTaskNotFound signals an unknown task ID.
	ErrTaskNotFound = errors.New("team: task not found")
	// ErrBoardClosed signals an operation on a closed board. Operations racing
	// with Close may report it even when the write was applied.
	ErrBoardClosed = errors.New("team: task board closed")
	// ErrInvalidTaskState signals a transition the task's state does not allow.
	ErrInvalidTaskState = errors.New("team: invalid task state")
	// ErrNotAssignee signals a completion or failure report from a member that
	// does not own the task.
	ErrNotAssignee = errors.New("team: caller is not the task assignee")
	// ErrInvalidTask signals malformed task input (empty title or assignee).
	ErrInvalidTask = errors.New("team: invalid task")
)

// Task is one unit of work on the shared board. Values are copies; mutating a
// returned Task never affects the board.
type Task struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Detail    string     `json:"detail,omitempty"`
	Assignee  string     `json:"assignee,omitempty"`
	Status    TaskStatus `json:"status"`
	Result    string     `json:"result,omitempty"`
	Version   int        `json:"version"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// TaskBoard is a shared task board with a single-writer policy: one goroutine
// owns the mutable state and applies every write sequentially, while readers
// load immutable snapshots. It is safe for concurrent use.
type TaskBoard struct {
	commands  chan boardCommand
	snapshot  atomic.Pointer[boardSnapshot]
	changesMu sync.Mutex
	changes   chan struct{}
	done      chan struct{}
	exited    chan struct{}
	closeOnce sync.Once
}

type boardSnapshot struct {
	tasks []Task
}

type boardState struct {
	nextID int
	tasks  map[string]Task
}

type boardCommand struct {
	apply func(*boardState) (Task, error)
	reply chan boardReply
}

type boardReply struct {
	task Task
	err  error
}

// NewTaskBoard creates an empty board and starts its writer goroutine.
// Close stops the writer; a board must not be copied after first use.
func NewTaskBoard() *TaskBoard {
	board := &TaskBoard{
		commands: make(chan boardCommand),
		changes:  make(chan struct{}, 1),
		done:     make(chan struct{}),
		exited:   make(chan struct{}),
	}
	board.snapshot.Store(&boardSnapshot{})
	go board.run()
	return board
}

func (b *TaskBoard) run() {
	defer close(b.exited)
	state := &boardState{nextID: 1, tasks: make(map[string]Task)}
	for {
		select {
		case cmd := <-b.commands:
			task, err := cmd.apply(state)
			if err == nil {
				b.publish(state)
				b.broadcastChange()
			}
			cmd.reply <- boardReply{task: task, err: err}
		case <-b.done:
			return
		}
	}
}

// broadcastChange wakes every current Changes waiter by closing the generation
// channel and replacing it. Close never blocks, so the writer cannot stall.
func (b *TaskBoard) broadcastChange() {
	b.changesMu.Lock()
	close(b.changes)
	b.changes = make(chan struct{})
	b.changesMu.Unlock()
}

func (b *TaskBoard) publish(state *boardState) {
	tasks := make([]Task, 0, len(state.tasks))
	for id := range state.tasks {
		tasks = append(tasks, state.tasks[id])
	}
	sort.Slice(tasks, func(left, right int) bool {
		leftID, _ := strconv.Atoi(tasks[left].ID)
		rightID, _ := strconv.Atoi(tasks[right].ID)
		return leftID < rightID
	})
	b.snapshot.Store(&boardSnapshot{tasks: tasks})
}

func (b *TaskBoard) execute(apply func(*boardState) (Task, error)) (Task, error) {
	reply := make(chan boardReply, 1)
	cmd := boardCommand{apply: apply, reply: reply}
	select {
	case <-b.done:
		return Task{}, ErrBoardClosed
	default:
	}
	select {
	case b.commands <- cmd:
	case <-b.done:
		return Task{}, ErrBoardClosed
	}
	select {
	case result := <-reply:
		return result.task, result.err
	case <-b.done:
		return Task{}, ErrBoardClosed
	}
}

// Add creates a pending task with a sequential ID.
func (b *TaskBoard) Add(title, detail string) (Task, error) {
	if strings.TrimSpace(title) == "" {
		return Task{}, fmt.Errorf("%w: title is required", ErrInvalidTask)
	}
	return b.execute(func(state *boardState) (Task, error) {
		now := time.Now()
		id := strconv.Itoa(state.nextID)
		state.nextID++
		task := Task{
			ID:        id,
			Title:     title,
			Detail:    detail,
			Status:    TaskPending,
			Version:   1,
			CreatedAt: now,
			UpdatedAt: now,
		}
		state.tasks[id] = task
		return task, nil
	})
}

// Assign marks a task as owned by assignee. Pending, assigned (reassignment)
// and failed (retry) tasks can be assigned; completed tasks cannot.
func (b *TaskBoard) Assign(taskID, assignee string) (Task, error) {
	if strings.TrimSpace(assignee) == "" {
		return Task{}, fmt.Errorf("%w: assignee is required", ErrInvalidTask)
	}
	return b.execute(func(state *boardState) (Task, error) {
		task, ok := state.tasks[taskID]
		if !ok {
			return Task{}, fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
		}
		if task.Status == TaskCompleted {
			return Task{}, fmt.Errorf("%w: task %q is completed", ErrInvalidTaskState, taskID)
		}
		task.Assignee = assignee
		task.Status = TaskAssigned
		task.Result = ""
		task.Version++
		task.UpdatedAt = time.Now()
		state.tasks[taskID] = task
		return task, nil
	})
}

// Complete marks an assigned task completed. Only the assignee may complete it.
func (b *TaskBoard) Complete(taskID, assignee, result string) (Task, error) {
	return b.finish(taskID, assignee, result, TaskCompleted)
}

// Fail marks an assigned task failed with a reason. Only the assignee may
// report failure. A failed task can be reassigned for a retry.
func (b *TaskBoard) Fail(taskID, assignee, reason string) (Task, error) {
	return b.finish(taskID, assignee, reason, TaskFailed)
}

func (b *TaskBoard) finish(taskID, assignee, result string, status TaskStatus) (Task, error) {
	return b.execute(func(state *boardState) (Task, error) {
		task, ok := state.tasks[taskID]
		if !ok {
			return Task{}, fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
		}
		if task.Status != TaskAssigned {
			return Task{}, fmt.Errorf("%w: task %q is %s, want assigned", ErrInvalidTaskState, taskID, task.Status)
		}
		if task.Assignee != assignee {
			return Task{}, fmt.Errorf("%w: %q", ErrNotAssignee, assignee)
		}
		task.Status = status
		task.Result = result
		task.Version++
		task.UpdatedAt = time.Now()
		state.tasks[taskID] = task
		return task, nil
	})
}

// Get returns a copy of one task, if present.
func (b *TaskBoard) Get(taskID string) (Task, bool) {
	tasks := b.snapshot.Load().tasks
	for index := range tasks {
		if tasks[index].ID == taskID {
			return tasks[index], true
		}
	}
	return Task{}, false
}

// Tasks returns copies of all tasks ordered by ID.
func (b *TaskBoard) Tasks() []Task {
	snapshot := b.snapshot.Load()
	tasks := make([]Task, len(snapshot.tasks))
	copy(tasks, snapshot.tasks)
	return tasks
}

// Changes returns the current generation channel, which is closed when the
// board next mutates or is closed. Closing broadcasts to every waiter, so any
// number of loops may wait concurrently. Capture the channel BEFORE reading
// state: a mutation between capture and read has already closed the captured
// channel, so the subsequent wait returns immediately and the consumer re-reads.
// Each wake re-scans the whole snapshot, costing O(waiters x tasks) per
// mutation; this is intended for in-memory team scale.
func (b *TaskBoard) Changes() <-chan struct{} {
	b.changesMu.Lock()
	defer b.changesMu.Unlock()
	return b.changes
}

// Done returns a channel closed when the board is closed.
func (b *TaskBoard) Done() <-chan struct{} {
	return b.done
}

// Close stops the writer goroutine and wakes Changes waiters. It is idempotent
// and safe for concurrent use; operations afterwards return ErrBoardClosed.
// Close never replaces the final generation: after Close, Changes returns a
// permanently closed channel.
func (b *TaskBoard) Close() error {
	b.closeOnce.Do(func() {
		close(b.done)
		<-b.exited
		b.changesMu.Lock()
		close(b.changes)
		b.changesMu.Unlock()
	})
	return nil
}

// AddTask adds a pending task to the team board. Only the leader may add tasks.
func (t *Team) AddTask(caller, title, detail string) (Task, error) {
	if caller != t.LeaderName {
		return Task{}, fmt.Errorf("team: only the leader can add tasks")
	}
	return t.Board().Add(title, detail)
}

// Board returns the team's shared task board, creating it on first use.
// After Disband the next call creates a fresh board.
func (t *Team) Board() *TaskBoard {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.boardLocked()
}

// boardLocked returns the board, creating it if needed. The caller must hold
// t.mu for writing (it may assign t.board).
func (t *Team) boardLocked() *TaskBoard {
	if t.board == nil {
		t.board = NewTaskBoard()
	}
	return t.board
}

// AssignTask assigns a board task to a member. Only the leader may assign.
// The board is the source of truth; the member's inbox notification is
// best-effort and may be dropped if the inbox is full or the member leaves
// between the membership check and the send.
func (t *Team) AssignTask(caller, taskID, member string) (Task, error) {
	if caller != t.LeaderName {
		return Task{}, fmt.Errorf("team: only the leader can assign tasks")
	}
	t.mu.RLock()
	_, exists := t.members[member]
	t.mu.RUnlock()
	if !exists {
		return Task{}, fmt.Errorf("%w: %q", ErrNotMember, member)
	}
	task, err := t.Board().Assign(taskID, member)
	if err != nil {
		return Task{}, err
	}
	_ = t.Send(t.LeaderName, member, fmt.Sprintf("task assigned: id=%s title=%s", task.ID, task.Title))
	return task, nil
}

// CompleteTask reports a task completed. The caller must be a current member;
// the board additionally requires the caller to be the task's assignee.
func (t *Team) CompleteTask(caller, taskID, result string) (Task, error) {
	if err := t.requireMember(caller); err != nil {
		return Task{}, err
	}
	return t.Board().Complete(taskID, caller, result)
}

// FailTask reports a task failed. The caller must be a current member and the
// task's assignee.
func (t *Team) FailTask(caller, taskID, reason string) (Task, error) {
	if err := t.requireMember(caller); err != nil {
		return Task{}, err
	}
	return t.Board().Fail(taskID, caller, reason)
}

func (t *Team) requireMember(name string) error {
	t.mu.RLock()
	_, exists := t.members[name]
	t.mu.RUnlock()
	if !exists {
		return fmt.Errorf("%w: %q", ErrNotMember, name)
	}
	return nil
}
