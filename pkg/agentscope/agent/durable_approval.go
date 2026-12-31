package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// InterruptID identifies one approval prompt, including across restarts.
type InterruptID string

// InterruptDecision is a single-use decision. It cannot grant a reusable rule.
type InterruptDecision string

const (
	ApproveOnce InterruptDecision = "approve"
	RefuseOnce  InterruptDecision = "refuse"
)

// WithDurableApprovals parks local tool requests on disk instead of
// blocking the worker. Requires WithReplyRecovery, an InterruptSaver,
// and the host's current WithPermissionContext.
func WithDurableApprovals() AgentOption {
	return func(a *UnifiedAgent) { a.durableApprovals = true }
}

// WithApprovalTimeout sets an optional time limit for new durable prompts.
// Zero disables expiry. Changing it cannot extend an existing deadline.
func WithApprovalTimeout(d time.Duration) AgentOption {
	return func(a *UnifiedAgent) { a.approvalTimeout = d }
}

func (a *UnifiedAgent) validateDurableConfig() error {
	_, durable := a.stateSaver.(InterruptSaver)
	if !a.durableApprovals && !durable && a.approvalTimeout == 0 {
		return nil
	}
	_, history := a.stateSaver.(CheckpointHistorySaver)
	if !a.durableApprovals || !durable || !a.replyRecovery || history || a.approvalTimeout < 0 ||
		a.engine == nil || a.engine.Context == nil || a.toolkit == nil || a.toolConcurrencyLimit > 0 {
		return errors.New("agent: durable approvals require reply recovery, a dedicated InterruptSaver, current permission context and sequential local tools")
	}
	return nil
}

type interruptAnswer struct {
	session  string
	id       InterruptID
	decision InterruptDecision
	ready    chan error
	once     sync.Once
}

func (r *interruptAnswer) signal(err error) {
	if r != nil {
		r.once.Do(func() { r.ready <- err })
	}
}

// ResumeInterrupt commits a decision for the configured session before
// returning the reply stream. The host must first authorize session access.
// If the context ends during dispatch, reload before attempting recovery.
func (a *UnifiedAgent) ResumeInterrupt(ctx context.Context, sessionID string, id InterruptID, decision InterruptDecision) (<-chan event.Event, error) {
	if !a.durableApprovals || id == "" || sessionID == "" || (decision != ApproveOnce && decision != RefuseOnce) {
		return nil, ErrInterruptConflict
	}
	answer := &interruptAnswer{session: sessionID, id: id, decision: decision, ready: make(chan error, 1)}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := a.startReply(ctx, "", nil, true, false, answer)
	if err != nil {
		cancel()
		return nil, err
	}
	// Drain any early middleware events while waiting for the synchronous
	// commit, so a full output channel cannot block approval.
	var prefix []event.Event
	early := stream
	for {
		select {
		case err = <-answer.ready:
			if err != nil {
				cancel()
				return nil, err
			}
			out := make(chan event.Event, 32)
			go func() {
				defer cancel()
				defer close(out)
				for _, e := range prefix {
					emit(ctx, out, e)
				}
				for e := range stream {
					emit(ctx, out, e)
				}
			}()
			return out, nil
		case e, ok := <-early:
			if !ok {
				early = nil
				continue
			}
			prefix = append(prefix, e)
		case <-ctx.Done():
			cancel()
			return nil, ctx.Err()
		}
	}
}

type durableRecord struct {
	Schema     int
	Checkpoint json.RawMessage
	Interrupt  *durableInterrupt
}

type durableInterrupt struct {
	ID                       InterruptID
	Phase                    string
	Lifetime, ReplyID        string
	MessageIndex, BlockIndex int
	CallID, Name, Input      string
	Deadline                 time.Time
}

type durableRun struct {
	saver    InterruptSaver
	version  StateVersion
	pending  *durableInterrupt
	answer   *interruptAnswer
	parked   atomic.Bool
	terminal atomic.Bool
}

