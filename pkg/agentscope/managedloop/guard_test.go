package managedloop

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// The access tests of section 10 of issue #337.

type callerKey struct{}

// as signs a caller in.
func as(t *testing.T, name string) context.Context {
	return context.WithValue(testCtx(t), callerKey{}, name)
}

// ownNames is the rule of these tests: a caller may use the sessions whose
// names start with its own.
var ownNames = Access{
	Caller: func(ctx context.Context) (string, bool) {
		name, ok := ctx.Value(callerKey{}).(string)
		return name, ok
	},
	MayUse: func(_ context.Context, caller, session string) (bool, error) {
		return strings.HasPrefix(session, caller+"/"), nil
	},
}

func newGuard(t *testing.T, s *Server) ManagedLoop {
	t.Helper()
	g, err := Guard(s, ownNames)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// everyCall makes each call of the interface once, for a session, run and link
// that the caller knows.
func everyCall(ctx context.Context, l ManagedLoop, session, run, uri string) map[string]error {
	errs := map[string]error{}
	_, errs["Run"] = l.Run(ctx, session, run, ask("let me in"))
	_, errs["Run with a new key"] = l.Run(ctx, session, "new", steer("let me in"))
	errs["Stop"] = l.Stop(ctx, session, run)
	errs["Stop with a new key"] = l.Stop(ctx, session, "new")
	_, errs["Summarize"] = l.Summarize(ctx, session, run, "tell me", 100)
	_, errs["Log"] = l.Log(ctx, session, LogQuery{})
	_, errs["Open"] = l.Open(ctx, session, uri)
	return errs
}

func allLines(t *testing.T, s *Server, session string) [][]byte {
	t.Helper()
	ls, err := s.store.Read(context.Background(), session, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

func TestGuard_RefusesEveryCallOfOthers(t *testing.T) {
	long := strings.Repeat("long ", 10_000)
	callers := map[string]struct {
		ctx  func(t *testing.T) context.Context
		want error
	}{
		"not signed in": {ctx: testCtx, want: ErrNotSignedIn},
		"an outsider":   {ctx: func(t *testing.T) context.Context { return as(t, "eve") }, want: ErrNotAllowed},
	}
	for name, caller := range callers {
		t.Run(name, func(t *testing.T) {
			g := newGate()
			s := newServer(t, NewMemoryStore(), newAgent(newModel(say(long), say("still here").at(g))))
			l := newGuard(t, s)
			first, err := l.Run(as(t, "ann"), "ann/1", "k1", ask("hello"))
			if err != nil {
				t.Fatal(err)
			}
			if len(first.Links) != 1 {
				t.Fatalf("no link: %+v", first)
			}
			uri := first.Links[0].URI

			// One run has ended and one is open.
			ctx, cancel := context.WithCancel(as(t, "ann"))
			defer cancel()
			done := make(chan *Response, 1)
			go func() {
				res, _ := l.Run(ctx, "ann/1", "k2", ask("go on"))
				done <- res
			}()
			reached(t, g)

			before := allLines(t, s, "ann/1")
			for _, run := range []string{"k1", "k2"} {
				for call, err := range everyCall(caller.ctx(t), l, "ann/1", run, uri) {
					if !errors.Is(err, caller.want) {
						t.Errorf("%s(%s): got %v, want %v", call, run, err, caller.want)
					}
				}
			}
			for call, err := range everyCall(caller.ctx(t), l, "ann/none", "k1", uri) {
				if !errors.Is(err, caller.want) {
					t.Errorf("%s, no such session: got %v, want %v", call, err, caller.want)
				}
			}
			if !reflect.DeepEqual(before, allLines(t, s, "ann/1")) {
				t.Error("the log has changed")
			}
			if len(allLines(t, s, "ann/none")) != 0 {
				t.Error("a refused call created a session")
			}

			// The open run goes on, and its caller can still do everything.
			close(g.open)
			res := <-done
			if res == nil || res.End != types.ReplyCompleted || res.Text != "still here" {
				t.Errorf("the open run: %+v", res)
			}
			if text := openAll(t, l, as(t, "ann"), "ann/1", uri); text != long {
				t.Error("the owner cannot open the link")
			}
		})
	}
}

func openAll(t *testing.T, l ManagedLoop, ctx context.Context, session, uri string) string { //nolint:revive // t comes first in a helper
	t.Helper()
	r, err := l.Open(ctx, session, uri)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestGuard_FromNeedsAccess(t *testing.T) {
	m := newModel(say("a secret"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	l := newGuard(t, s)
	if _, err := l.Run(as(t, "ann"), "ann/1", "k1", ask("hello")); err != nil {
		t.Fatal(err)
	}
	req := ask("what did they say?")
	for _, from := range []string{"ann/1", "ann/none"} {
		req.From = from
		if _, err := l.Run(as(t, "eve"), "eve/1", "k1", req); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("From %s: %v", from, err)
		}
	}
	if len(allLines(t, s, "eve/1")) != 0 {
		t.Error("the refused run created the session")
	}
	if n := len(m.prompts()); n != 1 {
		t.Errorf("the model was asked %d times", n)
	}
	if _, err := l.Log(as(t, "eve"), "eve/1", LogQuery{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no session: %v", err)
	}
}

// Ann's session has started a background session, and that one another one.
// Its name does not tell whose it is: only From does.
func TestGuard_BackgroundSessions(t *testing.T) {
	long := strings.Repeat("long ", 10_000)
	del := echo("delete")
	m := newModel(
		say("main"),
		say("summary of main"), say(long),
		say("summary of bg"), use("a delete x"), say("deleted"),
	)
	a := newAgent(m)
	a.Tools = tools(del) // without a rule, each call needs an approval
	s := newServer(t, NewMemoryStore(), a)
	l := newGuard(t, s)
	ann, eve := as(t, "ann"), as(t, "eve")

	must := func(session string, req Request) *Response { //nolint:gocritic // as the interface
		t.Helper()
		res, err := l.Run(ann, session, "k1", req)
		if err != nil {
			t.Fatalf("Run in %s: %v", session, err)
		}
		return res
	}
	must("ann/1", ask("hello"))
	req := ask("in the background")
	req.From = "ann/1"
	uri := must("ann/bg", req).Links[0].URI
	req.From = "ann/bg"
	waits := must("ann/bg2", req)
	if len(waits.Asks) != 1 {
		t.Fatalf("no question: %+v", waits)
	}

	// Now the host knows only the first session. The others are Ann's because
	// they started from it.
	strict, err := Guard(s, Access{Caller: ownNames.Caller, MayUse: func(_ context.Context, caller, session string) (bool, error) {
		return caller == "ann" && session == "ann/1", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"ann/bg", "ann/bg2"} {
		if log, err := strict.Log(ann, session, LogQuery{}); err != nil || len(log) == 0 {
			t.Errorf("Log of %s: %d entries, %v", session, len(log), err)
		}
	}
	if text := openAll(t, strict, ann, "ann/bg", uri); text != long {
		t.Error("the link of the background session")
	}

	answer := Request{Confirm: []event.ConfirmResult{{Confirmed: true, ToolCall: waits.Asks[0]}}}
	before := allLines(t, s, "ann/bg2")
	if _, err := strict.Run(eve, "ann/bg2", "k1", answer); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("the outsider's answer: %v", err)
	}
	if !reflect.DeepEqual(before, allLines(t, s, "ann/bg2")) || len(del.ran()) != 0 {
		t.Error("the outsider's answer had an effect")
	}
	if res, err := strict.Run(ann, "ann/bg2", "k1", Request{}); err != nil || len(res.Asks) != 1 {
		t.Errorf("the question is still open: %+v, %v", res, err)
	}
	res, err := strict.Run(ann, "ann/bg2", "k1", answer)
	if err != nil {
		t.Fatal(err)
	}
	wantEnd(t, res, types.ReplyCompleted, "deleted")
	if got := del.ran(); len(got) != 1 || got[0] != "x" {
		t.Errorf("the approved call: %v", got)
	}
}

func TestGuard_OpenRefusesALinkOfAnotherSession(t *testing.T) {
	long := strings.Repeat("long ", 10_000)
	s := newServer(t, NewMemoryStore(), newAgent(newModel(say(long), say(long))))
	l := newGuard(t, s)
	links := map[string]string{}
	for _, session := range []string{"ann/1", "eve/1"} {
		name, _, _ := strings.Cut(session, "/")
		res, err := l.Run(as(t, name), session, "k1", ask("hello"))
		if err != nil {
			t.Fatal(err)
		}
		links[session] = res.Links[0].URI
	}
	if _, err := l.Open(as(t, "eve"), "eve/1", links["ann/1"]); !errors.Is(err, ErrNotFound) {
		t.Errorf("a link of another session: %v", err)
	}
	if _, err := l.Open(as(t, "eve"), "ann/1", links["eve/1"]); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("another session: %v", err)
	}
	if openAll(t, l, as(t, "eve"), "eve/1", links["eve/1"]) != long {
		t.Error("the own link")
	}
}

// A session that did not exist when its caller was checked can start from
// another one before the call gets to it. Then the caller is checked again.
func TestGuard_SessionStartsMeanwhile(t *testing.T) {
	calls := map[string]func(ctx context.Context, l ManagedLoop) error{
		"Log": func(ctx context.Context, l ManagedLoop) error { _, err := l.Log(ctx, "shared", LogQuery{}); return err },
		"Run": func(ctx context.Context, l ManagedLoop) error {
			_, err := l.Run(ctx, "shared", "k2", ask("hi"))
			return err
		},
		"Stop": func(ctx context.Context, l ManagedLoop) error { return l.Stop(ctx, "shared", "k2") },
		"Summarize": func(ctx context.Context, l ManagedLoop) error {
			_, err := l.Summarize(ctx, "shared", "k1", "?", 0)
			return err
		},
		"Open": func(ctx context.Context, l ManagedLoop) error {
			_, err := l.Open(ctx, "shared", linkURI("shared", 3, 0))
			return err
		},
	}
	calls["From"] = func(ctx context.Context, l ManagedLoop) error {
		req := ask("hi")
		req.From = "shared"
		_, err := l.Run(ctx, "mine", "k1", req)
		return err
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, NewMemoryStore(), newAgent(newModel(say("main"), say("summary"), say("bg"))))
			mustRun(t, s, "root", "k1", ask("hello"))
			checked := []string{}
			lines := 0
			l, err := Guard(s, Access{
				Caller: func(context.Context) (string, bool) { return "eve", true },
				MayUse: func(_ context.Context, _, session string) (bool, error) {
					if session == "mine" {
						return true, nil
					}
					checked = append(checked, session)
					if len(checked) == 1 {
						req := ask("in the background")
						req.From = "root"
						mustRun(t, s, "shared", "k1", req)
						lines = len(allLines(t, s, "shared"))
					}
					return session == "shared", nil // but not "root"
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := call(testCtx(t), l); !errors.Is(err, ErrNotAllowed) {
				t.Errorf("got %v", err)
			}
			if !reflect.DeepEqual(checked, []string{"shared", "root"}) {
				t.Errorf("checked %v", checked)
			}
			if len(allLines(t, s, "shared")) != lines || len(allLines(t, s, "mine")) != 0 {
				t.Error("the refused call wrote to the log")
			}
		})
	}
}

// A refused caller does not take the session from the loop that works on it.
func TestGuard_RefusedCallerLeavesTheOwnerAlone(t *testing.T) {
	store := NewMemoryStore()
	g := newGate()
	other := newServer(t, store, newAgent(newModel(say("main"), say("summary"), say("bg").at(g))))
	mustRun(t, other, "root", "k1", ask("hello"))
	var open *pendingRun
	l, err := Guard(newServer(t, store, newAgent(newModel())), Access{
		Caller: func(context.Context) (string, bool) { return "eve", true },
		MayUse: func(_ context.Context, _, session string) (bool, error) {
			if open == nil {
				req := ask("in the background")
				req.From = "root"
				open = goRun(t, other, "shared", "k1", req)
				reached(t, g)
			}
			return session == "shared", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(testCtx(t), "shared", "k1"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("got %v", err)
	}
	close(g.open)
	wantEnd(t, open.wait(t), types.ReplyCompleted, "bg")
}

// Asking about a session before it has started gives nobody access later.
func TestGuard_AskedBeforeTheSessionStarts(t *testing.T) {
	s := newServer(t, NewMemoryStore(), newAgent(newModel(say("main"), say("summary"), say("bg"))))
	l, err := Guard(s, Access{
		Caller: func(context.Context) (string, bool) { return "eve", true },
		MayUse: func(_ context.Context, _, session string) (bool, error) { return session != "root", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Log(testCtx(t), "shared", LogQuery{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	mustStop(t, l, "shared", "k0")
	mustLog(t, l, "shared", LogQuery{}) // there is a log now, but the session has not started
	mustRun(t, s, "root", "k1", ask("hello"))
	req := ask("in the background")
	req.From = "root"
	mustRun(t, s, "shared", "k1", req)
	for name, err := range everyCall(testCtx(t), l, "shared", "k1", linkURI("shared", 3, 0)) {
		if !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// claimStore calls claiming right before a session is claimed.
type claimStore struct {
	*MemoryStore
	claiming func(session string)
}

func (c *claimStore) Claim(ctx context.Context, session string) (uint64, error) {
	c.claiming(session)
	return c.MemoryStore.Claim(ctx, session)
}

// The session can start elsewhere even between the last check and the claim.
func TestGuard_SessionStartsBeforeTheClaim(t *testing.T) {
	store := NewMemoryStore()
	other := newServer(t, store, newAgent(newModel(say("main"), say("summary"), say("bg"))))
	mustRun(t, other, "root", "k1", ask("hello"))
	started := false
	s := newServer(t, &claimStore{MemoryStore: store, claiming: func(session string) {
		if session != "shared" || started {
			return
		}
		started = true
		req := ask("in the background")
		req.From = "root"
		mustRun(t, other, "shared", "k1", req)
	}}, newAgent(newModel()))
	l, err := Guard(s, Access{
		Caller: func(context.Context) (string, bool) { return "eve", true },
		MayUse: func(_ context.Context, _, session string) (bool, error) { return session == "shared", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Run(testCtx(t), "shared", "k2", ask("hi")); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("got %v", err)
	}
	if log := lines(mustLog(t, other, "shared", LogQuery{Run: "k2"})); !started || len(log) != 0 {
		t.Errorf("the refused call wrote to the log: %v", log)
	}
}

// If the server cannot find out whose session it is, nobody gets in.
func TestGuard_StoreFails(t *testing.T) {
	store := &unreadableStore{MemoryStore: NewMemoryStore()}
	s := newServer(t, store, newAgent(newModel(say("main"), say("summary"), say("bg"))))
	mustRun(t, s, "root", "k1", ask("hello"))
	req := ask("in the background")
	req.From = "root"
	mustRun(t, s, "shared", "k1", req)
	l, err := Guard(s, Access{
		Caller: func(context.Context) (string, bool) { return "eve", true },
		MayUse: func(_ context.Context, _, session string) (bool, error) { return session == "shared", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Run", "Stop", "Summarize", "Log", "Open"} {
		store.fail = 1 // only the first read, which looks for the root
		var err error
		switch name {
		case "Run":
			_, err = l.Run(testCtx(t), "shared", "k1", Request{})
		case "Stop":
			err = l.Stop(testCtx(t), "shared", "k1")
		case "Summarize":
			_, err = l.Summarize(testCtx(t), "shared", "k1", "?", 0)
		case "Log":
			_, err = l.Log(testCtx(t), "shared", LogQuery{})
		case "Open":
			_, err = l.Open(testCtx(t), "shared", linkURI("shared", 2, 0))
		}
		if !errors.Is(err, errUnreadable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

type unreadableStore struct {
	*MemoryStore
	fail int
}

var errUnreadable = errors.New("cannot read")

func (u *unreadableStore) Read(ctx context.Context, session string, after uint64, limit int) ([][]byte, error) {
	if u.fail > 0 {
		u.fail--
		return nil, errUnreadable
	}
	return u.MemoryStore.Read(ctx, session, after, limit)
}

func TestGuard_ErrorOfTheHost(t *testing.T) {
	s := newServer(t, NewMemoryStore(), newAgent(newModel()))
	broken := errors.New("the directory is down")
	l, err := Guard(s, Access{
		Caller: func(context.Context) (string, bool) { return "ann", true },
		MayUse: func(context.Context, string, string) (bool, error) { return true, broken },
	})
	if err != nil {
		t.Fatal(err)
	}
	for call, err := range everyCall(testCtx(t), l, "s", "k1", "") {
		if !errors.Is(err, broken) {
			t.Errorf("%s: %v", call, err)
		}
	}
	if _, err := Guard(s, Access{}); err == nil {
		t.Error("Guard without rules")
	}
}
