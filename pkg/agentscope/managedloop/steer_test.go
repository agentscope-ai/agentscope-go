package managedloop

import (
	"context"
	"reflect"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// The steering tests of section 10 of issue #337.

func TestSteer_InputIsSeenAtTheNextStep(t *testing.T) {
	inModel := newGate()
	m := newModel(
		use("a look x").at(inModel),
		say("done with both"),
	)
	a := newAgent(m)
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	s := newServer(t, NewMemoryStore(), a)

	k1 := goRun(t, s, "s", "k1", ask("first"))
	reached(t, inModel)
	k2 := goRun(t, s, "s", "k2", steer("second"))
	waiting(t, s, "s", "k2")
	k2.running(t)
	close(inModel.open)

	res := k2.wait(t)
	wantEnd(t, res, types.ReplyCompleted, "")
	if res.TakenBy != "k1" || res.Usage != nil || !res.UsageComplete {
		t.Errorf("k2: %+v", res)
	}
	res = k1.wait(t)
	wantEnd(t, res, types.ReplyCompleted, "done with both")
	if res.TakenBy != "" || res.Usage == nil || res.Usage.InputTokens != 20 || res.Usage.OutputTokens != 2 {
		t.Errorf("k1 pays for both steps: %+v, usage %+v", res, res.Usage)
	}

	wantLines(t, m.prompts(),
		"user:first",
		"user:first | call:a | result:a=look(x) | user:second",
	)
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{})),
		"k1 input user:first",
		"k2 input user:second",
		"k1 model call:a",
		"k1 start a",
		"k1 result a=look(x)",
		"k2 end completed by k1",
		"k1 model assistant:done with both",
		"k1 end completed",
	)
}

func TestSteer_OpenRunEndsFirst(t *testing.T) {
	ends := map[string]struct {
		first *answer
		stop  bool
		end   types.ReplyFinishedReason
		text  string
		seen  string // what the second run sees of the first
	}{
		"last answer": {first: say("one"), end: types.ReplyCompleted, text: "one", seen: "user:first | assistant:one | "},
		"error":       {first: &answer{err: errCrashed}, end: types.ReplyError, seen: "user:first | "},
		"stop":        {first: say("never"), stop: true, end: types.ReplyInterrupted, seen: "user:first | "},
	}
	for name, tc := range ends {
		t.Run(name, func(t *testing.T) {
			g := newGate()
			m := newModel(tc.first.at(g), say("two"))
			s := newServer(t, NewMemoryStore(), newAgent(m))

			k1 := goRun(t, s, "s", "k1", ask("first"))
			reached(t, g)
			k2 := goRun(t, s, "s", "k2", steer("second"))
			waiting(t, s, "s", "k2")
			if tc.stop {
				mustStop(t, s, "s", "k1")
			}
			close(g.open)

			wantEnd(t, k1.wait(t), tc.end, tc.text)
			res := k2.wait(t)
			wantEnd(t, res, types.ReplyCompleted, "two")
			if res.TakenBy != "" || res.Usage == nil || res.Usage.InputTokens != 10 {
				t.Errorf("k2 runs by itself, with its own usage: %+v", res)
			}
			wantLines(t, m.prompts(), "user:first", tc.seen+"user:second")
			end := mustLog(t, s, "s", LogQuery{Run: "k2", Kinds: []string{KindEnd}})
			if len(end) != 1 || end[0].TakenBy != "" {
				t.Errorf("the log says that k2 was taken: %+v", end)
			}
		})
	}
}

func TestSteer_BudgetEndsTheOpenRunFirst(t *testing.T) {
	g := newGate()
	m := newModel(use("a look").at(g), say("two"))
	a := newAgent(m)
	a.Tools, a.Permissions, a.MaxTokens = tools(echo("look")), allow("look"), 11
	s := newServer(t, NewMemoryStore(), a)

	k1 := goRun(t, s, "s", "k1", ask("first"))
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", steer("second"))
	waiting(t, s, "s", "k2")
	close(g.open)

	res := k1.wait(t)
	if res.End != types.ReplyError || res.Error == "" {
		t.Errorf("k1 used its budget: %+v", res)
	}
	// k2 has a budget of its own.
	wantEnd(t, k2.wait(t), types.ReplyCompleted, "two")
	wantLines(t, m.prompts(), "user:first", "user:first | call:a | result:a=look() | user:second")
}

