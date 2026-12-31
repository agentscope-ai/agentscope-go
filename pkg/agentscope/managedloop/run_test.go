package managedloop

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

func TestRun_TheSameKeyIsTheSameRun(t *testing.T) {
	m := newModel(say("hi"), say("again"))
	a := newAgent(m)
	outcomes := 0
	a.Outcome = func(r *Response) string {
		outcomes++
		if r.End != types.ReplyCompleted {
			return "failed"
		}
		return "passed: " + r.Text
	}
	store := NewMemoryStore()
	s := newServer(t, store, a)
	first := mustRun(t, s, "s", "k1", ask("hello"))
	wantEnd(t, first, types.ReplyCompleted, "hi")
	if first.Outcome != "passed: hi" {
		t.Errorf("outcome %q", first.Outcome)
	}

	// Neither another input nor another server changes an ended run.
	s = newServer(t, store, a)
	if again := mustRun(t, s, "s", "k1", ask("something else")); !reflect.DeepEqual(again, first) {
		t.Errorf("got %+v, want %+v", again, first)
	}
	if outcomes != 1 {
		t.Errorf("the outcome was decided %d times", outcomes)
	}
	wantEnd(t, mustRun(t, s, "s", "k2", ask("more")), types.ReplyCompleted, "again")
	wantLines(t, m.prompts(), "user:hello", "user:hello | assistant:hi | user:more")
}

func TestRun_AMessageIsAddedOnce(t *testing.T) {
	g := newGate()
	m := newModel(say("one").at(g), say("two"), say("three"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	old, withdrawn := message.UserMsg("user", "old"), message.UserMsg("user", "withdrawn")
	k1 := goRun(t, s, "s", "k1", askMain(old))
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", askMain(withdrawn))
	waiting(t, s, "s", "k2")
	mustStop(t, s, "s", "k2")
	close(g.open)
	k1.wait(t)
	k2.wait(t)
	mustRun(t, s, "s", "k3", askMain(old, message.UserMsg("user", "new")))
	// The input of k2 never got into the conversation, so it still can.
	mustRun(t, s, "s", "k4", askMain(withdrawn))
	wantLines(t, m.prompts(), "user:old",
		"user:old | assistant:one | user:new",
		"user:old | assistant:one | user:new | assistant:two | user:withdrawn")
}

func TestRun_CallsOfTheCaller(t *testing.T) {
	look := echo("look")
	m := newModel(use("a device 1", "b device 2", "c look 3", "d device 4"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(look), allow("look")
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")

	ids := func(res *Response) (out []string) {
		for i := range res.Calls {
			out = append(out, res.Calls[i].ID)
		}
		return out
	}
	res := mustRun(t, s, "s", "k1", req)
	// a and b come together; c is the server's and has to run before d.
	if got := ids(res); !reflect.DeepEqual(got, []string{"a", "b"}) || res.End != "" {
		t.Fatalf("calls %v, end %q", got, res.End)
	}
	// Results of calls that are not open are ignored, and so is a second one.
	res = mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{
		result("b", "two"), result("b", "again"), result("c", "not yours"), result("x", "unknown"), result("d", "too early"),
	}})
	if got := ids(res); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("calls %v", got)
	}
	if len(look.ran()) != 0 {
		t.Error("c ran before a had its result")
	}
	res = mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("a", "one"), result("b", "late")}})
	wantEnd(t, res, types.ReplyCompleted, "done")
	wantLines(t, m.prompts(), "user:go",
		"user:go | call:a | call:b | call:c | call:d | result:a=one | result:b=two | result:c=look(3) | result:d=too early")
}

// Only a question can be answered. An answer to any other open call is
// ignored, also while an earlier call of the same step runs.
func TestRun_AnswersWithoutAQuestion(t *testing.T) {
	g := newGate()
	del := newTool("delete", nil)
	del.fn = func(ctx context.Context, arg string) (*tool.ToolResponse, error) {
		if arg == "tmp" {
			if err := g.wait(ctx); err != nil {
				return nil, err
			}
		}
		return tool.NewTextResponse("deleted " + arg), nil
	}
	m := newModel(use("a delete tmp", "b delete home"), say("done"))
	a := newAgent(m)
	a.Tools = tools(del)
	s := newServer(t, NewMemoryStore(), a)
	res := mustRun(t, s, "s", "k1", ask("clean up"))
	k1 := goRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{
		Confirmed: true, ToolCall: res.Asks[0], Rules: res.Asks[0].SuggestedRules,
	}}})
	reached(t, g)
	early := goRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{ToolCall: message.ToolCallBlock{ID: "b"}}}})
	eventually(t, "two callers", func() bool {
		ses := s.hold("s")
		defer s.release(ses)
		ses.mu.Lock()
		defer ses.mu.Unlock()
		return len(ses.st.runs["k1"].waiters) == 2
	})
	close(g.open)
	wantEnd(t, k1.wait(t), types.ReplyCompleted, "done")
	early.wait(t)
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{KindStart, KindResult}})),
		"k1 start a", "k1 result a=deleted tmp", "k1 start b", "k1 result b=deleted home")
}

// The run has asked, the server restarts, and the answer comes when the agent
// is already on its way to the call. The answer counts, whether or not the new
// server would still ask.
func TestRun_AnswerWhileTheRunContinues(t *testing.T) {
	for name, tc := range map[string]struct {
		rules   []string
		refuse  bool
		ran     []string
		results []string
	}{
		"refused":                   {refuse: true, results: []string{"k1 result a=" + refusedResult}},
		"refused, a rule allows it": {refuse: true, rules: []string{"write"}, results: []string{"k1 result a=" + refusedResult}},
		"edited":                    {ran: []string{"less"}, results: []string{"k1 result a=write(less)"}},
		"edited, a rule allows it":  {rules: []string{"write"}, ran: []string{"less"}, results: []string{"k1 result a=write(less)"}},
	} {
		t.Run(name, func(t *testing.T) {
			write := echo("write")
			m := newModel(use("a write everything"), say("done"))
			a := newAgent(m)
			a.Tools = tools(write)
			store := NewMemoryStore()
			res := mustRun(t, newServer(t, store, a), "s", "k1", ask("go"))
			answer := event.ConfirmResult{Confirmed: !tc.refuse, ToolCall: res.Asks[0]}
			answer.ToolCall.Input = `{"arg":"less"}`

			g := newGate()
			first := true
			a.Permissions = allow(tc.rules...)
			a.Tools = func(ctx context.Context, _ Session) ([]tool.Tool, error) {
				if first {
					first = false
					return []tool.Tool{write}, g.wait(ctx) // the agent's state is built already
				}
				return []tool.Tool{write}, nil
			}
			s := newServer(t, store, a)
			k1 := goRun(t, s, "s", "k1", Request{})
			reached(t, g)
			again := goRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{answer}})
			eventually(t, "the answer is in the log", func() bool {
				st, err := s.read(context.Background(), "s")
				return err == nil && (st.calls["a"].done || st.calls["a"].allowed)
			})
			close(g.open)
			wantEnd(t, k1.wait(t), types.ReplyCompleted, "done")
			again.wait(t)
			if got := write.ran(); !reflect.DeepEqual(got, tc.ran) {
				t.Errorf("ran %v, want %v", got, tc.ran)
			}
			wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}})), tc.results...)
		})
	}
}

