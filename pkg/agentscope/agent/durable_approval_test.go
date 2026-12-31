package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/durability"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/workspace"
)

const approvalSession = "offline-241"

type approvalModel struct{ next []string }

func (m *approvalModel) Chat(context.Context, []*message.Msg, ...model.CallOption) (*model.ChatResponse, error) {
	var b message.ContentBlock = message.TextBlock{Type: "text", Text: "done"}
	if len(m.next) > 0 {
		b = message.ToolCallBlock{Type: "tool_call", ID: m.next[0], Name: "count", Input: "{}", State: message.ToolCallPending}
		m.next = m.next[1:]
	}
	return &model.ChatResponse{IsLast: true, Content: []message.ContentBlock{b}}, nil
}
func (*approvalModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}
func (*approvalModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

func approvalAgent(s agent.InterruptSaver, st *agent.AgentState, deny bool, calls *atomic.Int32, next ...string) *agent.UnifiedAgent {
	policy := permission.NewContext(permission.ModeDefault)
	if deny {
		policy.DenyRules["count"] = []permission.Rule{{ToolName: "count", Behavior: permission.BehaviorDeny, Source: "current host"}}
	}
	counter := tool.NewFunctionTool("count", "local counter", nil, func(context.Context, map[string]any) (any, error) {
		calls.Add(1)
		return "ok", nil
	})
	return agent.NewUnifiedAgent("bot", "test", &approvalModel{next}, agent.WithState(st), agent.WithStateSaver(s),
		agent.WithDurableApprovals(), agent.WithReplyRecovery(), agent.WithToolkit(tool.NewToolkit(counter)), agent.WithPermissionContext(policy))
}

func readApproval(t *testing.T, ch <-chan event.Event, err error) (agent.InterruptID, string, message.ToolResultState) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var id agent.InterruptID
	var reply string
	var result message.ToolResultState
	for e := range ch {
		switch v := e.(type) {
		case event.RequireUserConfirmEvent:
			id = agent.InterruptID(v.Metadata["interrupt_id"].(string))
		case event.ToolResultEndEvent:
			result = v.State
		case event.ReplyEndEvent:
			if v.Error != nil {
				t.Fatal(v.Error)
			}
			reply = v.ReplyID
		}
	}
	if reply == "" {
		t.Fatal("no reply end")
	}
	return id, reply, result
}

func TestDurableApprovalRestart(t *testing.T) {
	for _, test := range []struct {
		name     string
		decision agent.InterruptDecision
		deny     bool
		want     int32
	}{
		{"approve", agent.ApproveOnce, false, 1}, {"refuse", agent.RefuseOnce, false, 0}, {"changed-policy", agent.ApproveOnce, true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			var calls atomic.Int32
			fresh := func(next ...string) *agent.UnifiedAgent {
				s, err := storage.NewInterruptFileSaver(dir)
				if err != nil {
					t.Fatal(err)
				}
				return approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, test.deny && len(next) == 0, &calls, next...)
			}
			ch, err := fresh("a").ReplyStream(ctx, "count")
			id, reply, _ := readApproval(t, ch, err)
			if id == "" || calls.Load() != 0 {
				t.Fatal(id, calls.Load())
			}
			ch, err = fresh().ResumeReplyStream(ctx)
			same, r, _ := readApproval(t, ch, err)
			if same != id || r != reply {
				t.Fatal(same, r)
			}
			if _, err = fresh().ResumeInterrupt(ctx, approvalSession, "wrong", test.decision); !errors.Is(err, agent.ErrInterruptConflict) {
				t.Fatal("wrong ID", err)
			}
			ch, err = fresh().ResumeInterrupt(ctx, approvalSession, id, test.decision)
			next, r, result := readApproval(t, ch, err)
			if next != "" || r != reply || calls.Load() != test.want {
				t.Fatal(next, r, calls.Load())
			}
			if test.want == 0 && result != message.ToolResultDenied {
				t.Fatal(result)
			}
			if _, err = fresh().ResumeInterrupt(ctx, approvalSession, id, test.decision); !errors.Is(err, agent.ErrInterruptConflict) {
				t.Fatal("duplicate", err)
			}
		})
	}
}

