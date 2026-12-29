package team

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
)

// Sentinel errors returned by orchestration loops.
var (
	// ErrLoopRunning signals a second leader loop for one team, or a second
	// worker loop for one member, while the first is still running.
	ErrLoopRunning = errors.New("team: orchestration loop already running")
	// ErrNoMembers signals non-terminal tasks with no members left to run them.
	ErrNoMembers = errors.New("team: no members available")
	// ErrMemberRemoved signals a worker loop whose member left the team.
	ErrMemberRemoved = errors.New("team: member removed")
	// ErrNotMember signals an operation by a name that is not a current member.
	ErrNotMember = errors.New("team: not a team member")
)

// workerLoopHook, when set, runs on the worker goroutine after the membership
// check releases t.mu and before the loop starts. Tests use it to interleave
// Disband and member re-creation at that point.
var workerLoopHook func()

// leaderLoopHook, when set, runs on the leader goroutine after the token claim
// releases t.mu and before the loop starts. Tests use it to interleave Disband
// and board re-creation at that point.
var leaderLoopHook func()

// TaskHandler performs one assigned task and returns its result text.
type TaskHandler func(ctx context.Context, task Task) (string, error)

// AssignPolicy picks the member for a dispatchable task from the idle members
// (sorted). Returning an empty name skips the task for this cycle.
type AssignPolicy func(task Task, idle []string) string

// TasksFailedError reports tasks that ended in failure when a leader loop
// finishes with every task terminal.
type TasksFailedError struct {
	Failed []Task
}

func (e *TasksFailedError) Error() string {
	parts := make([]string, 0, len(e.Failed))
	for index := range e.Failed {
		task := &e.Failed[index]
		parts = append(parts, fmt.Sprintf("%s (%s): %s", task.ID, task.Title, task.Result))
	}
	return "team: tasks failed: " + strings.Join(parts, "; ")
}

//nolint:gocritic // AssignPolicy intentionally takes a task value; policies must not mutate board state.
func defaultAssignPolicy(_ Task, idle []string) string {
	if len(idle) == 0 {
		return ""
	}
	return idle[0]
}