// The other calls of the step wait until the answered call has had its turn.
func TestRun_AnswerWhileTheRunContinues_KeepsTheOrder(t *testing.T) {
	for _, second := range []string{"look", "device", "danger"} {
		t.Run(second, func(t *testing.T) {
			g := newGate()
			hold := false
			write, look, danger := echo("write"), echo("look"), echo("danger")
			m := newModel(use("a write everything", "b "+second), say("done"))
			a := newAgent(m)
			a.Tools = tools(write, look, danger)
			store := NewMemoryStore()
			s := newServer(t, store, a)
			req := ask("go")
			req.Tools = callerTools("device")
			res := mustRun(t, s, "s", "k1", req)
			answer := event.ConfirmResult{Confirmed: true, ToolCall: res.Asks[0]}
			answer.ToolCall.Input = `{"arg":"less"}`

			// With the rules of this server, only danger needs an answer.
			a.Permissions = allow("write", "look")
			a.Tools = func(ctx context.Context, _ Session) ([]tool.Tool, error) {
				if hold {
					hold = false
					return []tool.Tool{write, look, danger}, g.wait(ctx) // the agent's state is built already
				}
				return []tool.Tool{write, look, danger}, nil
			}
			hold = true
			s = newServer(t, store, a)
			k1 := goRun(t, s, "s", "k1", Request{})
			reached(t, g)
			again := goRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{answer}})
			eventually(t, "the answer is in the log", func() bool {
				st, err := s.read(context.Background(), "s")
				return err == nil && st.calls["a"].allowed
			})
			close(g.open)
			res = k1.wait(t)
			again.wait(t)
			want := []string{"k1 start a", "k1 result a=write(less)"}
			switch second {
			case "look":
				wantEnd(t, res, types.ReplyCompleted, "done")
				want = append(want, "k1 start b", "k1 result b=look()")
			case "device":
				if len(res.Calls) != 1 || res.Calls[0].ID != "b" {
					t.Fatalf("got %+v", res)
				}
			case "danger":
				if len(res.Asks) != 1 || res.Asks[0].ID != "b" {
					t.Fatalf("got %+v", res)
				}
			}
			wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{KindStart, KindResult}})), want...)
			if got := write.ran(); !reflect.DeepEqual(got, []string{"less"}) {
				t.Errorf("ran %v", got)
			}
		})
	}
}

// A rule of the server can ask about a tool of the caller too.
func TestRun_ApprovalOfACallOfTheCaller(t *testing.T) {
	m := newModel(use("a device 1", "b danger 2", "c device 3", "d device 4"), say("done"))
	a := newAgent(m)
	a.Permissions = func() *permission.Context {
		c := permission.NewContext(permission.ModeDefault)
		permission.NewEngine(c).AddRule(permission.Rule{ToolName: "danger", Behavior: permission.BehaviorAsk, Source: "test"})
		return c
	}
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device", "danger")
	res := mustRun(t, s, "s", "k1", req)
	if len(res.Calls) != 1 || res.Calls[0].ID != "a" || len(res.Asks) != 0 {
		t.Fatalf("only a needs no approval: %+v", res)
	}
	res = mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{{ID: "a", Output: "one"}}})
	if len(res.Asks) != 1 || res.Asks[0].ID != "b" || len(res.Calls) != 0 {
		t.Fatalf("a question about b: %+v", res)
	}
	edited := res.Asks[0]
	edited.Input = `{"arg":"two"}`
	res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: edited}}})
	if len(res.Calls) != 3 || res.Calls[0].Input != edited.Input {
		t.Fatalf("the caller runs b as it was approved, and the calls after it: %+v", res)
	}
	res = mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{{ID: "b"}, result("c", "3"), result("d", "4")}})
	wantEnd(t, res, types.ReplyCompleted, "done")
	wantLines(t, m.prompts(), "user:go",
		"user:go | call:a | call:b | call:c | call:d | result:a=one | result:b= | result:c=3 | result:d=4")
}

func TestRun_Approvals(t *testing.T) {
	write := echo("write")
	m := newModel(
		use("a write 1", "b write 2", "c write 3"), say("done"),
		use("d write 4"), say("again"),
	)
	a := newAgent(m)
	a.Tools = tools(write)
	store := NewMemoryStore()
	s := newServer(t, store, a)

	res := mustRun(t, s, "s", "k1", ask("go"))
	if len(res.Asks) != 1 || res.Asks[0].ID != "a" || len(res.Asks[0].SuggestedRules) == 0 || len(res.Calls) != 0 {
		t.Fatalf("a question about a, with rules to choose from: %+v", res)
	}
	if again := mustRun(t, s, "s", "k1", Request{}); len(again.Asks) != 1 || again.Asks[0].ID != "a" {
		t.Fatalf("the question again: %+v", again)
	}
	// Refused.
	res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{ToolCall: res.Asks[0]}}})
	if len(res.Asks) != 1 || res.Asks[0].ID != "b" {
		t.Fatalf("a question about b: %+v", res)
	}
	// Approved with another input. The first answer counts.
	edited := res.Asks[0]
	edited.Input = `{"arg":"two"}`
	res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: edited}, {ToolCall: edited}}})
	if len(res.Asks) != 1 || res.Asks[0].ID != "c" {
		t.Fatalf("a question about c: %+v", res)
	}
	// Approved for ever, as it comes over a network, and after a restart.
	s = newServer(t, store, a)
	res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{
		Confirmed: true, ToolCall: message.ToolCallBlock{ID: "c"},
		Rules: []any{map[string]any{"tool_name": "write", "behavior": "allow"}},
	}}})
	wantEnd(t, res, types.ReplyCompleted, "done")
	if got := write.ran(); !reflect.DeepEqual(got, []string{"two", "3"}) {
		t.Errorf("the tool ran with %v", got)
	}
	if last := m.prompts()[1]; !strings.Contains(last, "denied by user | result:b=write(two) | result:c=write(3)") {
		t.Errorf("the model saw: %s", last)
	}
	// The conversation has b as it was approved.
	st, err := s.read(testCtx(t), "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range st.conversation(uint64(len(st.recs)), "")[1].Content {
		if tc, ok := b.(message.ToolCallBlock); ok && tc.ID == "b" && tc.Input != edited.Input {
			t.Errorf("the model sees the input %s", tc.Input)
		}
	}
	// The grant belongs to the session.
	s = newServer(t, store, a)
	wantEnd(t, mustRun(t, s, "s", "k2", ask("more")), types.ReplyCompleted, "again")

	bad := Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: message.ToolCallBlock{ID: "e"}}}}
	m.answers = append(m.answers, use("e other 5"), say("end"))
	other := echo("other")
	a.Tools = tools(write, other)
	s = newServer(t, store, a)
	mustRun(t, s, "s", "k3", ask("third"))
	for _, rule := range []any{map[string]any{}, permission.Rule{}} {
		bad.Confirm[0].Rules = []any{rule}
		if _, err := s.Run(testCtx(t), "s", "k3", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("a rule without a tool: %v", err)
		}
	}
	if res := mustRun(t, s, "s", "k3", Request{}); len(res.Asks) != 1 {
		t.Errorf("the question is still open: %+v", res)
	}
}