func TestDurableTwoAsks(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := storage.NewInterruptFileSaver(dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "one", "two")
	ch, err := a.ReplyStream(ctx, "count twice")
	first, r, _ := readApproval(t, ch, err)
	if err := a.SubmitUserConfirmContext(ctx, &event.UserConfirmResultEvent{}); !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatal(err)
	}
	ch, err = a.ResumeInterrupt(ctx, approvalSession, first, agent.ApproveOnce)
	second, r2, _ := readApproval(t, ch, err)
	if first == second || second == "" || r != r2 || calls.Load() != 1 {
		t.Fatal(first, second, r, r2, calls.Load())
	}
	if _, err := a.ResumeInterrupt(ctx, approvalSession, first, agent.ApproveOnce); !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatal(err)
	}
	limited := localApproval(t, dir, nil, agent.WithReactConfig(agent.ReactConfig{MaxIters: 1}))
	if _, err := limited.ResumeReplyStream(ctx); !errors.Is(err, agent.ErrCheckpointSchema) {
		t.Fatal(err)
	}
	ch, err = a.ResumeInterrupt(ctx, approvalSession, second, agent.RefuseOnce)
	id, r3, result := readApproval(t, ch, err)
	if id != "" || r3 != r || result != message.ToolResultDenied || calls.Load() != 1 {
		t.Fatal(id, r3, result, calls.Load())
	}
}

type syntheticEnd struct{ middleware.BaseMiddleware }

func (*syntheticEnd) OnReply(_ context.Context, _ middleware.ReplyInput, _ middleware.ReplyHandler) <-chan event.Event {
	ch := make(chan event.Event, 1)
	ch <- event.NewReplyEndEvent(approvalSession, "synthetic")
	close(ch)
	return ch
}

func TestDurableRecoveryGuards(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	id := parkApproval(t, dir)
	var calls atomic.Int32
	fn := func(context.Context, map[string]any) (any, error) { calls.Add(1); return "ok", nil }
	for _, opts := range [][]agent.AgentOption{
		{agent.WithStateSaver(storage.NewInMemoryStorage())},
		{agent.WithMiddlewares(&syntheticEnd{})},
		{agent.WithState(&agent.AgentState{SessionID: "other"})},
	} {
		a := localApproval(t, dir, fn, opts...)
		if _, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce); err == nil {
			t.Fatal("invalid resume accepted")
		}
	}
	a := localApproval(t, dir, fn, agent.WithSandboxPolicy(&sandbox.Policy{}))
	ch, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce)
	_, _, result := readApproval(t, ch, err)
	if calls.Load() != 0 || result != message.ToolResultError {
		t.Fatal(calls.Load(), result)
	}
}

func TestDurableForkAndRewindIsolation(t *testing.T) {
	ctx := t.Context()
	s, err := storage.NewInterruptFileSaver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "call-A")
	ch, err := a.ReplyStream(ctx, "count")
	id, reply, _ := readApproval(t, ch, err)
	if id == "" {
		t.Fatal("missing approval")
	}
	if err := a.ForkSession(ctx, "branch"); err == nil {
		t.Fatal("forked durable session")
	}
	branch := approvalAgent(s, &agent.AgentState{SessionID: "branch"}, false, &calls)
	if _, err := branch.ResumeInterrupt(ctx, "branch", id, agent.ApproveOnce); !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatalf("approval on branch: %v", err)
	}

	w, err := workspace.NewLocalWorkspace(workspace.LocalConfig{BasePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := durability.NewRewindCoordinator(s, workspace.NewFileHistory(w))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "code.txt", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "cp", approvalSession, []string{"code.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "code.txt", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.RewindState(ctx, "cp"); err == nil {
		t.Fatal("rewound durable session")
	}
	if got, err := w.ReadFile(ctx, "code.txt"); err != nil || string(got) != "v2" {
		t.Fatalf("file after rejected rewind: %q, %v", got, err)
	}
	ch, err = a.ResumeReplyStream(ctx)
	if same, r, _ := readApproval(t, ch, err); same != id || r != reply || calls.Load() != 0 {
		t.Fatal("original approval changed", same, r, calls.Load())
	}
}

func TestDurableDeadlineOnRestart(t *testing.T) {
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		t.Run(offset.String(), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s, err := storage.NewInterruptFileSaver(dir)
				if err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "one")
				agent.WithApprovalTimeout(time.Hour)(a)
				ch, err := a.ReplyStream(ctx, "count")
				id, _, _ := readApproval(t, ch, err)
				time.Sleep(time.Hour + offset)
				b := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls)
				if offset > 0 {
					ch, err = b.ResumeReplyStream(ctx)
				} else {
					ch, err = b.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce)
				}
				next, _, result := readApproval(t, ch, err)
				want, n := message.ToolResultDenied, int32(0)
				if offset < 0 {
					want, n = message.ToolResultSuccess, 1
				}
				if id == "" || next != "" || result != want || calls.Load() != n {
					t.Fatal(id, next, result, calls.Load())
				}
				if _, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce); !errors.Is(err, agent.ErrInterruptConflict) {
					t.Fatal("reused approval", err)
				}
			})
		})
	}
}

