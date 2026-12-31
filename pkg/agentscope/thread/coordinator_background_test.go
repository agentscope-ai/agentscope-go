package thread

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// This file tests Descriptor.BackgroundOnly: the participant runs assigned
// tasks and nothing else, whatever a router, a model or an older log says.

// backgroundParts returns an edge, a cloud and a second cloud participant
// that only runs background tasks.
func backgroundParts() (edge, cloud, worker *fakePart) {
	edge, cloud = edgeCloud()
	worker = newFakePart("worker", ZoneCloud)
	worker.desc.BackgroundOnly = true
	return edge, cloud, worker
}

func noActivations(t *testing.T, parts ...*fakePart) {
	t.Helper()
	for _, p := range parts {
		if acts := p.activations(); len(acts) != 0 {
			t.Fatalf("%s ran %+v", p.desc.Name, acts)
		}
	}
}

func onlyActivation(t *testing.T, p *fakePart) Activation {
	t.Helper()
	acts := p.activations()
	if len(acts) != 1 {
		t.Fatalf("%s ran %d activations, want 1", p.desc.Name, len(acts))
	}
	return acts[0]
}

func TestNewCoordinatorNeedsAForegroundParticipant(t *testing.T) {
	_, cloud, worker := backgroundParts()
	cfg := Config{Store: NewMemoryStore(), Participants: []Participant{worker}}
	if _, err := NewCoordinator(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "every participant is BackgroundOnly") {
		t.Fatalf("NewCoordinator = %v", err)
	}
	cfg.Participants = append(cfg.Participants, cloud)
	c, err := NewCoordinator(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// TestBackgroundOnlyIsNeverRouted: neither the default rule nor a router
// makes the participant the owner, even listed first or named by the router.
func TestBackgroundOnlyIsNeverRouted(t *testing.T) {
	t.Run("default rule", func(t *testing.T) {
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, nil, nil, worker, cloud, edge)
		env.say("hello")
		env.idle()
		if owner, _ := env.c.Owner(); owner != "cloud" {
			t.Fatalf("owner = %q", owner)
		}
		noActivations(t, worker)
	})
	t.Run("only it is available", func(t *testing.T) {
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, nil, func(cfg *Config) {
			cfg.Available = func(name string) bool { return name == "worker" }
		}, worker, cloud, edge)
		env.say("hello")
		env.idle()
		if got := kindsOf(env.log()); !reflect.DeepEqual(got, []string{"user_input", "marker:no_owner"}) {
			t.Fatalf("log = %v", got)
		}
		noActivations(t, worker, cloud, edge)
	})
	t.Run("router", func(t *testing.T) {
		edge, cloud, worker := backgroundParts()
		r := &fakeRouter{fn: func(context.Context, *RouteRequest) (RouteDecision, error) {
			return RouteDecision{Target: "worker", Source: RouteRule}, nil
		}}
		env := newCoEnv(t, nil, func(cfg *Config) { cfg.Router = r }, worker, cloud, edge)
		env.say("hello")
		env.idle()
		reqs := r.requests()
		if len(reqs) != 1 || len(reqs[0].Participants) != 2 || slices.ContainsFunc(reqs[0].Participants, func(p RouteCandidate) bool { //nolint:gocritic // slices passes elements by value
			return p.Descriptor.Name == "worker"
		}) {
			t.Fatalf("the router saw %+v", reqs)
		}
		if owner, _ := env.c.Owner(); owner != "cloud" {
			t.Fatalf("owner = %q", owner)
		}
		noActivations(t, worker)
	})
}