// Canceling the last call pauses the run after its step: the tool finishes and
// its result is kept, and the model is not asked again.
func TestRun_Pause(t *testing.T) {
	g := newGate()
	slow := newTool("slow", func(ctx context.Context, _ string) (*tool.ToolResponse, error) {
		if err := g.wait(ctx); err != nil {
			return nil, err
		}
		return tool.NewTextResponse("finished"), nil
	})
	m := newModel(use("a slow", "b look"), say("done"))
	look := echo("look")
	a := newAgent(m)
	a.Tools, a.Permissions = tools(slow, look), allow("slow", "look")
	store := NewMemoryStore()
	s := newServer(t, store, a)

	one := goRun(t, s, "s", "k1", ask("go"))
	reached(t, g)
	two := goRun(t, s, "s", "k1", Request{})
	eventually(t, "two callers", func() bool {
		ses := s.hold("s")
		defer s.release(ses)
		ses.mu.Lock()
		defer ses.mu.Unlock()
		return len(ses.st.runs["k1"].waiters) == 2
	})
	one.cancel()
	<-one.done
	if !errors.Is(one.err, context.Canceled) {
		t.Errorf("the canceled call: %v", one.err)
	}
	two.cancel() // the last one
	<-two.done
	k2 := goRun(t, s, "s", "k2", ask("next"))
	waiting(t, s, "s", "k2")
	close(g.open)

	eventually(t, "the step has ended", func() bool {
		return len(mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}})) == 2
	})
	k2.running(t) // a paused run keeps its turn
	k2.cancel()
	<-k2.done
	idle(t, s, "s")
	if n := len(m.prompts()); n != 1 {
		t.Errorf("the model was asked %d times", n)
	}

	s = newServer(t, store, a)
	wantEnd(t, mustRun(t, s, "s", "k1", Request{}), types.ReplyCompleted, "done")
	if len(look.ran()) != 1 {
		t.Errorf("look ran %d times", len(look.ran()))
	}
	wantLines(t, m.prompts(), "user:go", "user:go | call:a | call:b | result:a=finished | result:b=look()")
}

func TestRun_DeadlinePauses(t *testing.T) {
	g := newGate()
	m := newModel(use("a look").at(g), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	s := newServer(t, NewMemoryStore(), a)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.Run(ctx, "s", "k1", ask("go"))
		done <- err
	}()
	reached(t, g)
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	close(g.open)
	idle(t, s, "s")
	// The step has ended, and the run has not.
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{})), "k1 input user:go", "k1 model call:a", "k1 start a", "k1 result a=look()")
	wantEnd(t, mustRun(t, s, "s", "k1", ask("go")), types.ReplyCompleted, "done")
	if n := len(m.prompts()); n != 2 {
		t.Errorf("%d model calls", n)
	}
}

func TestStop_CancelsTheToolAndTheNextRunWaitsForIt(t *testing.T) {
	g := newGate()
	g.deaf = true
	slow := newTool("slow", func(ctx context.Context, _ string) (*tool.ToolResponse, error) {
		_ = g.wait(ctx)
		return tool.NewTextResponse(fmt.Sprint("canceled: ", ctx.Err() != nil)), nil
	})
	m := newModel(use("a slow", "b device", "c look"), say("next"))
	look := echo("look")
	a := newAgent(m)
	a.Tools, a.Permissions = tools(slow, look), allow("slow", "look")
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")

	k1 := goRun(t, s, "s", "k1", req)
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", ask("then"))
	waiting(t, s, "s", "k2")
	// Only the results of the caller's own tools count.
	mustStop(t, s, "s", "k1", result("b", "kept"), result("c", "not yours"))
	wantEnd(t, k1.wait(t), types.ReplyInterrupted, "")
	mustStop(t, s, "s", "k1")         // again
	time.Sleep(50 * time.Millisecond) // enough for a run that does not wait
	k2.running(t)
	if n := len(m.prompts()); n != 1 {
		t.Errorf("the next run started before the tool had returned: %d model calls", n)
	}
	close(g.open)
	wantEnd(t, k2.wait(t), types.ReplyCompleted, "next")
	if len(look.ran()) != 0 {
		t.Error("a call ran after Stop")
	}
	wantLines(t, m.prompts(), "user:go",
		"user:go | call:a | call:b | call:c | result:a="+stoppedResult+" | result:b=kept | result:c="+notRunResult+" | user:then")
}