func TestSteer_SeveralInputsKeepTheirOrder(t *testing.T) {
	t.Run("the open run takes them", func(t *testing.T) {
		g := newGate()
		m := newModel(use("a look").at(g), say("all"), say("late"))
		a := newAgent(m)
		a.Tools, a.Permissions = tools(echo("look")), allow("look")
		s := newServer(t, NewMemoryStore(), a)

		k1 := goRun(t, s, "s", "k1", ask("first"))
		reached(t, g)
		k2 := goRun(t, s, "s", "k2", steer("second"))
		waiting(t, s, "s", "k2")
		k3 := goRun(t, s, "s", "k3", ask("without steer"))
		waiting(t, s, "s", "k3")
		k4 := goRun(t, s, "s", "k4", steer("fourth"))
		waiting(t, s, "s", "k4")
		close(g.open)

		wantEnd(t, k1.wait(t), types.ReplyCompleted, "all")
		for _, k := range []*pendingRun{k2, k4} {
			if res := k.wait(t); res.End != types.ReplyCompleted || res.TakenBy != "k1" {
				t.Errorf("taken by k1: %+v", res)
			}
		}
		// k4 has overtaken k3, which waits for its turn.
		wantEnd(t, k3.wait(t), types.ReplyCompleted, "late")
		wantLines(t, m.prompts(),
			"user:first",
			"user:first | call:a | result:a=look() | user:second | user:fourth",
			"user:first | call:a | result:a=look() | user:second | user:fourth | assistant:all | user:without steer",
		)
	})
	t.Run("the first of them takes the others", func(t *testing.T) {
		g := newGate()
		m := newModel(say("one").at(g), say("the rest"))
		s := newServer(t, NewMemoryStore(), newAgent(m))

		k1 := goRun(t, s, "s", "k1", ask("first"))
		reached(t, g)
		var rest []*pendingRun
		for _, k := range []string{"k2", "k3", "k4"} {
			rest = append(rest, goRun(t, s, "s", k, steer("input of "+k)))
			waiting(t, s, "s", k)
		}
		close(g.open)

		wantEnd(t, k1.wait(t), types.ReplyCompleted, "one")
		res := rest[0].wait(t)
		wantEnd(t, res, types.ReplyCompleted, "the rest")
		if res.TakenBy != "" {
			t.Errorf("k2 answers itself: %+v", res)
		}
		for _, k := range rest[1:] {
			if res := k.wait(t); res.TakenBy != "k2" || res.End != types.ReplyCompleted {
				t.Errorf("taken by k2: %+v", res)
			}
		}
		wantLines(t, m.prompts(),
			"user:first",
			"user:first | assistant:one | user:input of k2 | user:input of k3 | user:input of k4",
		)
	})
}

// The take is one line of the log, so a crash right after it neither loses the
// input nor repeats it.
func TestSteer_CrashRightAfterTheTake(t *testing.T) {
	g := newGate()
	store := &crashStore{MemoryStore: NewMemoryStore()}
	store.after = func(rec *record) bool { return rec.TakenBy != "" }
	look := echo("look")
	a := newAgent(newModel(use("a look").at(g)))
	a.Tools, a.Permissions = tools(look), allow("look")
	s := newServer(t, store, a)

	k1 := goRun(t, s, "s", "k1", ask("first"))
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", steer("second"))
	waiting(t, s, "s", "k2")
	close(g.open)
	<-k1.done
	<-k2.done
	if k1.err == nil || k2.err == nil {
		t.Fatalf("both callers lost the server: %v, %v", k1.err, k2.err)
	}
	idle(t, s, "s")

	m := newModel(say("both"))
	a.Model = m
	s = newServer(t, store.MemoryStore, a)
	res := mustRun(t, s, "s", "k2", steer("second"))
	if res.End != types.ReplyCompleted || res.TakenBy != "k1" {
		t.Errorf("k2 after the crash: %+v", res)
	}
	if len(m.prompts()) != 0 {
		t.Error("asking for k2 started the model")
	}
	end := mustLog(t, s, "s", LogQuery{Run: "k2", Kinds: []string{KindEnd}})
	if len(end) != 1 || end[0].TakenBy != "k1" {
		t.Errorf("the log after the crash: %+v", end)
	}
	wantEnd(t, mustRun(t, s, "s", "k1", ask("first")), types.ReplyCompleted, "both")
	wantLines(t, m.prompts(), "user:first | call:a | result:a=look() | user:second")
	if ran := look.ran(); len(ran) != 1 {
		t.Errorf("the tool ran %d times", len(ran))
	}
}