// TestBackgroundOnlyCannotBeNamed: a query that names the participant ends
// with ErrNotAllowed. The router is not asked, because it does not see the
// participant and would send the query elsewhere.
func TestBackgroundOnlyCannotBeNamed(t *testing.T) {
	for _, routed := range []bool{false, true} {
		edge, cloud, worker := backgroundParts()
		r := cloudRouter()
		env := newCoEnv(t, nil, func(cfg *Config) {
			if routed {
				cfg.Router = r
			}
		}, edge, cloud, worker)
		env.submit(Query{Text: "worker, do this", Explicit: "worker"})
		env.idle()
		log := env.log()
		if got := kindsOf(log); !reflect.DeepEqual(got, []string{"user_input", "marker:no_owner"}) ||
			!strings.Contains(log[1].Marker.Detail, ErrNotAllowed.Error()) || !strings.Contains(log[1].Marker.Detail, "only runs background tasks") {
			t.Fatalf("routed %v: log = %+v", routed, log)
		}
		if n := len(r.requests()); n != 0 {
			t.Fatalf("the router was asked %d times", n)
		}
		noActivations(t, edge, cloud, worker)
	}
	// The error itself wraps ErrNotAllowed.
	_, cloud, worker := backgroundParts()
	env := newCoEnv(t, nil, nil, cloud, worker)
	if _, err := env.c.route(context.Background(), &RouteRequest{Explicit: "worker"}, map[string]bool{"cloud": true, "worker": true}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("route = %v", err)
	}
}

// TestBackgroundOnlyNamedWhileAReplyRuns: a query that names the participant
// while another one replies steers that reply. Only when the reply ends
// without taking it is the query routed, and then refused.
func TestBackgroundOnlyNamedWhileAReplyRuns(t *testing.T) {
	for _, taken := range []bool{true, false} {
		edge, cloud, worker := backgroundParts()
		cloud.started = make(chan Activation, 1)
		release := make(chan struct{})
		cloud.push(gate(release, func(r *fakeRun) *ActivationEnd {
			if taken {
				r.pending()
			}
			return r.reply("done")
		}))
		env := newCoEnv(t, nil, nil, cloud, edge, worker)
		first := env.say("plan my trip")
		waitStarted(t, cloud)
		named := env.submit(Query{Text: "worker, book the hotel", Explicit: "worker"})
		close(release)
		env.idle()
		log := env.log()
		want, steered := []string{"user_input", "owner_change", "user_input", "reply"}, []uint64{named}
		if !taken {
			want, steered = append(want, "marker:no_owner"), nil
		}
		if got := kindsOf(log); !reflect.DeepEqual(got, want) {
			t.Fatalf("taken %v: log = %v", taken, got)
		}
		if rep := log[3]; rep.BasedOn != first || !slices.Equal(rep.Steered, steered) {
			t.Fatalf("taken %v: reply = %+v", taken, rep)
		}
		if !taken && (log[4].BasedOn != named || !strings.Contains(log[4].Marker.Detail, ErrNotAllowed.Error())) {
			t.Fatalf("marker = %+v", log[4])
		}
		onlyActivation(t, cloud)
		noActivations(t, worker, edge)
	}
}

// TestBackgroundOnlyTakesNoFailover: a failed owner's request goes to the
// next participant that may own it, or to nobody.
func TestBackgroundOnlyTakesNoFailover(t *testing.T) {
	fail := func(*fakeRun) *ActivationEnd { return &ActivationEnd{Err: errors.New("boom")} }
	t.Run("another participant is left", func(t *testing.T) {
		edge, cloud, worker := backgroundParts()
		cloud.push(fail)
		env := newCoEnv(t, nil, nil, cloud, worker, edge)
		env.say("hello")
		env.idle()
		if owner, _ := env.c.Owner(); owner != "edge" {
			t.Fatalf("owner = %q", owner)
		}
		onlyActivation(t, edge)
		noActivations(t, worker)
	})
	t.Run("nobody else is available", func(t *testing.T) {
		edge, cloud, worker := backgroundParts()
		cloud.push(fail)
		env := newCoEnv(t, nil, func(cfg *Config) {
			cfg.Available = func(name string) bool { return name != "edge" }
		}, cloud, worker, edge)
		env.say("hello")
		env.idle()
		if m := findEntries(env.log(), KindMarker, MarkerNoOwner); len(m) != 1 {
			t.Fatalf("log = %v", kindsOf(env.log()))
		}
		if owner, _ := env.c.Owner(); owner != "cloud" {
			t.Fatalf("owner = %q", owner)
		}
		noActivations(t, worker, edge)
	})
}