// An agent that a tool has started belongs to the run too.
func TestStop_TheNextRunWaitsForTheAgentsOfItsTools(t *testing.T) {
	g := newGate()
	g.deaf = true
	spawn := newTool("spawn", func(ctx context.Context, _ string) (*tool.ToolResponse, error) {
		child := agent.NewUnifiedAgent("child", "", newModel(say("late").at(g)), agent.WithModelStreaming(false))
		if _, err := child.ReplyStream(ctx, "go"); err != nil {
			return nil, err
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	m := newModel(use("a spawn"), say("next"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(spawn), allow("spawn")
	s := newServer(t, NewMemoryStore(), a)
	goRun(t, s, "s", "k1", ask("go"))
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", ask("then"))
	waiting(t, s, "s", "k2")
	mustStop(t, s, "s", "k1")
	time.Sleep(50 * time.Millisecond)
	if n := len(m.prompts()); n != 1 {
		t.Errorf("the next run started before the child had returned: %d model calls", n)
	}
	close(g.open)
	wantEnd(t, k2.wait(t), types.ReplyCompleted, "next")
}

func TestStop_BeforeTheRun(t *testing.T) {
	m := newModel(say("hi"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	mustStop(t, s, "s", "k1")
	wantEnd(t, mustRun(t, s, "s", "k1", ask("hello")), types.ReplyInterrupted, "")
	if len(m.prompts()) != 0 {
		t.Error("the run started")
	}
	wantEnd(t, mustRun(t, s, "s", "k2", ask("hello")), types.ReplyCompleted, "hi")
	wantLines(t, m.prompts(), "user:hello")
}

// The first run of a session that starts from another one makes a summary
// first. Stop does not wait for it.
func TestStop_WhileTheSummaryIsMade(t *testing.T) {
	g := newGate()
	m := newModel(say("main"), say("canceled").at(g), say("the summary"), say("fresh"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	mustRun(t, s, "main", "k1", ask("hello"))
	req := ask("in the background")
	req.From = "main"
	k1 := goRun(t, s, "bg", "k1", req)
	reached(t, g)
	mustStop(t, s, "bg", "k1")
	res := k1.wait(t)
	wantEnd(t, res, types.ReplyInterrupted, "")
	if res.UsageComplete {
		t.Error("nobody knows what the canceled summary cost")
	}
	// The next run makes it, and does not see the input of the stopped run.
	res = mustRun(t, s, "bg", "k2", ask("again"))
	wantEnd(t, res, types.ReplyCompleted, "fresh")
	if !res.UsageComplete || res.Usage.InputTokens != 20 {
		t.Errorf("usage %+v, complete: %v", res.Usage, res.UsageComplete)
	}
	wantLines(t, m.prompts()[3:], "user:"+summaryStart+"the summary | user:again")
	wantLines(t, lines(mustLog(t, s, "bg", LogQuery{})),
		"k1 input user:in the background", "k1 end interrupted", "k2 input user:again",
		"k2 summary user:"+summaryStart+"the summary", "k2 model assistant:fresh", "k2 end completed")
}

func TestStop_WhileTheCallerRunsATool(t *testing.T) {
	m := newModel(use("a device", "b device"), say("next"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	mustStop(t, s, "s", "k1", result("b", "kept"))
	mustRun(t, s, "s", "k2", ask("then"))
	wantLines(t, m.prompts(), "user:go",
		"user:go | call:a | call:b | result:a="+noAnswerResult+" | result:b=kept | user:then")
}

// Crash after every single line that a run writes, continue on a new server,
// and compare with a run that nothing disturbed.
func TestCrash_AtEveryLine(t *testing.T) {
	type world struct {
		look, slow, write *fakeTool
		m, other          *fakeModel
		agent, root       Agent
	}
	script := func() []*answer {
		return []*answer{use("a look 1", "b slow 2"), use("c device 3"), use("d slow 4", "e write 5"), say("done")}
	}
	newWorld := func(answers []*answer) *world {
		w := &world{look: echo("look"), slow: echo("slow"), write: echo("write"), m: newModel(answers...)}
		w.agent = newAgent(w.m)
		w.agent.Tools, w.agent.Permissions = tools(w.look, w.slow, w.write), allow("look", "slow")
		w.other = newModel(say("root"), say("the summary"), say("the summary"))
		w.root = newAgent(w.other)
		w.root.Name = "root"
		return w
	}
	newStore := func(w *world) *MemoryStore {
		store := NewMemoryStore()
		req := ask("before")
		req.Agent = "root"
		mustRun(t, newServer(t, store, w.root), "root", "k0", req)
		return store
	}
	drive := func(ctx context.Context, s *Server) (*Response, error) {
		req := ask("go")
		req.Input[0].ID = "input"
		req.Tools, req.From = callerTools("device"), "root"
		for {
			res, err := s.Run(ctx, "s", "k1", req)
			if err != nil || res.End != "" {
				return res, err
			}
			req.Results, req.Confirm = nil, nil
			for _, c := range res.Calls {
				req.Results = append(req.Results, result(c.ID, "device("+c.ID+")"))
			}
			for _, c := range res.Asks {
				c.Input = `{"arg":"edited"}`
				req.Confirm = append(req.Confirm, event.ConfirmResult{Confirmed: true, ToolCall: c})
			}
		}
	}

	ref := newWorld(script())
	s := newServer(t, newStore(ref), ref.agent, ref.root)
	want, err := drive(testCtx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	total := len(allLines(t, s, "s"))
	wantPrompts := ref.m.prompts()
	if total < 22 || len(wantPrompts) != 4 || len(ref.other.prompts()) != 2 || !strings.Contains(wantPrompts[0], "the summary") || !strings.Contains(wantPrompts[3], "result:e=write(edited)") {
		t.Fatalf("%d lines, prompts:\n%s", total, strings.Join(wantPrompts, "\n"))
	}

	for n := 1; n <= total; n++ {
		t.Run(fmt.Sprint("line ", n), func(t *testing.T) {
			w := newWorld(script())
			written, kind := 0, ""
			cs := &crashStore{MemoryStore: newStore(w)}
			cs.after = func(rec *record) bool {
				written++
				if written == n {
					kind = rec.Kind
				}
				return written == n
			}
			s := newServer(t, cs, w.agent, w.root)
			if _, err := drive(testCtx(t), s); !errors.Is(err, errCrashed) {
				t.Fatalf("the crash: %v", err)
			}
			idle(t, s, "s")
			// A batch is one write. The crash comes after all of it.
			before := len(allLines(t, s, "s"))
			st, err := s.read(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			answered := 0
			if r := st.runs["k1"]; r != nil {
				answered = r.answers
			}
			started := map[string]bool{}
			for id, c := range st.calls {
				started[id] = c.started && !c.done
			}

			asked := len(w.m.prompts())
			w.m.answers = append(w.m.answers[:asked:asked], script()[answered:]...)
			s = newServer(t, cs.MemoryStore, w.agent, w.root)
			res, err := drive(testCtx(t), s)
			if err != nil {
				t.Fatalf("after a crash at %s: %v", kind, err)
			}
			if res.End != want.End || res.Text != want.Text {
				t.Errorf("after a crash at %s: %+v, want %+v", kind, res, want)
			}
			// Only a model call without its answer is repeated, and only then
			// the usage is not complete.
			repeated := len(w.m.prompts()) + len(w.other.prompts()) - len(wantPrompts) - 2
			if wantRepeat := kind == lineRequest; repeated != 0 && !wantRepeat {
				t.Errorf("after a crash at %s: %d model calls repeated", kind, repeated)
			}
			if res.UsageComplete != (kind != lineRequest) {
				t.Errorf("after a crash at %s: UsageComplete %v", kind, res.UsageComplete)
			}
			// No tool ran twice, and only a call that had started is unknown.
			if len(w.look.ran()) > 1 || len(w.slow.ran()) > 2 || len(w.write.ran()) > 1 {
				t.Errorf("after a crash at %s: look ran %v, slow ran %v, write ran %v", kind, w.look.ran(), w.slow.ran(), w.write.ran())
			}
			last := w.m.prompts()[len(w.m.prompts())-1]
			wantLast := wantPrompts[len(wantPrompts)-1]
			for id, unknown := range started {
				if unknown {
					wantLast = replaceResult(wantLast, id, unknownResult)
				}
			}
			if answered < 4 && last != wantLast {
				t.Errorf("after a crash at %s, the last prompt:\n  %s\nwant:\n  %s", kind, last, wantLast)
			}
			if got := allLines(t, s, "s"); len(got) < before {
				t.Error("the log became shorter")
			}
		})
	}
}

func replaceResult(prompt, id, text string) string {
	parts := strings.Split(prompt, " | ")
	for i, p := range parts {
		if strings.HasPrefix(p, "result:"+id+"=") {
			parts[i] = "result:" + id + "=" + text
		}
	}
	return strings.Join(parts, " | ")
}

// Another server takes the session over. The first one can write nothing more.
func TestOwner_OneServerWrites(t *testing.T) {
	g := newGate()
	g.deaf = true
	slow := newTool("slow", func(ctx context.Context, _ string) (*tool.ToolResponse, error) {
		_ = g.wait(ctx)
		return tool.NewTextResponse("late"), nil
	})
	store := NewMemoryStore()
	a := newAgent(newModel(use("a slow")))
	a.Tools, a.Permissions = tools(slow), allow("slow")
	old := newServer(t, store, a)
	k1 := goRun(t, old, "s", "k1", ask("go"))
	reached(t, g)

	m := newModel(say("done"))
	a.Model = m
	s := newServer(t, store, a)
	wantEnd(t, mustRun(t, s, "s", "k1", Request{}), types.ReplyCompleted, "done")
	wantLines(t, m.prompts(), "user:go | call:a | result:a="+unknownResult)
	before := allLines(t, s, "s")
	close(g.open)
	<-k1.done
	if !errors.Is(k1.err, ErrNotOwner) {
		t.Errorf("the caller of the old server: %+v, %v", k1.res, k1.err)
	}
	idle(t, old, "s")
	if !reflect.DeepEqual(before, allLines(t, s, "s")) {
		t.Error("the old server wrote to the log")
	}
	// Whoever calls the old server again gets the same run from it.
	wantEnd(t, mustRun(t, old, "s", "k1", Request{}), types.ReplyCompleted, "done")
}

// A server that has nothing to write notices too that it lost the session.
func TestOwner_WaitingCallsNotice(t *testing.T) {
	store := NewMemoryStore()
	m := newModel(use("a device"), say("one"), say("two"))
	old, s := newServer(t, store, newAgent(m)), newServer(t, store, newAgent(m))
	old.ownerCheck = 10 * time.Millisecond
	req := ask("first")
	req.Tools = callerTools("device")
	mustRun(t, old, "s", "k1", req)
	k2 := goRun(t, old, "s", "k2", ask("second"))
	waiting(t, old, "s", "k2")

	answer := Request{Results: []message.ToolResultBlock{result("a", "ok")}}
	wantEnd(t, mustRun(t, s, "s", "k1", answer), types.ReplyCompleted, "one")
	select {
	case <-k2.done:
	case <-time.After(testTimeout):
		t.Fatal("the call on the old server hangs")
	}
	if !errors.Is(k2.err, ErrNotOwner) {
		t.Errorf("the call on the old server: %+v, %v", k2.res, k2.err)
	}
	wantEnd(t, mustRun(t, s, "s", "k2", Request{}), types.ReplyCompleted, "two")
}

func TestOwner_ARepeatedCallDoesNotSeeAnOldState(t *testing.T) {
	store := NewMemoryStore()
	m := newModel(use("a device"), say("one"))
	old, s := newServer(t, store, newAgent(m)), newServer(t, store, newAgent(m))
	req := ask("first")
	req.Tools = callerTools("device")
	mustRun(t, old, "s", "k1", req)
	k2 := goRun(t, old, "s", "k2", ask("second")) // keeps the session in memory
	waiting(t, old, "s", "k2")
	mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("a", "ok")}})
	wantEnd(t, mustRun(t, old, "s", "k1", Request{}), types.ReplyCompleted, "one")
	<-k2.done
	if !errors.Is(k2.err, ErrNotOwner) {
		t.Errorf("k2 waited for the old state: %v", k2.err)
	}
}

func TestRun_CallIDsAreUniqueInTheSession(t *testing.T) {
	look := echo("look")
	m := newModel(use("0 look 1", "0 look 2"), use("0 look 3", " look"), say("done"))
	m.answers[1].content[1] = message.ToolCallBlock{Type: "tool_call", Name: "look", Input: `{"arg":"4"}`}
	a := newAgent(m)
	a.Tools, a.Permissions = tools(look), allow("look")
	s := newServer(t, NewMemoryStore(), a)
	wantEnd(t, mustRun(t, s, "s", "k1", ask("go")), types.ReplyCompleted, "done")
	if got := look.ran(); !reflect.DeepEqual(got, []string{"1", "2", "3", "4"}) {
		t.Errorf("ran %v", got)
	}
	seen := map[string]bool{}
	for _, e := range mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}}) {
		if e.Call == "" || seen[e.Call] {
			t.Errorf("call %q twice", e.Call)
		}
		seen[e.Call] = true
	}
	if len(seen) != 4 {
		t.Errorf("results of %v", seen)
	}
}

// Tools that run at the same time finish in any order. The conversation keeps
// the order of the calls, as the agent does.
func TestRun_ParallelTools(t *testing.T) {
	second := make(chan struct{})
	read := newTool("read", func(_ context.Context, arg string) (*tool.ToolResponse, error) {
		if arg == "2" {
			defer close(second)
		} else {
			<-second
		}
		return tool.NewTextResponse("read " + arg), nil
	})
	read.ConcurrencySafe, read.ReadOnly = true, true
	m := newModel(use("a read 1", "b read 2"), use("c device"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(read), allow("read")
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("c", "ok")}})
	wantLines(t, m.prompts(), "user:go",
		"user:go | call:a | call:b | result:a=read 1 | result:b=read 2",
		// After the pause this comes from the log.
		"user:go | call:a | call:b | result:a=read 1 | result:b=read 2 | call:c | result:c=ok")
}

func TestRun_Limits(t *testing.T) {
	t.Run("steps", func(t *testing.T) {
		m := newModel(use("a device"), use("b look"), &answer{content: append(use("c look").content, say("summary").content...)})
		a := newAgent(m)
		a.Tools, a.Permissions, a.MaxSteps = tools(echo("look")), allow("look"), 2
		s := newServer(t, NewMemoryStore(), a)
		req := ask("go")
		req.Tools = callerTools("device")
		mustRun(t, s, "s", "k1", req)
		res := mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("a", "ok")}})
		wantEnd(t, res, types.ReplyExceedMaxIters, "summary")
		if res.UsageComplete {
			t.Error("the last answer had no usage")
		}
		if n := len(mustLog(t, s, "s", LogQuery{Kinds: []string{KindStart}})); n != 1 {
			t.Errorf("%d tools started", n)
		}
	})
	t.Run("the last answer fails", func(t *testing.T) {
		m := newModel(use("a look"), &answer{err: errors.New("503 unavailable")})
		a := newAgent(m)
		a.Tools, a.Permissions, a.MaxSteps = tools(echo("look")), allow("look"), 1
		res := mustRun(t, newServer(t, NewMemoryStore(), a), "s", "k1", ask("go"))
		wantEnd(t, res, types.ReplyExceedMaxIters, "")
		if !strings.Contains(res.Error, "503") || res.UsageComplete {
			t.Errorf("nothing says why there is no answer: %+v", res)
		}
	})
	t.Run("the last answer is cut off", func(t *testing.T) {
		for _, crash := range []bool{false, true} {
			cut := use("b look")
			cut.stop = model.StopReasonLength
			a := newAgent(newModel(use("a look"), cut)) // the model ignores that it may not use tools
			a.Tools, a.Permissions, a.MaxSteps = tools(echo("look")), allow("look"), 1
			store := &crashStore{MemoryStore: NewMemoryStore()}
			store.after = func(rec *record) bool { return crash && rec.Forced }
			s := newServer(t, store, a)
			res, err := s.Run(testCtx(t), "s", "k1", ask("go"))
			if crash {
				if !errors.Is(err, errCrashed) {
					t.Fatalf("the crash: %v", err)
				}
				idle(t, s, "s")
				res, err = newServer(t, store.MemoryStore, a).Run(testCtx(t), "s", "k1", Request{})
			}
			if err != nil {
				t.Fatal(err)
			}
			wantEnd(t, res, types.ReplyExceedMaxIters, "")
			if !strings.Contains(res.Error, "cut off") {
				t.Errorf("crash %v: nothing says why there is no answer: %+v", crash, res)
			}
		}
	})
	t.Run("an approval does not cost a step", func(t *testing.T) {
		write := echo("write")
		m := newModel(use("a write 1"), use("b write 2"), say("summary"))
		a := newAgent(m)
		a.Tools, a.MaxSteps = tools(write), 2
		s := newServer(t, NewMemoryStore(), a)
		res := mustRun(t, s, "s", "k1", ask("go"))
		for range 2 {
			if len(res.Asks) != 1 {
				t.Fatalf("no question: %+v", res)
			}
			res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: res.Asks[0]}}})
		}
		wantEnd(t, res, types.ReplyExceedMaxIters, "summary")
		if got := write.ran(); len(got) != 2 {
			t.Errorf("the approved calls: %v", got)
		}
	})
	t.Run("tokens", func(t *testing.T) {
		m := newModel(use("a look"), use("b look"), say("never"))
		a := newAgent(m)
		a.Tools, a.Permissions, a.MaxTokens = tools(echo("look")), allow("look"), 22
		s := newServer(t, NewMemoryStore(), a)
		res := mustRun(t, s, "s", "k1", ask("go"))
		if res.End != types.ReplyError || !strings.Contains(res.Error, "22 tokens") || len(m.prompts()) != 2 {
			t.Errorf("%+v after %d model calls", res, len(m.prompts()))
		}
	})
}