func TestSteer_UntilItIsTakenItIsAnOrdinaryRun(t *testing.T) {
	setup := func(t *testing.T, last ...*answer) (*Server, *fakeModel, *gate, *pendingRun, *pendingRun) {
		g := newGate()
		m := newModel(append([]*answer{use("a look").at(g)}, last...)...)
		a := newAgent(m)
		a.Tools, a.Permissions = tools(echo("look")), allow("look")
		s := newServer(t, NewMemoryStore(), a)
		k1 := goRun(t, s, "s", "k1", ask("first"))
		reached(t, g)
		k2 := goRun(t, s, "s", "k2", steer("second"))
		waiting(t, s, "s", "k2")
		return s, m, g, k1, k2
	}
	t.Run("Stop withdraws it", func(t *testing.T) {
		s, m, g, k1, k2 := setup(t, say("one"))
		mustStop(t, s, "s", "k2")
		wantEnd(t, k2.wait(t), types.ReplyInterrupted, "")
		close(g.open)
		wantEnd(t, k1.wait(t), types.ReplyCompleted, "one")
		wantLines(t, m.prompts(), "user:first", "user:first | call:a | result:a=look()")
	})
	t.Run("canceling its call pauses it", func(t *testing.T) {
		s, m, g, k1, k2 := setup(t, say("one"), say("two"))
		k2.cancel()
		<-k2.done
		close(g.open)
		wantEnd(t, k1.wait(t), types.ReplyCompleted, "one")
		wantEnd(t, mustRun(t, s, "s", "k2", Request{}), types.ReplyCompleted, "two")
		wantLines(t, m.prompts(),
			"user:first",
			"user:first | call:a | result:a=look()",
			"user:first | call:a | result:a=look() | assistant:one | user:second",
		)
	})
	t.Run("repeating the call is safe", func(t *testing.T) {
		s, m, g, k1, k2 := setup(t, say("both"))
		again := goRun(t, s, "s", "k2", steer("second"))
		eventually(t, "two callers wait for k2", func() bool {
			ses := s.hold("s")
			defer s.release(ses)
			ses.mu.Lock()
			defer ses.mu.Unlock()
			return len(ses.st.runs["k2"].waiters) == 2
		})
		close(g.open)
		wantEnd(t, k1.wait(t), types.ReplyCompleted, "both")
		for _, k := range []*pendingRun{k2, again} {
			if res := k.wait(t); res.TakenBy != "k1" {
				t.Errorf("taken by k1: %+v", res)
			}
		}
		if res := mustRun(t, s, "s", "k2", steer("second")); res.TakenBy != "k1" {
			t.Errorf("a late repetition: %+v", res)
		}
		wantLines(t, m.prompts(), "user:first", "user:first | call:a | result:a=look() | user:second")
	})
}