// TestBackgroundOnlyRefusesTransfer: the transfer writes nothing, and the
// caller keeps the foreground and answers.
func TestBackgroundOnlyRefusesTransfer(t *testing.T) {
	edge, cloud, worker := backgroundParts()
	var env *coEnv
	cloud.push(func(r *fakeRun) *ActivationEnd {
		r.say("Let me hand this over. ")
		before := env.log()
		owner, epoch := env.c.Owner()
		_, err := r.transfer("worker")
		if err == nil || !strings.Contains(err.Error(), "worker only runs background tasks") {
			t.Errorf("Transfer = %v", err)
		}
		if after := env.log(); !reflect.DeepEqual(before, after) {
			t.Errorf("the refused transfer wrote %v", kindsOf(after[len(before):]))
		}
		if o, e := env.c.Owner(); o != owner || e != epoch {
			t.Errorf("the owner moved from %s/%d to %s/%d", owner, epoch, o, e)
		}
		return r.reply("I answer it myself.")
	})
	env = newCoEnv(t, nil, nil, cloud, edge, worker)
	env.say("hello")
	env.idle()
	replies := findEntries(env.log(), KindReply, "")
	if len(replies) != 1 || replies[0].Origin.Participant != "cloud" || replies[0].Text() != "Let me hand this over. I answer it myself." {
		t.Fatalf("replies = %+v", replies)
	}
	noActivations(t, worker, edge)
}

// TestBackgroundOnlyRunsTasksBesideTheForeground: a task runs on the
// participant while its assigner answers the next query, and its report
// reaches the assigner.
func TestBackgroundOnlyRunsTasksBesideTheForeground(t *testing.T) {
	edge, cloud, worker := backgroundParts()
	release := make(chan struct{})
	worker.started = make(chan Activation, 1)
	worker.push(gate(release, replyWith("the report is written")))
	cloud.push(func(r *fakeRun) *ActivationEnd {
		if _, _, err := r.assign("worker", "write the report", true); err != nil {
			t.Errorf("Assign: %v", err)
		}
		return r.reply("I started it.")
	}, replyWith("It is noon."), replyWith("The report is ready."))
	cloud.started = make(chan Activation, 3)
	env := newCoEnv(t, nil, nil, cloud, edge, worker)
	env.say("write a report")
	waitStarted(t, cloud)
	if a := waitStarted(t, worker); a.Foreground || a.Trigger.Kind != KindAssign {
		t.Fatalf("worker activation = %+v", a)
	}
	// The worker is still busy; the cloud answers the next query anyway.
	env.say("what time is it?")
	if a := waitStarted(t, cloud); a.Input != "what time is it?" {
		t.Fatalf("second cloud activation = %+v", a)
	}
	close(release)
	env.idle()
	if a := waitStarted(t, cloud); a.Trigger.Kind != KindReport || !strings.Contains(a.Input, "the report is written") {
		t.Fatalf("the report did not wake the cloud: %+v", a)
	}
	if owner, _ := env.c.Owner(); owner != "cloud" {
		t.Fatalf("owner = %q", owner)
	}
	onlyActivation(t, worker)
}