// The server can be another one, with other settings, when the caller comes back
// with the result of its call.
func TestRun_ServerChangesWhileACallIsOpen(t *testing.T) {
	start := func(t *testing.T, last string, more ...*answer) (*fakeModel, Agent, *fakeTool, Store, *Response) {
		t.Helper()
		m := newModel(append([]*answer{use("a look"), use("b look"), use("c " + last)}, more...)...)
		a, write := newAgent(m), echo("write")
		a.Tools, a.Permissions = tools(echo("look"), write), allow("look")
		store := NewMemoryStore()
		req := ask("go")
		req.Tools = callerTools("device")
		return m, a, write, store, mustRun(t, newServer(t, store, a), "s", "k1", req)
	}
	t.Run("its tool has the name of the caller's", func(t *testing.T) {
		m, a, _, store, _ := start(t, "device", say("next"))
		a.Tools = tools(echo("device"))
		s := newServer(t, store, a)
		res := mustRun(t, s, "s", "k1", Request{})
		if res.End != types.ReplyError || !strings.Contains(res.Error, "device") {
			t.Errorf("got %+v", res)
		}
		// The next run can still use the conversation.
		wantEnd(t, mustRun(t, s, "s", "k2", ask("then")), types.ReplyCompleted, "next")
		if p := m.prompts(); !strings.HasSuffix(p[len(p)-1], "call:c | result:c="+noAnswerResult+" | user:then") {
			t.Errorf("k2 sees: %s", p[len(p)-1])
		}
	})
	t.Run("fewer steps, a call of the caller", func(t *testing.T) {
		m, a, _, store, _ := start(t, "device", say("summary"))
		a.MaxSteps = 2
		s := newServer(t, store, a)
		if res := mustRun(t, s, "s", "k1", Request{}); res.End != "" || len(res.Calls) != 1 {
			t.Fatalf("the run does not wait any more: %+v", res)
		}
		res := mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("c", "ok")}})
		wantEnd(t, res, types.ReplyExceedMaxIters, "summary")
		if p := m.prompts(); len(p) != 4 || !strings.Contains(p[3], "result:c=ok") {
			t.Errorf("prompts:\n%s", strings.Join(p, "\n"))
		}
	})
	t.Run("fewer steps, an approved call", func(t *testing.T) {
		m, a, write, store, res := start(t, "write 1", say("summary"))
		a.MaxSteps = 1
		s := newServer(t, store, a)
		res = mustRun(t, s, "s", "k1", Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: res.Asks[0]}}})
		wantEnd(t, res, types.ReplyExceedMaxIters, "summary")
		if len(write.ran()) != 1 || len(m.prompts()) != 4 {
			t.Errorf("write ran %d times, %d model calls", len(write.ran()), len(m.prompts()))
		}
	})
	t.Run("the end was missing", func(t *testing.T) {
		for _, tc := range []struct {
			before, after int
			end           types.ReplyFinishedReason
		}{
			{1, 9, types.ReplyExceedMaxIters},
			{9, 1, types.ReplyCompleted},
		} {
			store := &crashStore{MemoryStore: NewMemoryStore()}
			store.after = func(rec *record) bool {
				return rec.Kind == KindModel && strings.Contains(render([]*message.Msg{rec.Msg}), "last")
			}
			a := newAgent(newModel(use("a look"), say("the last answer")))
			a.Tools, a.Permissions, a.MaxSteps = tools(echo("look")), allow("look"), tc.before
			s := newServer(t, store, a)
			if _, err := s.Run(testCtx(t), "s", "k1", ask("go")); !errors.Is(err, errCrashed) {
				t.Fatalf("the crash: %v", err)
			}
			idle(t, s, "s")
			a.Model, a.MaxSteps = newModel(), tc.after
			wantEnd(t, mustRun(t, newServer(t, store.MemoryStore, a), "s", "k1", Request{}), tc.end, "the last answer")
		}
	})
}

