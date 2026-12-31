package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/protocol"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// durableStep accepts one synchronous local call per model step. Reject an
// unsupported batch before any member can produce side effects.
func (a *UnifiedAgent) durableStep(ctx context.Context, ch chan<- event.Event, reply string, calls []message.ToolCallBlock, hooks *loop.HookRunner, iter int) bool {
	run := recoveryRun(ctx)
	d := run.durable
	if len(calls) == 0 {
		return false
	}
	if len(calls) != 1 || calls[0].ID == "" {
		err := errors.New("agent: durable approvals require one local call with a nonempty ID per step")
		run.fail(err)
		d.answer.signal(err)
		return true
	}
	tc := calls[0]
	hooks.BeforeToolExec(protocol.StateAct, iter, tc.Name)
	defer hooks.AfterToolExec(protocol.StateAct, iter, tc.Name, nil)
	a.recordToolCalls(1)
	var outcome toolOutcome
	a.mu.Lock()
	session := a.state.SessionID
	a.mu.Unlock()
	err := d.saver.WithSessionLock(ctx, session, func(l LockedSession) error {
		v, _, err := l.Load()
		if err != nil {
			return err
		}
		if v != d.version {
			return ErrInterruptConflict
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		outcome, err = a.dispatchLocked(ctx, l, run, &tc)
		if err != nil || d.parked.Load() {
			return err
		}
		result := message.ToolResultBlock{Type: "tool_result", ID: tc.ID, Name: tc.Name, State: outcome.state,
			Output: toolResultOutput(outcome.text, outcome.extra), Metadata: outcome.metadata}
		a.saveToContext([]message.ContentBlock{result}, nil)
		a.updateToolCallState(tc.ID, message.ToolCallFinished)
		d.pending = nil
		run.setIteration(iter + 1)
		return a.persistLocked(ctx, l, run)
	})
	if err != nil {
		run.fail(err)
		d.answer.signal(err)
		return true
	}
	d.answer.signal(nil)
	d.answer = nil
	if d.parked.Load() {
		ask := event.NewRequireUserConfirmEvent(reply, []message.ToolCallBlock{tc})
		ask.Metadata = map[string]any{"interrupt_id": string(d.pending.ID)}
		if !d.pending.Deadline.IsZero() {
			ask.Metadata["deadline"] = d.pending.Deadline.UTC().Format(time.RFC3339Nano)
		}
		emit(ctx, ch, ask)
		return true
	}
	start := event.NewToolCallStartEvent(reply, tc.ID, tc.Name)
	start.ToolCallInput = tc.Input
	emit(ctx, ch, start)
	emit(ctx, ch, event.NewToolCallEndEvent(reply, tc.ID))
	a.emitToolResultWithExtra(ctx, ch, reply, &tc, outcome.state, outcome.text, outcome.extra, outcome.metadata)
	emitPlanUpdateIfPresent(ctx, ch, reply, outcome.state, outcome.metadata)
	return ctx.Err() != nil
}

func (a *UnifiedAgent) bindDurable(tc *message.ToolCallBlock, d *durableRun) (*durableInterrupt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.state
	if d.pending != nil {
		p := d.pending
		if p.CallID != tc.ID || p.Name != tc.Name || p.Input != tc.Input || !p.matches(st, d.version, a.name) {
			return nil, ErrInterruptConflict
		}
		return p, nil
	}
	n := len(st.Context) - 1
	if n >= 0 {
		for i, b := range st.Context[n].Content {
			if call, ok := b.(message.ToolCallBlock); ok && call.ID == tc.ID {
				p := &durableInterrupt{ID: InterruptID(uuid.NewString()), Phase: "open", Lifetime: d.version.Lifetime, ReplyID: st.ReplyID,
					MessageIndex: n, BlockIndex: i, CallID: tc.ID, Name: tc.Name, Input: tc.Input}
				if p.matches(st, d.version, a.name) {
					return p, nil
				}
			}
		}
	}
	return nil, ErrInterruptConflict
}

func (a *UnifiedAgent) dispatchLocked(ctx context.Context, l LockedSession, run *replyRecoveryRun, tc *message.ToolCallBlock) (toolOutcome, error) {
	d := run.durable
	p, err := a.bindDurable(tc, d)
	if err != nil {
		return toolOutcome{}, err
	}
	if d.pending != nil {
		switch p.Phase {
		case "started":
			// A successful lock acquisition rules out a live dispatch owner.
			return toolOutcome{state: message.ToolResultInterrupted, text: "Tool outcome unknown after interrupted dispatch. Check side effects before retrying."}, nil
		case "open":
			if (!p.Deadline.IsZero() && !time.Now().Before(p.Deadline)) || (d.answer != nil && d.answer.decision == RefuseOnce) {
				return toolOutcome{state: message.ToolResultDenied, text: "Approval refused or expired"}, nil
			}
			if d.answer == nil {
				d.parked.Store(true)
				return toolOutcome{}, nil
			}
			p.Phase = "approved"
			if err := a.persistLocked(ctx, l, run); err != nil {
				return toolOutcome{}, err
			}
			d.answer.signal(nil)
		}
	}
	t, decision, err := a.durablePermission(ctx, tc, !run.resume)
	if err != nil {
		return toolOutcome{state: message.ToolResultError, text: err.Error()}, nil
	}
	switch decision.Behavior {
	case permission.BehaviorDeny:
		return toolOutcome{state: message.ToolResultDenied, text: decision.Message}, nil
	case permission.BehaviorAsk, permission.BehaviorPassthrough:
		if p.Phase != "approved" {
			if a.approvalTimeout > 0 {
				p.Deadline = time.Now().Add(a.approvalTimeout)
			}
			d.pending = p
			a.updateToolCallState(tc.ID, message.ToolCallAsking)
			if err := a.persistLocked(ctx, l, run); err != nil {
				return toolOutcome{}, err
			}
			d.parked.Store(true)
			return toolOutcome{}, nil
		}
	case permission.BehaviorAllow:
	default:
		return toolOutcome{state: message.ToolResultDenied, text: "Invalid permission decision"}, nil
	}
	if err := ctx.Err(); err != nil {
		return toolOutcome{}, err
	}
	p.Phase = "started"
	d.pending = p
	if err := a.persistLocked(ctx, l, run); err != nil {
		return toolOutcome{}, err
	}
	grants := a.engine.GrantedDirectories()
	withPolicy := func(c context.Context) context.Context {
		c = tool.WithWorkspaceGrants(tool.WithoutWorkspaceGrants(c), grants)
		if a.sandboxPolicy != nil {
			c = sandbox.WithPolicy(c, a.sandboxPolicy)
		}
		return c
	}
	ctx = withPolicy(ctx)
	// Pin the resolved tool across permission checking and execution. Use
	// the ordinary result conversion without channel sends or escape prompts.
	tk := tool.NewToolkit(t)
	// A middleware cannot use next to rewrite, duplicate or defer a
	// previously approved invocation beyond the lock's lifetime.
	var mu sync.Mutex
	active := true
	defer func() { mu.Lock(); active = false; mu.Unlock() }()
	core := func(c context.Context, in *middleware.ActingInput) (*tool.ToolResponse, error) {
		if !mu.TryLock() {
			return nil, ErrInterruptConflict
		}
		defer mu.Unlock()
		if !active || c == nil || recoveryRun(c) != run || in == nil ||
			in.ToolCall.ID != tc.ID || in.ToolCall.Input != tc.Input || in.ToolCall.Name != tc.Name {
			return nil, ErrInterruptConflict
		}
		active = false
		if err := c.Err(); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Preserve middleware deadlines and workspace restrictions while
		// accepting directory grants only from the current host.
		return tk.CallToolFromBlock(withPolicy(c), tc)
	}
	handler := middleware.BuildActingChain(a.middlewares, core)
	return a.executeSyncTool(ctx, nil, run.id, tc, handler, nil), nil
}

func (a *UnifiedAgent) durablePermission(ctx context.Context, tc *message.ToolCallBlock, fresh bool) (tool.Tool, permission.Decision, error) {
	t := a.toolkit.Get(tc.Name)
	var empty permission.Decision
	if t == nil || t.IsExternalTool() {
		return nil, empty, fmt.Errorf("unsupported local tool %q", tc.Name)
	}
	if _, streaming := t.(tool.StreamingTool); streaming {
		return nil, empty, errors.New("streaming tools cannot use durable approval")
	}
	input, err := tc.ParseInput()
	if err != nil {
		return nil, empty, err
	}
	if input == nil {
		return nil, empty, errors.New("agent: tool arguments must be an object")
	}
	if err := tool.ValidateInput(t.InputSchema(), input); err != nil {
		return nil, empty, err
	}
	if validator, ok := t.(tool.InputValidator); ok {
		if err := validator.ValidateInput(input); err != nil {
			return nil, empty, err
		}
	}
	if a.sandboxPolicy != nil {
		if denial := tool.CheckSandboxPolicy(a.sandboxPolicy, t, input); denial != "" {
			return nil, empty, errors.New(denial)
		}
	}
	// As on the ordinary sequential path, host hooks run only on fresh
	// interactive calls. A restored call always goes through the engine.
	decision, err := a.checkToolPermission(ctx, t, tc, input, fresh)
	return t, decision, err
}