func TestDurableReplacement(t *testing.T) {
	for _, mode := range []string{"replacement", "delete"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx := t.Context()
			s, err := storage.NewInterruptFileSaver(dir)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "one")
			ch, err := a.ReplyStream(ctx, "test")
			id, _, _ := readApproval(t, ch, err)
			other := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls)
			switch mode {
			case "replacement":
				ch, err = other.ReplyStream(ctx, "replace")
				readApproval(t, ch, err)
			case "delete":
				if err := s.WithSessionLock(ctx, approvalSession, func(l agent.LockedSession) error {
					v, _, e := l.Load()
					if e != nil {
						return e
					}
					_, e = l.Delete(v)
					return e
				}); err != nil {
					t.Fatal(err)
				}
				if parkApproval(t, dir) == id {
					t.Fatal("reused ID")
				}
			}
			if _, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce); !errors.Is(err, agent.ErrInterruptConflict) || calls.Load() != 0 {
				t.Fatal(err, calls.Load())
			}
		})
	}
}

type failResultSaver struct{ agent.InterruptSaver }
type failResultLock struct {
	agent.LockedSession
	started bool
}

func (s failResultSaver) WithSessionLock(ctx context.Context, id string, fn func(agent.LockedSession) error) error {
	return s.InterruptSaver.WithSessionLock(ctx, id, func(l agent.LockedSession) error { return fn(&failResultLock{LockedSession: l}) })
}
func (l *failResultLock) Save(v agent.StateVersion, b []byte) (agent.StateVersion, error) {
	if l.started {
		return agent.StateVersion{}, errors.New("injected result save failure")
	}
	l.started = bytes.Contains(b, []byte(`"Phase":"started"`))
	return l.LockedSession.Save(v, b)
}

func TestDurableResultFailure(t *testing.T) {
	dir := t.TempDir()
	id := parkApproval(t, dir)
	s, err := storage.NewInterruptFileSaver(dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(failResultSaver{s}, &agent.AgentState{SessionID: approvalSession}, false, &calls)
	stream, err := a.ResumeInterrupt(t.Context(), approvalSession, id, agent.ApproveOnce)
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	for e := range stream {
		if end, ok := e.(event.ReplyEndEvent); ok && end.Error != nil {
			failed = true
		}
	}
	if !failed || calls.Load() != 1 {
		t.Fatal(failed, calls.Load())
	}
	b := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls)
	stream, err = b.ResumeReplyStream(t.Context())
	next, _, result := readApproval(t, stream, err)
	if next != "" || result != message.ToolResultInterrupted || calls.Load() != 1 {
		t.Fatal(next, result, calls.Load())
	}
}