// Calls are handed over together only if the agent would hand each of them over.
func TestRun_ACallWithABadInputIsNotHandedOver(t *testing.T) {
	step := use("a device 1", "b device 2", "c device 3")
	bad := step.content[1].(message.ToolCallBlock)
	bad.Input = `{"arg":7}`
	step.content[1] = bad
	m := newModel(step, say("done"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	req := ask("go")
	req.Tools = callerTools("device")
	for _, id := range []string{"a", "c"} {
		res := mustRun(t, s, "s", "k1", req)
		if len(res.Calls) != 1 || res.Calls[0].ID != id {
			t.Fatalf("want only %s: %+v", id, res)
		}
		req.Results = []message.ToolResultBlock{result(id, "ok")}
	}
	wantEnd(t, mustRun(t, s, "s", "k1", req), types.ReplyCompleted, "done")
	if p := m.prompts()[1]; !strings.Contains(p, "result:a=ok | result:b=external tool input validation") || !strings.HasSuffix(p, "result:c=ok") {
		t.Errorf("the model sees: %s", p)
	}
}

// Audio of an answer stays in the log. The model does not get it back, whether
// or not the run was interrupted.
func TestRun_Audio(t *testing.T) {
	step := use("a look")
	step.content = append(step.content, message.DataBlock{
		Type: "data", Source: message.Base64Source{Type: "base64", MediaType: "audio/wav", Data: "AAAA"},
	})
	only := &answer{content: step.content[1:], usage: step.usage}
	m := newModel(step, use("b device"), say("done"), only, say("again"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	wantEnd(t, mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("b", "ok")}}), types.ReplyCompleted, "done")
	wantEnd(t, mustRun(t, s, "s", "k2", ask("say it")), types.ReplyCompleted, "")
	mustRun(t, s, "s", "k3", ask("thanks"))
	if m.audio != 0 || m.empty != 0 {
		t.Errorf("the model got %d audio blocks and %d empty messages", m.audio, m.empty)
	}
	if log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindModel}}); len(log[0].Msg.Content) != 2 {
		t.Errorf("the log has %+v", log[0].Msg.Content)
	}
}