// While the open run needs its caller, or is paused, steering input waits. It
// does not answer the calls.
func TestSteer_WaitsWhileTheOpenRunWaits(t *testing.T) {
	m := newModel(use("a device"), say("both"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	req := ask("first")
	req.Tools = callerTools("device")

	res := mustRun(t, s, "s", "k1", req)
	if len(res.Calls) != 1 || res.Calls[0].ID != "a" {
		t.Fatalf("k1 needs its caller: %+v", res)
	}
	k2 := goRun(t, s, "s", "k2", steer("second"))
	waiting(t, s, "s", "k2")
	if res := mustRun(t, s, "s", "k1", Request{}); len(res.Calls) != 1 {
		t.Fatalf("the input is no answer to the call: %+v", res)
	}
	k2.running(t)

	res = mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("a", "ok")}})
	wantEnd(t, res, types.ReplyCompleted, "both")
	if res := k2.wait(t); res.TakenBy != "k1" {
		t.Errorf("k1 takes the input when it goes on: %+v", res)
	}
	wantLines(t, m.prompts(), "user:first", "user:first | call:a | result:a=ok | user:second")
}

// The open run keeps its own tools: its caller could not run others.
func TestSteer_ToolsOfTheTakenRunAreNotUsed(t *testing.T) {
	m := newModel(use("a device"), say("both"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	req := ask("first")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	req = steer("second")
	req.Tools = callerTools("phone")
	k2 := goRun(t, s, "s", "k2", req)
	waiting(t, s, "s", "k2")
	mustRun(t, s, "s", "k1", Request{Results: []message.ToolResultBlock{result("a", "ok")}})
	if res := k2.wait(t); res.TakenBy != "k1" {
		t.Errorf("k2: %+v", res)
	}
	if want := [][]string{{"device"}, {"device"}}; !reflect.DeepEqual(m.tools, want) {
		t.Errorf("the model had the tools %v", m.tools)
	}
}

func TestSteer_AnotherAgentDoesNotTakeIt(t *testing.T) {
	g := newGate()
	m := newModel(use("a look").at(g), say("one"))
	other := newModel(say("two"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	b := newAgent(other)
	b.Name = "other"
	s := newServer(t, NewMemoryStore(), a, b)

	k1 := goRun(t, s, "s", "k1", ask("first"))
	reached(t, g)
	req := steer("second")
	req.Agent = "other"
	k2 := goRun(t, s, "s", "k2", req)
	waiting(t, s, "s", "k2")
	close(g.open)

	wantEnd(t, k1.wait(t), types.ReplyCompleted, "one")
	res := k2.wait(t)
	wantEnd(t, res, types.ReplyCompleted, "two")
	if res.TakenBy != "" {
		t.Errorf("k2 names another agent: %+v", res)
	}
	wantLines(t, m.prompts(), "user:first", "user:first | call:a | result:a=look()")
}

// Input that comes in at the very moment in which the open run ends is taken
// or runs by itself, whatever wins.
func TestSteer_RaceWithTheEnd(t *testing.T) {
	for range 200 {
		m := &racingModel{}
		s := newServer(t, NewMemoryStore(), newAgent(m))
		k1 := goRun(t, s, "s", "k1", ask("first"))
		k2 := goRun(t, s, "s", "k2", steer("second"))
		k3 := goRun(t, s, "s", "k3", steer("third"))
		runs := map[string]*Response{"k1": k1.wait(t), "k2": k2.wait(t), "k3": k3.wait(t)}
		seen := map[string]int{}
		for _, r := range runs {
			if r.End != types.ReplyCompleted {
				t.Fatalf("%+v", r)
			}
			if by := r.TakenBy; by != "" && (runs[by] == nil || runs[by].TakenBy != "") {
				t.Fatalf("taken by %q, which did not answer", by)
			}
		}
		for _, e := range mustLog(t, s, "s", LogQuery{Kinds: []string{KindInput}}) {
			seen[render([]*message.Msg{e.Msg})]++
		}
		st, err := s.read(context.Background(), "s")
		if err != nil {
			t.Fatal(err)
		}
		inputs := 0
		for _, msg := range st.conversation(uint64(len(st.recs)), "") {
			if msg.Role == message.RoleUser {
				inputs++
			}
		}
		if len(seen) != 3 || inputs != 3 {
			t.Fatalf("%d inputs in the log, %d in the conversation", len(seen), inputs)
		}
	}
}
