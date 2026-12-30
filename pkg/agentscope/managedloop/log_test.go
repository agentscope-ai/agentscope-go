package managedloop

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

func TestLog_Queries(t *testing.T) {
	a := newAgent(newModel(use("a look x"), say("one"), say("two")))
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	s, err := NewServer(Config{Store: NewMemoryStore(), Agents: []Agent{a}, MaxEntries: 6})
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, s, "s", "k1", ask("first"))
	mustRun(t, s, "s", "k2", ask("second"))

	all := mustLog(t, s, "s", LogQuery{})
	wantLines(t, lines(all), "k1 input user:first", "k1 model call:a", "k1 start a", "k1 result a=look(x)",
		"k1 model assistant:one", "k1 end completed")
	for _, limit := range []int{7, -1} {
		if n := len(mustLog(t, s, "s", LogQuery{Limit: limit})); n != 6 {
			t.Errorf("limit %d: %d entries; the limit of the server always applies", limit, n)
		}
	}
	gaps := false
	for i := 1; i < len(all); i++ {
		if all[i].Seq <= all[i-1].Seq {
			t.Errorf("number %d comes after %d", all[i].Seq, all[i-1].Seq)
		}
		gaps = gaps || all[i].Seq > all[i-1].Seq+1
	}
	if !gaps {
		t.Error("the numbers have no gaps, so this test does not show that readers see none of the internal lines")
	}

	// Reading in parts gives the same entries, and an empty answer at the end.
	var got []LogEntry
	for q := (LogQuery{Limit: 1}); ; {
		part := mustLog(t, s, "s", q)
		if len(part) == 0 {
			break
		}
		got = append(got, part...)
		q.After = part[len(part)-1].Seq
	}
	if len(got) != 9 || !reflect.DeepEqual(got[:6], all) {
		t.Errorf("in parts: %v", lines(got))
	}
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{Run: "k2"})), "k2 input user:second", "k2 model assistant:two", "k2 end completed")
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{KindStart, KindEnd}})), "k1 start a", "k1 end completed", "k2 end completed")
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{Kinds: []string{lineRequest, lineSession}})))
	if _, err := s.Log(testCtx(t), "none", LogQuery{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no session: %v", err)
	}
}

func TestLog_ALongLogIsReadInPages(t *testing.T) {
	const runs = 300
	recs := []record{{Kind: lineSession, Root: "s"}}
	for i := range runs {
		key := fmt.Sprint("k", i)
		recs = append(recs, record{Kind: lineRun, Run: key},
			record{Kind: KindInput, Run: key, Msg: message.UserMsg("user", key)},
			record{Kind: KindEnd, Run: key, End: types.ReplyCompleted})
	}
	ls, err := encode(recs)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore()
	owner, err := store.Claim(testCtx(t), "s")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(testCtx(t), "s", owner, ls); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, store, newAgent(newModel()))
	ends := mustLog(t, s, "s", LogQuery{Kinds: []string{KindEnd}})
	if len(ls) < 3*logPage || len(ends) != runs || ends[runs-1].Run != fmt.Sprint("k", runs-1) {
		t.Errorf("%d ends in %d lines", len(ends), len(ls))
	}
	all := mustLog(t, s, "s", LogQuery{})
	rest := mustLog(t, s, "s", LogQuery{After: all[499].Seq})
	if len(all) != 2*runs || !reflect.DeepEqual(rest, all[500:]) {
		t.Errorf("%d entries, %d after number 500", len(all), len(rest))
	}
	if got := mustLog(t, s, "s", LogQuery{After: all[len(all)-1].Seq + 1000}); len(got) != 0 {
		t.Errorf("after the end: %v", lines(got))
	}
}

func TestLog_InputOfAWaitingRunIsThereAtOnce(t *testing.T) {
	g := newGate()
	s := newServer(t, NewMemoryStore(), newAgent(newModel(say("one").at(g), say("two"))))
	k1 := goRun(t, s, "s", "k1", ask("first"))
	reached(t, g)
	k2 := goRun(t, s, "s", "k2", ask("second"))
	waiting(t, s, "s", "k2")
	wantLines(t, lines(mustLog(t, s, "s", LogQuery{})), "k1 input user:first", "k2 input user:second")
	close(g.open)
	k1.wait(t)
	k2.wait(t)
}