func TestDurableInvalidSnapshot(t *testing.T) {
	dir := t.TempDir()
	id := parkApproval(t, dir)
	s, err := storage.NewInterruptFileSaver(dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls)
	ctx := t.Context()
	var raw []byte
	err = s.WithSessionLock(ctx, approvalSession, func(l agent.LockedSession) error {
		_, b, e := l.Load()
		raw = b
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"garbage", "Schema", "Checkpoint", "session_id", "context", "Lifetime", "Input", "BlockIndex", "Phase"} {
		t.Run(field, func(t *testing.T) {
			var rec map[string]any
			if e := json.Unmarshal(raw, &rec); e != nil {
				t.Fatal(e)
			}
			switch field {
			case "Schema":
				rec[field] = 99
			case "Checkpoint":
				rec[field] = "invalid"
			case "session_id":
				rec["Checkpoint"].(map[string]any)[field] = "wrong"
			case "context":
				rec["Checkpoint"].(map[string]any)[field] = []any{nil}
			case "BlockIndex":
				rec["Interrupt"].(map[string]any)[field] = -1
			default:
				rec["Interrupt"].(map[string]any)[field] = "invalid"
			}
			data, e := json.Marshal(rec)
			if e != nil {
				t.Fatal(e)
			}
			if field == "garbage" {
				data = []byte("!")
			}
			e = s.WithSessionLock(ctx, approvalSession, func(l agent.LockedSession) error {
				v, _, loadErr := l.Load()
				if loadErr != nil {
					return loadErr
				}
				_, saveErr := l.Save(v, data)
				return saveErr
			})
			if e != nil {
				t.Fatal(e)
			}
			if _, e := a.ResumeReplyStream(ctx); e == nil {
				t.Fatal("invalid checkpoint accepted")
			}
			if _, e := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce); e == nil || calls.Load() != 0 {
				t.Fatal("invalid approval", e, calls.Load())
			}
		})
	}
}

func TestDurableUnsupportedPaths(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	a := localApproval(t, dir, nil)
	if _, err := a.Reply(ctx, "no stream"); err == nil {
		t.Fatal("sync reply")
	}
	if err := a.Observe(ctx, nil); err == nil {
		t.Fatal("observe")
	}
	if _, err := a.NewConversation(ctx); err == nil {
		t.Fatal("conversation")
	}
	if err := a.SaveCheckpoint(ctx); err == nil {
		t.Fatal("manual write")
	}
	if _, err := a.ResumeReplyStream(ctx); !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatal(err)
	}
	if _, err := a.ResumeInterrupt(ctx, approvalSession, "x", "grant"); !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatal(err)
	}
	a = localApproval(t, dir, nil, agent.WithState(&agent.AgentState{SessionID: approvalSession, Context: []*message.Msg{message.UserMsg("test", "seed")}}))
	if _, err := a.ReplyStream(ctx, "test"); err == nil {
		t.Fatal("import")
	}
	a = localApproval(t, dir, nil, agent.WithState(nil))
	if _, err := a.ReplyStream(ctx, "test"); err == nil {
		t.Fatal("absent state")
	}
}

type invalidCounter struct{ tool.BaseTool }

func (*invalidCounter) ValidateInput(map[string]any) error { return errors.New("policy changed") }
func TestDurableToolRecheck(t *testing.T) {
	for _, tk := range []*tool.Toolkit{tool.NewToolkit(), tool.NewToolkit(&invalidCounter{tool.BaseTool{ToolName: "count"}}), tool.NewToolkit(&tool.BaseTool{ToolName: "count", ToolSchema: json.RawMessage(`{"type":"object","required":["absent"]}`)})} {
		dir := t.TempDir()
		id := parkApproval(t, dir)
		a := localApproval(t, dir, nil, agent.WithToolkit(tk))
		stream, err := a.ResumeInterrupt(t.Context(), approvalSession, id, agent.ApproveOnce)
		_, _, state := readApproval(t, stream, err)
		if state != message.ToolResultError {
			t.Fatal(state)
		}
	}
}

type denyFreshApproval struct{ middleware.BaseMiddleware }

func (*denyFreshApproval) OnCheckPermission(context.Context, *middleware.CheckPermissionInput, middleware.CheckPermissionHandler) (*permission.Decision, error) {
	return &permission.Decision{Behavior: permission.BehaviorDeny, Message: "host veto"}, nil
}

func TestDurableFreshPermissionHook(t *testing.T) {
	s, err := storage.NewInterruptFileSaver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "a")
	agent.WithPermissionContext(permission.NewContext(permission.ModeBypass))(a)
	agent.WithMiddlewares(&denyFreshApproval{})(a)
	ch, err := a.ReplyStream(t.Context(), "try")
	id, _, state := readApproval(t, ch, err)
	if id != "" || calls.Load() != 0 || state != message.ToolResultDenied {
		t.Fatal("missed host veto", id, calls.Load(), state)
	}
}
