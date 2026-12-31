package agent_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func localApproval(t *testing.T, dir string, fn func(context.Context, map[string]any) (any, error), opts ...agent.AgentOption) *agent.UnifiedAgent {
	t.Helper()
	s, err := storage.NewInterruptFileSaver(dir)
	if err != nil {
		t.Fatal(err)
	}
	options := []agent.AgentOption{agent.WithDurableApprovals(), agent.WithReplyRecovery(), agent.WithStateSaver(s),
		agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)), agent.WithState(&agent.AgentState{SessionID: approvalSession}),
		agent.WithToolkit(tool.NewToolkit(tool.NewFunctionTool("count", "local counter", nil, fn)))}
	return agent.NewUnifiedAgent("bot", "test", &approvalModel{}, append(options, opts...)...)
}

func parkApproval(t *testing.T, dir string) agent.InterruptID {
	t.Helper()
	s, err := storage.NewInterruptFileSaver(dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, false, &calls, "call-A")
	ch, err := a.ReplyStream(t.Context(), "count")
	id, _, _ := readApproval(t, ch, err)
	if id == "" || calls.Load() != 0 {
		t.Fatal("did not park")
	}
	return id
}

type crashBeforeStart struct{ agent.InterruptSaver }
type crashLock struct{ agent.LockedSession }

func (s crashBeforeStart) WithSessionLock(ctx context.Context, id string, fn func(agent.LockedSession) error) error {
	return s.InterruptSaver.WithSessionLock(ctx, id, func(l agent.LockedSession) error { return fn(crashLock{l}) })
}

func (l crashLock) Save(v agent.StateVersion, data []byte) (agent.StateVersion, error) {
	if bytes.Contains(data, []byte(`"Phase":"started"`)) {
		os.Exit(42)
	}
	return l.LockedSession.Save(v, data)
}

// Exit without unwinding the stack on either side of the started write.
// The parent observes the side effect through a separate file.
func TestDurableProcess(t *testing.T) {
	if dir := os.Getenv("ASGO_APPROVAL_DIR"); dir != "" {
		var opts []agent.AgentOption
		if os.Getenv("ASGO_CRASH") == "before" {
			s, err := storage.NewInterruptFileSaver(dir)
			if err != nil {
				t.Fatal(err)
			}
			opts = append(opts, agent.WithStateSaver(crashBeforeStart{s}))
		}
		a := localApproval(t, dir, func(context.Context, map[string]any) (any, error) {
			f, e := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if e != nil {
				return nil, e
			}
			_, e = f.WriteString("x")
			_ = f.Close()
			if os.Getenv("ASGO_CRASH") == "yes" {
				os.Exit(42)
			}
			if os.Getenv("ASGO_HOLD") == "yes" {
				waitApprovalFile(t, filepath.Join(dir, "release"))
			}
			return "ok", e
		}, opts...)
		decision := agent.InterruptDecision(os.Getenv("ASGO_DECISION"))
		ch, err := a.ResumeInterrupt(t.Context(), approvalSession, agent.InterruptID(os.Getenv("ASGO_ID")), decision)
		if errors.Is(err, agent.ErrInterruptConflict) {
			os.Exit(43)
		}
		readApproval(t, ch, err)
		return
	}
	for _, mode := range []string{"race", "crash", "refuse-while-running", "approved", "approved-then-denied"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			dir := t.TempDir()
			id := parkApproval(t, dir)
			child := func(decision agent.InterruptDecision) *exec.Cmd {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDurableProcess$")
				cmd.Env = append(os.Environ(), "ASGO_APPROVAL_DIR="+dir, "ASGO_ID="+string(id), "ASGO_DECISION="+string(decision))
				if mode == "refuse-while-running" && decision == agent.ApproveOnce {
					cmd.Env = append(cmd.Env, "ASGO_HOLD=yes")
				}
				if mode == "crash" {
					cmd.Env = append(cmd.Env, "ASGO_CRASH=yes")
				} else if mode == "approved" || mode == "approved-then-denied" {
					cmd.Env = append(cmd.Env, "ASGO_CRASH=before")
				}
				cmd.Stderr = os.Stderr
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				return cmd
			}
			first := child(agent.ApproveOnce)
			if mode == "refuse-while-running" {
				waitApprovalFile(t, filepath.Join(dir, "calls"))
				second := child(agent.RefuseOnce)
				_ = second.Wait()
				if err := os.WriteFile(filepath.Join(dir, "release"), []byte("ok"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := first.Wait(); err != nil || second.ProcessState.ExitCode() != 43 {
					t.Fatal(err, second.ProcessState)
				}
			} else if mode == "race" {
				second := child(agent.ApproveOnce)
				_ = first.Wait()
				_ = second.Wait()
				x, y := first.ProcessState.ExitCode(), second.ProcessState.ExitCode()
				if !(x == 0 && y == 43 || x == 43 && y == 0) {
					t.Fatal(x, y)
				}
			} else {
				_ = first.Wait()
				if first.ProcessState.ExitCode() != 42 {
					t.Fatal(first.ProcessState)
				}
				s, err := storage.NewInterruptFileSaver(dir)
				if err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				deny := mode == "approved-then-denied"
				a := approvalAgent(s, &agent.AgentState{SessionID: approvalSession}, deny, &calls)
				if mode != "crash" {
					if _, err := os.Stat(filepath.Join(dir, "calls")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected effect before started: %v", err)
					}
					if _, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce); !errors.Is(err, agent.ErrInterruptConflict) {
						t.Fatalf("approved ID accepted twice: %v", err)
					}
				}
				ch, err := a.ResumeReplyStream(ctx)
				next, _, result := readApproval(t, ch, err)
				want, n := message.ToolResultInterrupted, int32(0)
				if deny {
					want = message.ToolResultDenied
				} else if mode == "approved" {
					want, n = message.ToolResultSuccess, 1
				}
				if result != want || next != "" || calls.Load() != n {
					t.Fatal(next, result, calls.Load())
				}
				if mode != "crash" {
					return
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || string(data) != "x" {
				t.Fatal(string(data), err)
			}
		})
	}
}

func waitApprovalFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", path)
}