func TestLinks(t *testing.T) {
	long := strings.Repeat("0123456789", 10) + "é" // a rune at the limit
	inputs := strings.Repeat("in", 100)
	look := newTool("look", func(_ context.Context, arg string) (*tool.ToolResponse, error) {
		return tool.NewTextResponse(arg + arg), nil
	})
	call := use("a look " + inputs)
	call.content = append([]message.ContentBlock{message.TextBlock{Type: "text", Text: long + long}}, call.content...)
	a := newAgent(newModel(call, say(long)))
	a.Tools, a.Permissions = tools(look), allow("look")
	s, err := NewServer(Config{Store: NewMemoryStore(), Agents: []Agent{a}, MaxContent: 101})
	if err != nil {
		t.Fatal(err)
	}
	res := mustRun(t, s, "s/1", "k1", ask("hello"))
	open := func(uri string) string { return openAll(t, s, testCtx(t), "s/1", uri) }

	short := long[:100]
	if len(res.Links) != 2 || !strings.HasPrefix(res.Text, short) || strings.Contains(res.Text, "é") || !strings.Contains(res.Text, "100 of 102 bytes") {
		t.Fatalf("the response: %+v", res)
	}
	if l := res.Links[0]; open(l.URI) != long+long || l.Size != int64(len(long+long)) || !strings.HasPrefix(long, strings.TrimSuffix(l.Summary, "…")) {
		t.Errorf("the first link: %+v", l)
	}
	if open(res.Links[1].URI) != long {
		t.Error("the second link")
	}

	log := mustLog(t, s, "s/1", LogQuery{Kinds: []string{KindModel, KindResult}})
	first := log[0]
	if len(first.Links) != 2 || first.Links[0] != res.Links[0] {
		t.Fatalf("the same content has the same link: %+v", first.Links)
	}
	if got := open(first.Links[1].URI); got != `{"arg":"`+inputs+`"}` {
		t.Errorf("the input of the tool: %s", got)
	}
	if out := log[1]; len(out.Links) != 1 || open(out.Links[0].URI) != inputs+inputs || out.Call != "a" {
		t.Errorf("the result of the tool: %+v", out)
	}

	seq := first.Seq
	for _, uri := range []string{
		"", "x", "managedloop:s%2F1", "managedloop:s%2F1/x/0", "managedloop:s%2F1/0/0", "managedloop:s%2F1/3/-1",
		"managedloop:s%2F1/3/x", "managedloop:%zz/3/0", "managedloop:s/1/3/0", linkURI("other", seq, 0),
		linkURI("s/1", 1, 0), linkURI("s/1", 1000, 0), linkURI("s/1", seq, 7),
	} {
		if _, err := s.Open(testCtx(t), "s/1", uri); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open(%q): %v", uri, err)
		}
	}
}