func (a *UnifiedAgent) loadDurable(ctx context.Context, st *AgentState, resume bool, answer *interruptAnswer) (*durableRun, error) {
	session := st.SessionID
	if session == "" || (answer != nil && answer.session != session) {
		return nil, ErrInterruptConflict
	}
	d := &durableRun{saver: a.stateSaver.(InterruptSaver), answer: answer}
	err := d.saver.WithSessionLock(ctx, session, func(l LockedSession) error {
		v, data, err := l.Load()
		if err != nil {
			return err
		}
		d.version = v
		if data == nil {
			if resume {
				return ErrInterruptConflict
			}
			if len(st.Context) > 0 && st.ReplyRecovery == nil {
				return errors.New("agent: durable sessions cannot import conversation state")
			}
			// Never seed a new lifetime with a caller's stale recovery snapshot.
			*st = AgentState{SessionID: session}
			return nil
		}
		var rec durableRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return err
		}
		if rec.Schema != 1 || v.Lifetime == "" || v.Generation == 0 {
			return ErrCheckpointSchema
		}
		var saved AgentState
		if err := json.Unmarshal(rec.Checkpoint, &saved); err != nil {
			return err
		}
		if saved.SessionID != session || saved.HistoryFork != nil || saved.ReplyRecovery == nil {
			return ErrCheckpointSchema
		}
		for _, m := range saved.Context {
			if m == nil {
				return ErrCheckpointSchema
			}
		}
		p := rec.Interrupt
		if answer != nil && (p == nil || p.Phase != "open" || answer.id != p.ID) {
			return ErrInterruptConflict
		}
		if resume && p != nil && saved.ReplyRecovery.NextIteration >= a.reactCfg.MaxIters {
			return ErrCheckpointSchema
		}
		if p != nil && !p.matches(&saved, v, a.name) {
			return ErrInterruptConflict
		}
		if resume {
			d.pending = p
		}
		saved.PermissionCtx = nil
		*st = saved
		return nil
	})
	return d, err
}

func (p *durableInterrupt) matches(st *AgentState, v StateVersion, name string) bool {
	if p.Lifetime != v.Lifetime || p.ReplyID != st.ReplyID || p.MessageIndex < 0 || p.MessageIndex != len(st.Context)-1 ||
		uuid.Validate(string(p.ID)) != nil || (p.Phase != "open" && p.Phase != "approved" && p.Phase != "started") {
		return false
	}
	m := st.Context[p.MessageIndex]
	if m.Name != name || m.Role != message.RoleAssistant || m.ID != p.ReplyID || p.BlockIndex < 0 || p.BlockIndex >= len(m.Content) {
		return false
	}
	tc, ok := m.Content[p.BlockIndex].(message.ToolCallBlock)
	if !ok || tc.ID == "" || tc.ID != p.CallID || tc.Name != p.Name || tc.Input != p.Input || (tc.State != message.ToolCallAsking && tc.State != message.ToolCallPending) {
		return false
	}
	for i, b := range m.Content {
		switch x := b.(type) {
		case message.ToolResultBlock:
			if x.ID == p.CallID {
				return false
			}
		case message.ToolCallBlock:
			if i != p.BlockIndex && x.ID == p.CallID {
				return false
			}
		}
	}
	return true
}

func (d *durableRun) commit(l LockedSession, raw []byte) error {
	data, err := json.Marshal(durableRecord{Schema: 1, Checkpoint: raw, Interrupt: d.pending})
	if err != nil {
		return fmt.Errorf("agent: encode durable checkpoint: %w", err)
	}
	next, err := l.Save(d.version, data)
	if err == nil {
		d.version = next
	}
	return err
}

// The file lock is already held. Never acquire it recursively through SaveCheckpoint.
func (a *UnifiedAgent) persistLocked(ctx context.Context, l LockedSession, run *replyRecoveryRun) error {
	a.mu.Lock()
	raw, err := a.marshalCheckpointLocked(ctx, run, false)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return run.durable.commit(l, raw)
}