// TestBackgroundOnlyOwnerInTheLog: an older log names the participant as the
// owner because its descriptor changed since.
func TestBackgroundOnlyOwnerInTheLog(t *testing.T) {
	toWorker := func() Entry {
		oc := ownerChange("", "worker")
		oc.BasedOn = 1
		return oc
	}
	restarted := func(leaf uint64) Entry {
		mk := markerEntry(MarkerRestarted, leaf, "restarted")
		mk.DedupKey = restartPrefix + strconv.FormatUint(leaf, 10)
		return mk
	}
	t.Run("open request", func(t *testing.T) {
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("book the hotel"))
		mustAppend(t, store, &Guard{}, toWorker())
		mustAppend(t, store, nil, Entry{Kind: KindProgress, Origin: Origin{Participant: "worker"}, BasedOn: 1, Run: "a-1",
			Content: textBlocks("1. [in_progress] book it")})
		edge, cloud, worker := backgroundParts()
		r := cloudRouter()
		env := newCoEnv(t, store, func(cfg *Config) {
			cfg.Router = r
			cfg.RecoveryNote = "out of memory"
		}, worker, edge, cloud)
		env.idle()
		log := env.log()
		if got := kindsOf(log[3:]); !reflect.DeepEqual(got, []string{"marker:restarted", "owner_change", "reply"}) || log[3].DedupKey != "requeue:1:1" {
			t.Fatalf("recovery wrote %v", got)
		}
		if oc := log[4].Owner; oc.From != "worker" || oc.To != "cloud" {
			t.Fatalf("owner change = %+v", oc)
		}
		// The router sees neither the participant nor its ownership.
		if reqs := r.requests(); len(reqs) != 1 || reqs[0].Owner != "" || len(reqs[0].Participants) != 2 {
			t.Fatalf("the router saw %+v", reqs)
		}
		// The new owner is told that the request may be half done.
		want := `[The session restarted before the user's request #1 "book the hotel" was answered, and worker may have worked on it (host: out of memory). ` +
			"Work done before the restart may or may not have taken effect: check the actual state before you redo anything. " +
			"The latest progress is #3. You answer it now.]\nbook the hotel"
		if a := onlyActivation(t, cloud); a.Input != want {
			t.Fatalf("input = %q\nwant    %q", a.Input, want)
		}
		noActivations(t, worker, edge)
	})
	t.Run("open request behind a newer one", func(t *testing.T) {
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("book the hotel"))
		mustAppend(t, store, &Guard{}, toWorker())
		mustAppend(t, store, nil, failedWith(1, "a-1"), userInput("and a taxi"))
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, store, nil, cloud, edge, worker)
		env.idle()
		a := onlyActivation(t, cloud)
		if a.Trigger.Seq != 4 || !strings.HasPrefix(a.Input, `[The session restarted before the user's messages #1 "book the hotel", #4 "and a taxi" were answered, and worker may have worked on them. `) ||
			!strings.Contains(a.Input, "A failure before it is recorded in #3") || !strings.HasSuffix(a.Input, "]\nand a taxi") {
			t.Fatalf("activation = %+v", a)
		}
		if replies := findEntries(env.log(), KindReply, ""); len(replies) != 1 || !slices.Equal(replies[0].Steered, []uint64{1}) {
			t.Fatalf("replies = %+v", replies)
		}
		noActivations(t, worker, edge)
	})
	t.Run("two open requests", func(t *testing.T) {
		// The log does not say which of the two was running, so the warning
		// names both.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("hello"))
		mustAppend(t, store, &Guard{}, toWorker())
		rep := replyFrom("worker", "hi")
		rep.BasedOn = 1
		mustAppend(t, store, &Guard{Owner: "worker", Epoch: 1}, rep)
		mustAppend(t, store, nil, userInput("pay the invoice"), userInput("and tell me the time"))
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, store, nil, cloud, edge, worker)
		env.idle()
		want := `[The session restarted before the user's messages #4 "pay the invoice", #5 "and tell me the time" were answered, and worker may have worked on them. ` +
			"Work done before the restart may or may not have taken effect: check the actual state before you redo anything. " +
			"You answer them now.]\nand tell me the time"
		if a := onlyActivation(t, cloud); a.Input != want {
			t.Fatalf("input = %q\nwant    %q", a.Input, want)
		}
		if replies := findEntries(env.log(), KindReply, ""); len(replies) != 2 || !slices.Equal(replies[1].Steered, []uint64{4}) {
			t.Fatalf("replies = %+v", replies)
		}
		noActivations(t, worker, edge)
	})
	t.Run("nobody is available at first", func(t *testing.T) {
		// The request waits for the next query, and the warning waits with it.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("book the hotel"))
		mustAppend(t, store, &Guard{}, toWorker())
		edge, cloud, worker := backgroundParts()
		var up atomic.Bool
		env := newCoEnv(t, store, func(cfg *Config) {
			cfg.Available = func(name string) bool { return name == "worker" || up.Load() }
		}, cloud, edge, worker)
		env.idle()
		noActivations(t, worker, cloud, edge)
		up.Store(true)
		env.say("hello?")
		env.idle()
		a := onlyActivation(t, cloud)
		if !strings.HasPrefix(a.Input, `[The session restarted before the user's request #1 "book the hotel" was answered, and worker may have worked on it. `) ||
			!strings.HasSuffix(a.Input, "]\nhello?") {
			t.Fatalf("input = %q", a.Input)
		}
		noActivations(t, worker, edge)
	})
	t.Run("request parked after repeated restarts", func(t *testing.T) {
		// The request waits for the next query, and the warning waits with it.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("book the hotel"))
		mustAppend(t, store, &Guard{}, toWorker())
		mustAppend(t, store, nil, restarted(1), restarted(3))
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, store, func(cfg *Config) { cfg.RecoveryNote = "out of memory" }, cloud, edge, worker)
		env.idle()
		if got := kindsOf(env.log()[4:]); !reflect.DeepEqual(got, []string{"marker:recovered"}) {
			t.Fatalf("recovery wrote %v", got)
		}
		noActivations(t, worker, cloud, edge)
		env.say("hello?")
		env.idle()
		want := `[The session restarted before the user's request #1 "book the hotel" was answered, and worker may have worked on it (host: out of memory). ` +
			"Work done before the restart may or may not have taken effect: check the actual state before you redo anything. " +
			"You answer it now.]\nhello?"
		if a := onlyActivation(t, cloud); a.Input != want {
			t.Fatalf("input = %q\nwant    %q", a.Input, want)
		}
		noActivations(t, worker, edge)
	})
	t.Run("parked request behind an open one", func(t *testing.T) {
		// The run of the open request takes the parked one too, and its import
		// ends before the recovered marker, so the warning must be in its input.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("book the hotel"))
		mustAppend(t, store, &Guard{}, toWorker())
		mustAppend(t, store, nil, restarted(1), restarted(3), userInput("and a taxi"))
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, store, nil, cloud, edge, worker)
		env.idle()
		a := onlyActivation(t, cloud)
		for _, want := range []string{
			`the user's request #1 "book the hotel" was answered, and worker may have worked on it`,
			`the user's request #5 "and a taxi" was answered, and worker may have worked on it`,
		} {
			if !strings.Contains(a.Input, want) {
				t.Fatalf("input %q lacks %q", a.Input, want)
			}
		}
		if a.Trigger.Seq != 5 || !strings.HasSuffix(a.Input, "]\nand a taxi") {
			t.Fatalf("activation = %+v", a)
		}
		if replies := findEntries(env.log(), KindReply, ""); len(replies) != 1 || !slices.Equal(replies[0].Steered, []uint64{1}) {
			t.Fatalf("replies = %+v", replies)
		}
		noActivations(t, worker, edge)
	})
	t.Run("parked request ahead of an open one", func(t *testing.T) {
		// The older request runs first, and its reply takes the parked one at
		// its next step: the warning comes with it.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("hello"))
		mustAppend(t, store, &Guard{}, toWorker())
		rep := replyFrom("worker", "hi")
		rep.BasedOn = 1
		mustAppend(t, store, &Guard{Owner: "worker", Epoch: 1}, rep)
		mustAppend(t, store, nil, userInput("and a taxi"), userInput("book the hotel"), restarted(5), restarted(6))
		edge, cloud, worker := backgroundParts()
		var got *Sync
		cloud.push(func(r *fakeRun) *ActivationEnd {
			got = r.pending()
			return r.reply("both answered")
		})
		env := newCoEnv(t, store, nil, cloud, edge, worker)
		env.idle()
		a := onlyActivation(t, cloud)
		if a.Trigger.Seq != 4 || !strings.HasPrefix(a.Input, `[The session restarted before the user's request #4 "and a taxi" was answered, and worker may have worked on it. `) {
			t.Fatalf("activation = %+v", a)
		}
		if got == nil || got.Cursor != 5 || !slices.Equal(syncTexts(got), []string{
			`[#5 user] [The session restarted before the user's request #5 "book the hotel" was answered, and worker may have worked on it. ` +
				"Work done before the restart may or may not have taken effect: check the actual state before you redo anything. " +
				"You answer it now.]\nbook the hotel",
		}) {
			t.Fatalf("pending = %+v %q", got, syncTexts(got))
		}
		if e := env.log()[4]; e.Text() != "book the hotel" {
			t.Fatalf("the log's input changed: %q", e.Text())
		}
		if replies := findEntries(env.log(), KindReply, ""); len(replies) != 2 || !slices.Equal(replies[1].Steered, []uint64{5}) {
			t.Fatalf("replies = %+v", replies)
		}
		noActivations(t, worker, edge)
	})
	t.Run("waiting report", func(t *testing.T) {
		// A report that would wake the idle owner wakes nobody, not even when
		// a refused query makes the Coordinator look at the owner's reports,
		// and the next query goes to another participant.
		store := NewMemoryStore(WithClock(fixedClock()))
		mustAppend(t, store, nil, userInput("hello"))
		mustAppend(t, store, &Guard{}, toWorker())
		rep := replyFrom("worker", "hi")
		rep.BasedOn = 1
		mustAppend(t, store, &Guard{Owner: "worker", Epoch: 1}, rep)
		mustAppend(t, store, nil, Entry{Kind: KindReport, Origin: Origin{Participant: "edge"}, To: []string{"worker"}, Notify: true,
			Content: textBlocks("the door is open")})
		edge, cloud, worker := backgroundParts()
		env := newCoEnv(t, store, nil, worker, cloud, edge)
		env.idle()
		if log := env.log(); len(log) != 4 {
			t.Fatalf("recovery wrote %v", kindsOf(log[4:]))
		}
		env.submit(Query{Text: "what did you find?", Explicit: "worker"})
		env.idle()
		if got := kindsOf(env.log()[4:]); !reflect.DeepEqual(got, []string{"user_input", "marker:no_owner"}) {
			t.Fatalf("the refused query wrote %v", got)
		}
		noActivations(t, worker, cloud, edge)
		env.say("anyone there?")
		env.idle()
		if owner, _ := env.c.Owner(); owner != "cloud" {
			t.Fatalf("owner = %q", owner)
		}
		if a := onlyActivation(t, cloud); a.Input != "anyone there?" {
			t.Fatalf("input = %q", a.Input)
		}
		noActivations(t, worker, edge)
	})
}