func TestSummarize(t *testing.T) {
	g := newGate()
	m := newModel(say("one"), use("a look").at(g), say("two"), say("the summary"), say("again"), say("last"))
	a := newAgent(m)
	a.Tools, a.Permissions = tools(echo("look")), allow("look")
	store := NewMemoryStore()
	s := newServer(t, store, a)
	mustRun(t, s, "s", "k1", ask("first"))
	k2 := goRun(t, s, "s", "k2", ask("second"))
	reached(t, g)
	k3 := goRun(t, s, "s", "k3", steer("third"))
	waiting(t, s, "s", "k3")
	for _, run := range []string{"k2", "k3"} {
		if _, err := s.Summarize(testCtx(t), "s", run, "sum up", 100); !errors.Is(err, ErrRunOpen) {
			t.Errorf("Summarize(%s) while it is open: %v", run, err)
		}
	}
	close(g.open)
	k2.wait(t)
	k3.wait(t)

	before := allLines(t, s, "s")
	summarize := func(run string) *Response {
		t.Helper()
		res, err := s.Summarize(testCtx(t), "s", run, "sum up", 100)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := summarize("k1")
	wantEnd(t, res, types.ReplyCompleted, "the summary")
	if res.Usage == nil || !res.UsageComplete {
		t.Errorf("usage: %+v", res)
	}
	summarize("k3") // k2 took its input, so this is the end of k2
	if !reflect.DeepEqual(before, allLines(t, s, "s")) {
		t.Error("Summarize changed the log")
	}
	prompts := m.prompts()
	if p := prompts[3]; !strings.HasPrefix(p, "user:first | assistant:one | ") || !strings.HasSuffix(p, "sum up") || strings.Contains(p, "second") {
		t.Errorf("up to the end of k1: %s", p)
	}
	if p := prompts[4]; !strings.Contains(p, "third | assistant:two | ") {
		t.Errorf("up to the end of k2: %s", p)
	}

	for name, call := range map[string]func() error{
		"no such run":     func() error { _, err := s.Summarize(testCtx(t), "s", "none", "x", 0); return err },
		"no such session": func() error { _, err := s.Summarize(testCtx(t), "none", "k1", "x", 0); return err },
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Summarize(testCtx(t), "s", "k1", "", 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("no prompt: %v", err)
	}
}

// A run that failed because of its tools does not keep others from starting
// where it ended.
func TestSummarize_AfterAToolNameClash(t *testing.T) {
	m := newModel(say("the summary"), say("bg"))
	a := newAgent(m)
	a.Tools = tools(echo("look"))
	s := newServer(t, NewMemoryStore(), a)
	req := ask("go")
	req.Tools = callerTools("look")
	if res := mustRun(t, s, "s", "k1", req); res.End != types.ReplyError {
		t.Fatalf("no clash: %+v", res)
	}
	req = ask("in the background")
	req.From = "s"
	wantEnd(t, mustRun(t, s, "bg", "k1", req), types.ReplyCompleted, "bg")
}

func TestSummarize_AfterStop(t *testing.T) {
	m := newModel(use("a device"), say("the summary"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	req := ask("go")
	req.Tools = callerTools("device")
	mustRun(t, s, "s", "k1", req)
	mustStop(t, s, "s", "k1", result("a", "moved"))
	if _, err := s.Summarize(testCtx(t), "s", "k1", "sum up", 0); err != nil {
		t.Fatal(err)
	}
	if p := m.prompts()[1]; !strings.HasPrefix(p, "user:go | call:a | result:a=moved | ") {
		t.Errorf("the prompt: %s", p)
	}
}

func TestFrom(t *testing.T) {
	g := newGate()
	write := echo("write")
	m := newModel(
		use("a write 1"), say("one"),
		say("not yet").at(g),
		say("what happened"), use("a write 2"), say("bg"),
	)
	a := newAgent(m)
	a.Tools = tools(write)
	s := newServer(t, NewMemoryStore(), a)
	res := mustRun(t, s, "main", "k1", ask("first"))
	res = mustRun(t, s, "main", "k1", Request{Confirm: []event.ConfirmResult{{
		Confirmed: true, ToolCall: res.Asks[0], Rules: res.Asks[0].SuggestedRules,
	}}})
	wantEnd(t, res, types.ReplyCompleted, "one")
	open := goRun(t, s, "main", "k2", ask("open run"))
	reached(t, g)
	mustStop(t, s, "main", "k3") // it had no turn, so it adds nothing to the conversation

	// The new session has a summary of the runs that have ended, and a copy of
	// the grants. It does not wait for the session that it started from.
	req := ask("in the background")
	req.From = "main"
	res = mustRun(t, s, "bg", "k1", req)
	wantEnd(t, res, types.ReplyCompleted, "bg")
	if got := write.ran(); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Errorf("ran %v", got)
	}
	open.running(t)
	close(g.open)
	open.wait(t)
	prompts := m.prompts()
	if p := prompts[3]; strings.Contains(p, "open run") || !strings.Contains(p, "assistant:one") {
		t.Errorf("the summary is made from: %s", p)
	}
	if !strings.Contains(prompts[3], "words") || m.limits[3] != nil {
		t.Error("a summary that hits a hard limit is lost, so only the prompt may limit it")
	}
	if p := prompts[4]; !strings.HasSuffix(p, "what happened | user:in the background") || strings.Contains(p, "first") {
		t.Errorf("the background agent sees: %s", p)
	}
	if res.Usage == nil || res.Usage.InputTokens != 30 {
		t.Errorf("the summary belongs to the usage of the first run: %+v", res.Usage)
	}
	log := mustLog(t, s, "bg", LogQuery{Kinds: []string{KindSummary}})
	if len(log) != 1 || log[0].Run != "k1" {
		t.Errorf("the summary in the log: %v", lines(log))
	}

	// From is ignored for a session that exists.
	m.answers = append(m.answers, say("more"))
	req.From = "none"
	wantEnd(t, mustRun(t, s, "bg", "k2", req), types.ReplyCompleted, "more")
	if _, err := s.Run(testCtx(t), "bg2", "k1", req); !errors.Is(err, ErrNotFound) {
		t.Errorf("From a session that does not exist: %v", err)
	}
	if len(allLines(t, s, "bg2")) != 0 {
		t.Error("the session was created")
	}
}

// A summary that fails is tried again, and a finished one is kept.
func TestFrom_TheSummaryIsAStepOfTheFirstRun(t *testing.T) {
	g := newGate()
	broken := errors.New("the provider is down")
	m := newModel(say("main"), &answer{err: broken}, say("the summary").at(g), say("bg"))
	s := newServer(t, NewMemoryStore(), newAgent(m))
	mustRun(t, s, "main", "k1", ask("hello"))
	req := ask("in the background")
	req.From = "main"
	if _, err := s.Run(testCtx(t), "bg", "k1", req); !errors.Is(err, broken) {
		t.Fatalf("got %v", err)
	}
	// A run that ends in main later does not change what the summary covers.
	other := newServer(t, s.store, newAgent(newModel(say("later"))))
	mustRun(t, other, "main", "k2", ask("news"))

	paused := goRun(t, s, "bg", "k1", Request{})
	reached(t, g)
	paused.cancel()
	<-paused.done
	close(g.open)
	idle(t, s, "bg")
	res := mustRun(t, s, "bg", "k1", Request{})
	wantEnd(t, res, types.ReplyCompleted, "bg")
	if res.UsageComplete {
		t.Error("nobody knows what the failed summary cost")
	}
	if p := m.prompts(); len(p) != 4 || p[2] != p[1] || strings.Contains(p[2], "news") {
		t.Errorf("prompts:\n%s", strings.Join(p, "\n"))
	}
	wantLines(t, lines(mustLog(t, s, "bg", LogQuery{})),
		"k1 input user:in the background", "k1 summary user:"+summaryStart+"the summary", "k1 model assistant:bg", "k1 end completed")
}

func TestFrom_ToolsKnowTheChain(t *testing.T) {
	g := newGate()
	var got []Session
	a := newAgent(newModel(say("main").at(g)))
	b := newAgent(newModel(say("bg"), say("summary"), say("bg2")))
	b.Name = "bg"
	b.Tools = func(_ context.Context, s Session) ([]tool.Tool, error) { got = append(got, s); return nil, nil }
	s := newServer(t, NewMemoryStore(), a, b)
	main := goRun(t, s, "main", "k1", ask("go"))
	reached(t, g)
	req := ask("go")
	req.Agent, req.From = "bg", "main" // no run has ended, so there is nothing to sum up
	mustRun(t, s, "bg", "k1", req)
	req.From = "bg"
	mustRun(t, s, "bg2", "k1", req)
	want := []Session{
		{ID: "bg", From: "main", Root: "main"},
		{ID: "bg", From: "main", Root: "main"}, // for the summary
		{ID: "bg2", From: "bg", Root: "main"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the tools are for %+v", got)
	}
	close(g.open)
	main.wait(t)
}