// RunLeaderLoop dispatches pending tasks to idle members until every board task
// is terminal, then returns nil, or a *TasksFailedError when any task failed.
// A task whose assignee left the team is re-dispatched; with no members and
// non-terminal tasks it returns ErrNoMembers. An empty board waits for tasks.
// Only one leader loop may run per team (ErrLoopRunning). The loop captures the
// board once at start under the team lock; a Disband closes it and the loop
// returns ErrBoardClosed.
// Cancellation returns ctx.Err().
// All dispatches go to the captured board, never to a board recreated after
// Disband. If the board is already closed when an all-terminal snapshot is
// scanned, the terminal result (nil or *TasksFailedError) takes precedence;
// a close racing with the wait may still surface as ErrBoardClosed.
func RunLeaderLoop(ctx context.Context, t *Team, policy AssignPolicy) error {
	if policy == nil {
		policy = defaultAssignPolicy
	}
	token := agentscope.GenerateID()
	t.mu.Lock()
	if t.leaderLoopToken != "" {
		t.mu.Unlock()
		return ErrLoopRunning
	}
	t.leaderLoopToken = token
	board := t.boardLocked()
	t.mu.Unlock()
	if leaderLoopHook != nil {
		leaderLoopHook()
	}
	defer func() {
		t.mu.Lock()
		if t.leaderLoopToken == token {
			t.leaderLoopToken = ""
		}
		t.mu.Unlock()
	}()

	for {
		changed := board.Changes()
		tasks := board.Tasks()

		members := t.Members()
		sort.Strings(members)
		memberSet := make(map[string]bool, len(members))
		busy := make(map[string]bool, len(members))
		for _, name := range members {
			memberSet[name] = true
		}
		for index := range tasks {
			if tasks[index].Status == TaskAssigned {
				busy[tasks[index].Assignee] = true
			}
		}
		idle := make([]string, 0, len(members))
		for _, name := range members {
			if !busy[name] {
				idle = append(idle, name)
			}
		}

		var failed []Task
		nonTerminal := 0
		for index := range tasks {
			switch tasks[index].Status {
			case TaskCompleted:
			case TaskFailed:
				failed = append(failed, tasks[index])
			default:
				nonTerminal++
			}
		}
		if len(tasks) > 0 && nonTerminal == 0 {
			if len(failed) > 0 {
				return &TasksFailedError{Failed: failed}
			}
			return nil
		}
		if nonTerminal > 0 && len(members) == 0 {
			return ErrNoMembers
		}
		select {
		case <-board.Done():
			return ErrBoardClosed
		default:
		}

		for index := range tasks {
			task := &tasks[index]
			dispatchable := task.Status == TaskPending ||
				(task.Status == TaskAssigned && !memberSet[task.Assignee])
			if !dispatchable || len(idle) == 0 {
				continue
			}
			pick := policy(*task, idle)
			if pick == "" || !memberSet[pick] {
				continue
			}
			if _, err := board.Assign(task.ID, pick); err != nil {
				if errors.Is(err, ErrBoardClosed) {
					return err
				}
				continue
			}
			_ = t.Send(t.LeaderName, pick, fmt.Sprintf("task assigned: id=%s title=%s", task.ID, task.Title))
			for index, name := range idle {
				if name == pick {
					idle = append(idle[:index], idle[index+1:]...)
					break
				}
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-board.Done():
			return ErrBoardClosed
		case <-changed:
		case <-t.memberChanges:
		}
	}
}

// RunWorkerLoop runs tasks assigned to one member: it discovers assignments on
// the board (no inbox parsing), calls handler once per assignment generation,
// then reports completion or failure. Assignments are revalidated against the
// board right before dispatch: stale snapshot entries (tasks reassigned or
// completed elsewhere while an earlier handler ran) are no longer dispatched.
// Execution is at-least-once, not exactly-once. A task already dispatched
// before a reassignment can still run to completion under both assignees,
// because handlers run outside the board's writer; the board rejects the
// stale report. A handler result may also be discarded when the member leaves
// or the board closes mid-flight, and the task may run again under a new
// assignment. The handler receives a context canceled when the member is
// removed or the board closes, with cause ErrMemberRemoved or ErrBoardClosed;
// when Disband closes both, either cause may surface (precedence is resolved
// after the handler returns, not in the watcher). Only one worker loop may run
// per member (ErrLoopRunning). The loop exits with ErrMemberRemoved when the
// member is removed (ErrNotMember when removal is observed after a handler
// returns), ErrBoardClosed when the board closes, or ctx.Err() on cancellation.
// A completion error other than membership means the task was reassigned or
// finished elsewhere; it is reconsidered only when the board next changes.
// Reassigning a task to the same member while its handler is in flight lets the
// in-flight result complete the new assignment (task content is immutable).
// Reports go to the captured board, never to a board recreated after Disband.
func RunWorkerLoop(ctx context.Context, t *Team, member string, handler TaskHandler) error {
	if handler == nil {
		return fmt.Errorf("team: task handler is required")
	}
	token := agentscope.GenerateID()
	t.mu.Lock()
	memberObj, exists := t.members[member]
	if !exists {
		t.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrNotMember, member)
	}
	if t.memberLoopTokens == nil {
		t.memberLoopTokens = make(map[string]string)
	}
	if t.memberLoopTokens[member] != "" {
		t.mu.Unlock()
		return ErrLoopRunning
	}
	t.memberLoopTokens[member] = token
	board := t.boardLocked()
	t.mu.Unlock()
	if workerLoopHook != nil {
		workerLoopHook()
	}
	defer func() {
		t.mu.Lock()
		if t.memberLoopTokens[member] == token {
			delete(t.memberLoopTokens, member)
		}
		t.mu.Unlock()
	}()

	memberDone := memberObj.done
	// Cancel the handler context when the member is removed or the board
	// closes, so a running handler stops instead of outliving its membership.
	// When Disband closes both channels either cause may win; the loop checks
	// membership before the cause after the handler returns. The watcher
	// exits with the loop: cancelHandler closes handlerCtx.Done().
	handlerCtx, cancelHandler := context.WithCancelCause(ctx)
	defer cancelHandler(nil)
	go func() {
		select {
		case <-memberDone:
			cancelHandler(ErrMemberRemoved)
		case <-board.Done():
			cancelHandler(ErrBoardClosed)
		case <-handlerCtx.Done():
		}
	}()
	type assignmentKey struct {
		id      string
		version int
	}
	seen := make(map[assignmentKey]bool)

	for {
		changed := board.Changes()
		tasks := board.Tasks()
		for index := range tasks {
			task := tasks[index]
			if task.Status != TaskAssigned || task.Assignee != member {
				continue
			}
			key := assignmentKey{id: task.ID, version: task.Version}
			if seen[key] {
				continue
			}
			// The snapshot was read before earlier handler calls in this scan;
			// a long-running handler lets later entries go stale. Re-read right
			// before dispatch and skip assignments that changed meanwhile. The
			// board publishes each write before replying to its caller, so a
			// reassignment or completion that already returned is visible here.
			current, ok := board.Get(task.ID)
			if !ok || current.Status != TaskAssigned || current.Assignee != member || current.Version != task.Version {
				continue
			}
			seen[key] = true
			result, err := handler(handlerCtx, task)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if memberErr := t.requireMember(member); memberErr != nil {
				return memberErr
			}
			if cause := context.Cause(handlerCtx); cause != nil {
				return cause
			}
			var reportErr error
			if err != nil {
				_, reportErr = board.Fail(task.ID, member, err.Error())
			} else {
				_, reportErr = board.Complete(task.ID, member, result)
			}
			if reportErr != nil {
				if errors.Is(reportErr, ErrBoardClosed) {
					return reportErr
				}
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-memberDone:
			return ErrMemberRemoved
		case <-board.Done():
			return ErrBoardClosed
		case <-changed:
		}
	}
}