// TestBackgroundOnlyNeverStartsInTheForeground: should a caller ever choose
// the participant, startForegroundLocked refuses it. The request ends visibly
// with the input it took, and the input queued behind it still runs.
func TestBackgroundOnlyNeverStartsInTheForeground(t *testing.T) {
	edge, cloud, worker := backgroundParts()
	env := newCoEnv(t, nil, nil, cloud, edge, worker)
	c := env.c
	c.mu.Lock()
	stored := c.commitLocked("", []Entry{userInput("first"), userInput("second"), userInput("third")}, nil)
	c.queueInputLocked(&inputRec{entry: stored[2]})
	a := c.newActivationLocked(c.parts["worker"], actUser, &stored[1], true, 0)
	a.steered = []*inputRec{{entry: stored[0]}}
	c.startForegroundLocked(a)
	c.mu.Unlock()
	env.idle()
	if a.ctx.Err() == nil {
		t.Error("the refused activation was not canceled")
	}
	log := env.log()
	if got := kindsOf(log); !reflect.DeepEqual(got, []string{"user_input", "user_input", "user_input", "marker:no_owner", "owner_change", "reply"}) ||
		log[3].BasedOn != 2 || !slices.Equal(log[3].Steered, []uint64{1}) || !strings.Contains(log[3].Marker.Detail, "worker only runs background tasks") {
		t.Fatalf("log = %+v", log)
	}
	if a := onlyActivation(t, cloud); a.Input != "third" {
		t.Fatalf("input = %q", a.Input)
	}
	noActivations(t, worker, edge)
}

// TestRenderPeersBackgroundOnly: peers read that the participant only runs
// background tasks; the lines about the others do not change.
func TestRenderPeersBackgroundOnly(t *testing.T) {
	cloud := Descriptor{Name: "cloud", Zone: ZoneCloud, Window: 200000, Description: "Plans trips."}
	worker := Descriptor{Name: "worker", Zone: ZoneCloud, Window: 200000, Description: "Writes long reports.", BackgroundOnly: true}
	want := "Other participants in this session:\n" +
		"- cloud (zone cloud, window 200000 tokens): Plans trips.\n" +
		"- worker (zone cloud, window 200000 tokens, only runs background tasks): Writes long reports."
	if got := RenderPeers("edge", []Descriptor{worker, cloud}); got != want {
		t.Fatalf("RenderPeers\n got %q\nwant %q", got, want)
	}
	twin := worker
	twin.BackgroundOnly = false
	if RenderPeers("", []Descriptor{worker, twin}) != RenderPeers("", []Descriptor{twin, worker}) {
		t.Error("peers that differ only in BackgroundOnly render in input order")
	}
}