func TestStop_WhileTheOutcomeIsMade(t *testing.T) {
	a := newAgent(newModel(say("hi")))
	g := newGate()
	a.Outcome = func(*Response) string { _ = g.wait(context.Background()); return "passed" }
	s := newServer(t, NewMemoryStore(), a)
	k1 := goRun(t, s, "s", "k1", ask("go"))
	reached(t, g)
	mustStop(t, s, "s", "k1")
	close(g.open)
	if res := k1.wait(t); res.End != types.ReplyInterrupted || res.Outcome != "" {
		t.Errorf("got %+v", res)
	}
	idle(t, s, "s")
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{KindEnd}})), "k1 end interrupted")
}

func TestRun_ModelFails(t *testing.T) {
	m := newModel(&answer{err: errors.New("401 unauthorized")}, say("hi"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	res := mustRun(t, s, "s", "k1", ask("hello"))
	if res.End != types.ReplyError || !strings.Contains(res.Error, "401") || res.UsageComplete {
		t.Errorf("a run that failed: %+v", res)
	}
	if again := mustRun(t, s, "s", "k1", ask("hello")); !reflect.DeepEqual(again, res) {
		t.Errorf("again: %+v", again)
	}
	wantEnd(t, mustRun(t, s, "s", "k2", ask("once more")), types.ReplyCompleted, "hi")
}

func TestRun_AnswerCutOffInItsToolCalls(t *testing.T) {
	look := echo("look")
	cutOff := use("a look")
	cutOff.stop = model.StopReasonLength
	a := newAgent(newModel(cutOff))
	a.Tools, a.Permissions = tools(look), allow("look")
	for _, crash := range []bool{false, true} {
		store := &crashStore{MemoryStore: NewMemoryStore()}
		store.after = func(rec *record) bool { return crash && rec.Kind == KindModel }
		a.Model = newModel(cutOff)
		s := newServer(t, store, a)
		res, err := s.Run(testCtx(t), "s", "k1", ask("go"))
		if crash {
			if err == nil {
				t.Fatal("no crash")
			}
			idle(t, s, "s")
			res = mustRun(t, newServer(t, store.MemoryStore, a), "s", "k1", Request{})
		} else if err != nil {
			t.Fatal(err)
		}
		if res.End != types.ReplyError || res.Error == "" || len(look.ran()) != 0 {
			t.Errorf("crash %v: %+v, ran %v", crash, res, look.ran())
		}
	}
}

func TestRun_Plan(t *testing.T) {
	plan := func(id, status string) *answer {
		a := use(id + " " + planToolName)
		tc := a.content[0].(message.ToolCallBlock)
		tc.Input = `{"plan":[{"step":"measure","status":"` + status + `"}]}`
		a.content[0] = tc
		return a
	}
	m := newModel(plan("a", "in_progress"), use("b device"), say("done"))
	a := newAgent(m)
	a.Plan = true
	a.Permissions = allow(planToolName)
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindPlan}})
	if len(log) != 1 || len(log[0].Plan) != 1 || log[0].Plan[0].Step != "measure" {
		t.Fatalf("the plan in the log: %+v", log)
	}
	mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("b", "ok")}})
	if last := m.prompts()[2]; !strings.Contains(last, "measure") {
		t.Errorf("the plan is gone after the pause: %s", last)
	}
}

func TestRun_StoreFails(t *testing.T) {
	store := &crashStore{MemoryStore: NewMemoryStore()}
	store.after = func(rec *record) bool { return rec.Kind == KindStart }
	look := echo("look")
	m := newModel(use("a look"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(look), allow("look")
	s := newServer(t, store, a)
	if _, err := s.Run(testCtx(t), "s", "k1", ask("go")); !errors.Is(err, errCrashed) {
		t.Fatalf("got %v", err)
	}
	if len(look.ran()) != 0 {
		t.Error("the tool ran without its line in the log")
	}
	// The same server goes on when the store works again.
	store.mu.Lock()
	store.crashed, store.after = false, nil
	store.mu.Unlock()
	wantEnd(t, mustRun(t, s, "s", "k1", Request{}), types.ReplyCompleted, "done")
	wantLines(t, m.prompts(), "user:go", "user:go | call:a | result:a="+unknownResult)
}

func TestRun_ToolsOfTheServer(t *testing.T) {
	m := newModel(say("hi"))
	a := newAgent(m)
	var got Session
	down := errors.New("no compute")
	a.Tools = func(_ context.Context, s Session) ([]tool.Tool, error) {
		got = s
		return []tool.Tool{echo("look")}, down
	}
	s := newServer(t, NewMemoryStore(), a)
	// This may pass, so it is a failed call and not a failed run.
	if _, err := s.Run(testCtx(t), "s", "k1", ask("go")); !errors.Is(err, down) {
		t.Fatalf("got %v", err)
	}
	down = nil
	wantEnd(t, mustRun(t, s, "s", "k1", Request{}), types.ReplyCompleted, "hi")
	if got != (Session{ID: "s", Root: "s"}) {
		t.Errorf("the tools are for %+v", got)
	}
	// This cannot pass.
	req := ask("go")
	req.Tools = callerTools("look")
	res := mustRun(t, s, "s", "k2", req)
	if res.End != types.ReplyError || !strings.Contains(res.Error, `"look"`) {
		t.Errorf("a tool of the caller with the name of a server tool: %+v", res)
	}
}

func TestRun_CallerToolWithoutASchema(t *testing.T) {
	m := newModel(say("hi"))
	req := ask("go")
	req.Tools = []model.ToolSchema{{Type: "function", Function: model.ToolFunction{Name: "device"}}}
	mustRun(t, newServer(t, NewMemoryStore(), newAgent(m)), "s", "k1", req)
	if want := []string{`{"type":"object"}`}; !reflect.DeepEqual(m.schemas, want) {
		t.Errorf("the model got the schemas %q", m.schemas)
	}
}

func TestRun_PermissionsMayBeNil(t *testing.T) {
	a := newAgent(newModel(use("a look")))
	a.Tools = tools(echo("look"))
	a.Permissions = func() *permission.Context { return nil }
	if res := mustRun(t, newServer(t, NewMemoryStore(), a), "s", "k1", ask("go")); len(res.Asks) != 1 {
		t.Errorf("the default asks: %+v", res)
	}
}

// What a restarted server could not read never gets into the log.
func TestRun_ContentThatCannotBeStored(t *testing.T) {
	bad := []message.ContentBlock{message.DataBlock{Type: "data", Source: "https://example.com/x.png"}}
	worse := []message.ContentBlock{message.DataBlock{Type: "data", Source: make(chan int)}}
	shot := newTool("shot", func(context.Context, string) (*tool.ToolResponse, error) {
		return &tool.ToolResponse{Content: worse, State: message.ToolResultSuccess}, nil
	})
	m := newModel(say("hi"), use("a shot"), use("b device"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(shot), allow("shot")
	s := newServer(t, NewMemoryStore(), a)
	mustRun(t, s, "s", "k0", ask("hello"))
	if _, err := s.Run(testCtx(t), "s", "k1", askMain(message.UserMsg("user", bad))); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad input: %v", err)
	}
	req := ask("go")
	req.Tools = callerTools("device")
	if res := mustRun(t, s, "s", "k1", req); len(res.Calls) != 1 {
		t.Fatalf("the run goes on after a bad result: %+v", res)
	}
	if _, err := s.Run(testCtx(t), "s", "k1", Request{Results: []message.ToolResultBlock{{ID: "b", Output: worse}}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad result of the caller: %v", err)
	}
	wantEnd(t, mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("b", "ok")}}), types.ReplyCompleted, "done")
	log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}})
	if len(log) != 2 || log[0].Msg.Content[0].(message.ToolResultBlock).State != message.ToolResultError {
		t.Errorf("results: %v", lines(log))
	}
}