type approvalWorkspace struct {
	middleware.BaseMiddleware
	root, extra string
}

func (m *approvalWorkspace) OnActing(ctx context.Context, in *middleware.ActingInput, next middleware.ActingHandler) (*tool.ToolResponse, error) {
	ctx = tool.WithWorkspaceRoot(ctx, m.root)
	return next(tool.WithWorkspaceGrants(ctx, []string{m.extra}), in)
}

func TestDurableActingWorkspace(t *testing.T) {
	dir := t.TempDir()
	id := parkApproval(t, dir)
	m := &approvalWorkspace{root: t.TempDir(), extra: t.TempDir()}
	path := filepath.Join(m.extra, "outside.txt")
	if err := os.WriteFile(path, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	var blocked atomic.Bool
	a := localApproval(t, dir, func(ctx context.Context, _ map[string]any) (any, error) {
		resp, err := tool.ReadTool().Execute(ctx, map[string]any{"file_path": path})
		if err == nil && resp != nil {
			_, denied := resp.Metadata[tool.WorkspaceEscapeMetaKey]
			blocked.Store(denied)
		}
		return "checked", err
	}, agent.WithMiddlewares(m))
	ch, err := a.ResumeInterrupt(t.Context(), approvalSession, id, agent.ApproveOnce)
	_, _, result := readApproval(t, ch, err)
	if result != message.ToolResultSuccess || !blocked.Load() {
		t.Fatal("expected middleware root with current host grants only", result)
	}
}

func TestDurableCancellationHoldsLock(t *testing.T) {
	dir := t.TempDir()
	id := parkApproval(t, dir)
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := localApproval(t, dir, func(context.Context, map[string]any) (any, error) {
		close(entered)
		<-release
		return "ok", nil
	})
	ch, err := a.ResumeInterrupt(ctx, approvalSession, id, agent.ApproveOnce)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		close(release)
		t.Fatal(ctx.Err())
	}
	cancel()
	other := localApproval(t, dir, func(context.Context, map[string]any) (any, error) { return nil, errors.New("unexpected execution") })
	_, err = other.ResumeReplyStream(t.Context())
	close(release)
	for range ch {
	}
	if !errors.Is(err, agent.ErrInterruptConflict) {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resumed, e := other.ResumeReplyStream(t.Context())
		if !errors.Is(e, agent.ErrInterruptConflict) || time.Now().After(deadline) {
			next, _, state := readApproval(t, resumed, e)
			if next != "" || state != "" {
				t.Fatal("replayed", next, state)
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
}