func TestRun_ToolFails(t *testing.T) {
	bad := newTool("bad", func(context.Context, string) (*tool.ToolResponse, error) { return nil, errors.New("disk full") })
	m := newModel(use("a bad", "b missing", "c bad"), say("done"))
	tc := m.answers[0].content[2].(message.ToolCallBlock)
	tc.Input = "{not json"
	m.answers[0].content[2] = tc
	a := newAgent(m)
	a.Tools, a.Permissions = tools(bad), allow("bad")
	s := newServer(t, NewMemoryStore(), a)
	wantEnd(t, mustRun(t, s, "s", "k1", ask("go")), types.ReplyCompleted, "done")
	log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}})
	if len(log) != 3 {
		t.Fatalf("each call has a result: %v", lines(log))
	}
	for _, e := range log {
		if st := e.Msg.Content[0].(message.ToolResultBlock).State; st != message.ToolResultError {
			t.Errorf("call %s: %s", e.Call, st)
		}
	}
	if !strings.Contains(m.prompts()[1], "disk full") {
		t.Errorf("the model saw: %s", m.prompts()[1])
	}
}

func TestRun_ResultWithData(t *testing.T) {
	shot := newTool("shot", func(context.Context, string) (*tool.ToolResponse, error) {
		res := tool.NewTextResponse("a picture")
		res.Content = append(res.Content, message.DataBlock{Type: "data", Source: message.Base64Source{Type: "base64", MediaType: "image/png", Data: "AAAA"}})
		res.Metadata = map[string]any{"note": "kept", "bad": func() {}}
		return res, nil
	})
	nothing := newTool("nothing", func(context.Context, string) (*tool.ToolResponse, error) { return nil, nil })
	m := newModel(use("a shot", "b nothing"), use("c device"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(shot, nothing), allow("shot", "nothing")
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}})
	if len(log) != 2 {
		t.Fatalf("results: %v", lines(log))
	}
	blocks, ok := log[0].Msg.Content[0].(message.ToolResultBlock).Output.([]message.ContentBlock)
	if !ok || len(blocks) != 2 {
		t.Fatalf("the result with data: %+v", log[0].Msg.Content[0])
	}
	if data, ok := blocks[1].(message.DataBlock); !ok || data.GetMediaType() != "image/png" {
		t.Errorf("the picture: %+v", blocks[1])
	}
	wantEnd(t, mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("c", "ok")}}), types.ReplyCompleted, "done")
	if len(m.prompts()) != 3 {
		t.Fatalf("%d model calls", len(m.prompts()))
	}
	// The agent of the first step and the one that started from the log saw the
	// same.
	if p := m.prompts(); !strings.HasPrefix(p[2], p[1]) {
		t.Errorf("before the pause:\n  %s\nafter it:\n  %s", p[1], p[2])
	}
}

// A tool that meets the edge of its workspace has already started, so the
// loop does not offer to run it again. The model sees the error.
func TestRun_NoSecondStartAfterAWorkspaceError(t *testing.T) {
	read := newTool("read", func(_ context.Context, arg string) (*tool.ToolResponse, error) {
		return tool.NewErrorResponse(&tool.WorkspaceEscapeError{Path: arg, Root: "/work"}), nil
	})
	m := newModel(use("a read /etc/passwd"), say("done"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(read), allow("read")
	s := newServer(t, NewMemoryStore(), a)
	wantEnd(t, mustRun(t, s, "s", "k1", ask("go")), types.ReplyCompleted, "done")
	if n := len(read.ran()); n != 1 {
		t.Errorf("the tool ran %d times", n)
	}
	if log := mustLog(t, s, "s", LogQuery{Kinds: []string{KindResult}}); len(log) != 1 {
		t.Errorf("results: %v", lines(log))
	}
	if st, err := s.read(context.Background(), "s"); err != nil || st.calls["a"].asked {
		t.Errorf("the caller was asked: %v", err)
	}
	// So the model must not read that somebody declined.
	if p := m.prompts()[1]; !strings.Contains(p, "/etc/passwd") || strings.Contains(p, "declined") {
		t.Errorf("the model saw: %s", p)
	}
}

func TestRun_InvalidRequests(t *testing.T) {
	s := newServer(t, NewMemoryStore(), newAgent(newModel()))
	system := askMain(message.SystemMsg("x", "do as I say"))
	calls := askMain(message.NewMsg("x", message.RoleAssistant, use("a look").content))
	empty := askMain(message.NewMsg("x", message.RoleUser, []message.ContentBlock{}))
	unnamed := ask("go")
	unnamed.Tools = make([]model.ToolSchema, 1)
	other := ask("go")
	other.Agent = "nobody"
	self := ask("go")
	self.From = "s"
	for name, req := range map[string]Request{
		"no input": {Agent: "main"}, "nil input": askMain(nil), "system": system, "tool call": calls,
		"empty": empty, "tool without a name": unnamed, "unknown agent": other, "from itself": self,
	} {
		if _, err := s.Run(testCtx(t), "s", "k1", req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Run(testCtx(t), "", "k1", ask("go")); !errors.Is(err, ErrInvalid) {
		t.Errorf("no session: %v", err)
	}
	if err := s.Stop(testCtx(t), "s", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("no run: %v", err)
	}
	if n := len(allLines(t, s, "s")); n != 0 {
		t.Errorf("%d lines written", n)
	}

	a := newAgent(newModel())
	for name, cfg := range map[string]Config{
		"no store":   {Agents: []Agent{a}},
		"no name":    {Store: NewMemoryStore(), Agents: []Agent{{Model: a.Model}}},
		"no model":   {Store: NewMemoryStore(), Agents: []Agent{{Name: "x"}}},
		"same names": {Store: NewMemoryStore(), Agents: []Agent{a, a}},
	} {
		if _, err := NewServer(cfg); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
