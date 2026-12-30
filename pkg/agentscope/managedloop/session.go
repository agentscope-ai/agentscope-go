package managedloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// The results of calls that did not run, or that a stop, a crash or the end of
// the run left without one.
const (
	unknownResult = "The outcome of this tool call is unknown: the server stopped working while the tool ran. " +
		"It may or may not have taken effect. Check before you call it again."
	stoppedResult  = "The run ended while this tool ran. It may or may not have taken effect."
	notRunResult   = "This tool call did not run: the run ended first."
	refusedResult  = "Permission denied by user"
	noAnswerResult = "The run ended before the caller returned a result. The call may or may not have taken effect."
)

// session is a session that this server works on. It exists only while a call
// or a drive holds it.
type session struct {
	srv   *Server
	id    string
	holds int // guarded by srv.mu

	// gate is held by whoever loads the session, starts it, registers a run or
	// stops one. It may wait for the store, so it is not mu.
	gate chan struct{}

	mu      sync.Mutex
	st      *state // nil: not loaded, or given up after a failed write
	owner   uint64
	drive   *drive        // the run that is working; nil: none
	changed chan struct{} // closed and replaced on every change
}

// waiter is one Run call that waits.
type waiter struct{ err error }

func newSession(srv *Server, id string) *session {
	return &session{srv: srv, id: id, gate: make(chan struct{}, 1), changed: make(chan struct{})}
}

func (s *session) enter(ctx context.Context) error {
	select {
	case s.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) leave() { <-s.gate }

func (s *session) wakeLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// load claims and reads the session unless that is done and still valid. The
// caller holds the gate. After a failed write it first waits for the drive,
// whose tool may still run.
func (s *session) load(ctx context.Context) error {
	for {
		s.mu.Lock()
		if err := s.checkOwnerLocked(ctx); err != nil {
			s.mu.Unlock()
			return err
		}
		if s.st != nil {
			s.mu.Unlock()
			return nil
		}
		busy, changed := s.drive != nil, s.changed
		s.mu.Unlock()
		if !busy {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	owner, err := s.srv.store.Claim(ctx, s.id)
	if err != nil {
		return err
	}
	st, err := s.srv.read(ctx, s.id)
	if errors.Is(err, ErrNotFound) {
		st, err = newState(s.id), nil
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.st, s.owner = st, owner
	s.mu.Unlock()
	return nil
}

// checkOwnerLocked gives the session up if another loop has claimed it.
func (s *session) checkOwnerLocked(ctx context.Context) error {
	if s.st == nil {
		return nil
	}
	err := s.srv.store.Append(context.WithoutCancel(ctx), s.id, s.owner, nil)
	if errors.Is(err, ErrNotOwner) {
		s.giveUpLocked(fmt.Errorf("managedloop: session %q: %w", s.id, err))
		return nil
	}
	return err
}

// loadAllowed loads the session and asks allow again if the session started
// elsewhere after the caller was checked against root. It asks before it
// claims the session, so that a refused caller does not take it from another
// loop, and again for what it has read.
func (s *session) loadAllowed(ctx context.Context, root string, allow allowFunc) error {
	if err := s.srv.stillAllowed(ctx, s.id, root, allow); err != nil {
		return err
	}
	if err := s.load(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	now := root
	if s.st != nil {
		now = s.st.root
	}
	s.mu.Unlock()
	if allow != nil && now != root {
		return allow(ctx, now)
	}
	return nil
}

// appendLocked writes the records and applies them. A record takes effect only
// once it is in the store. When a write fails, nobody knows what the log
// holds, or another loop owns it: the session is given up, everyone who waits
// gets the error, and the next call reads the log again.
func (s *session) appendLocked(ctx context.Context, recs ...record) error {
	if s.st == nil {
		return errLost
	}
	lines, err := encode(recs)
	if err != nil {
		return err
	}
	// Apply what a restarted server would read. What cannot be read must not
	// get into the log.
	stored, err := decode(lines, uint64(len(s.st.recs)))
	if err != nil {
		return fmt.Errorf("%w: %w", err, ErrInvalid)
	}
	// Whoever caused the write may be gone by now. What happened still has to
	// be written.
	if err := s.srv.store.Append(context.WithoutCancel(ctx), s.id, s.owner, lines); err != nil {
		err = fmt.Errorf("managedloop: write to session %q: %w", s.id, err)
		s.giveUpLocked(err)
		return err
	}
	s.st.apply(stored...)
	s.wakeLocked()
	return nil
}

var errLost = errors.New("managedloop: the session has to be read again")

func (s *session) giveUpLocked(err error) {
	st := s.st
	s.st = nil
	for _, r := range st.order {
		failWaiters(r, err)
	}
	if s.drive != nil {
		s.drive.cutLocked(cutLost)
	}
	s.wakeLocked()
}

// failWaiters gives a Go error to everyone who waits for the run. The run
// itself stays open, and without a waiter it is paused.
func failWaiters(r *run, err error) {
	for w := range r.waiters {
		w.err = err
		delete(r.waiters, w)
	}
}

// register writes a run that the session does not know yet, and starts the
// session with its first run.
func (s *session) register(ctx context.Context, key string, req *Request, root string, allow allowFunc) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	if err := s.loadAllowed(ctx, root, allow); err != nil {
		return err
	}
	s.mu.Lock()
	if s.st == nil {
		s.mu.Unlock()
		return errLost
	}
	_, known := s.st.runs[key]
	started := s.st.started
	s.mu.Unlock()
	if known {
		return nil
	}
	if len(req.Input) == 0 {
		return fmt.Errorf("managedloop: session %q has no run %q, and a new run needs Input: %w", s.id, key, ErrInvalid)
	}
	if s.srv.agents[req.Agent] == nil {
		return unknownAgent(req.Agent)
	}

	var recs []record
	if !started {
		first, err := s.firstLine(ctx, req.From, allow)
		if err != nil {
			return err
		}
		recs = append(recs, first)
	}
	recs = append(recs, record{Kind: lineRun, Run: key, Agent: req.Agent, Tools: req.Tools, Steer: req.Steer})
	for _, m := range req.Input {
		recs = append(recs, record{Kind: KindInput, Run: key, Msg: m})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(ctx, recs...)
}

// firstLine starts the session. A session that starts from another one gets a
// copy of its grants. The summary of its ended runs belongs to the first run
// that has its turn; see drive.begin.
func (s *session) firstLine(ctx context.Context, from string, allow allowFunc) (record, error) {
	if from == "" {
		return record{Kind: lineSession, Root: s.id}, nil
	}
	if from == s.id {
		return record{}, fmt.Errorf("managedloop: session %q cannot start from itself: %w", s.id, ErrInvalid)
	}
	root, err := s.srv.authorize(ctx, from, allow)
	if err != nil {
		return record{}, err
	}
	st, err := s.srv.read(ctx, from)
	if err != nil {
		return record{}, err
	}
	if err := s.srv.stillAllowed(ctx, from, root, allow); err != nil {
		return record{}, err
	}
	if !st.started {
		return record{}, noSession(from)
	}
	rec := record{Kind: lineSession, From: from, Root: st.root, Grants: st.grants}
	for _, r := range st.order {
		if r.begun && r.ended {
			rec.Last = r.key
		}
	}
	return rec, nil
}

// wait records the caller's answers and waits until the run has ended or needs
// the caller. While it waits, the run may work.
func (s *session) wait(ctx context.Context, key string, req *Request) (*Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		return nil, errLost
	}
	r := s.st.runs[key]
	if r == nil {
		return nil, errLost
	}
	if err := s.answerLocked(ctx, r, req); err != nil {
		return nil, err
	}
	w := &waiter{}
	r.waiters[w] = struct{}{}
	defer delete(r.waiters, w)
	// A server that writes nothing would not notice that it lost the session.
	check := time.NewTicker(s.srv.ownerCheck)
	defer check.Stop()
	for {
		s.goOnLocked()
		if w.err != nil {
			return nil, w.err
		}
		if r.ended || (s.drive == nil && len(s.st.needsOf(r)) > 0) {
			return s.st.response(r, s.srv.maxContent), nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
			s.mu.Lock()
		case <-check.C:
			s.mu.Lock()
			if err := s.checkOwnerLocked(ctx); err != nil {
				agentscope.Log().WithError(err).WithField("session", s.id).Warn("managedloop: cannot check the owner of the session")
			}
		case <-ctx.Done():
			s.mu.Lock()
			if w.err == nil && r.ended {
				continue // the answer came first
			}
			return nil, ctx.Err()
		}
	}
}

// answerLocked records the results of the caller's open calls, and the
// confirmations of the calls that the run has asked about. The first answer to
// a call counts; an answer to any other call is ignored.
func (s *session) answerLocked(ctx context.Context, r *run, req *Request) error {
	var recs []record
	answered := make(map[string]bool)
	for i := range req.Results {
		res := req.Results[i]
		c := s.st.calls[res.ID]
		if r.ended || c == nil || c.run != r || c.done || answered[res.ID] || !r.callerRuns(c.block.Name) {
			continue
		}
		answered[res.ID] = true
		recs = append(recs, resultRecord(r, callerResult(c, res)))
	}
	for i := range req.Confirm {
		conf := &req.Confirm[i]
		c := s.st.calls[conf.ToolCall.ID]
		if r.ended || c == nil || c.run != r || c.done || c.started || !c.asked || c.allowed || answered[conf.ToolCall.ID] {
			continue
		}
		answered[conf.ToolCall.ID] = true
		if !conf.Confirmed {
			// This is the result of the call. A later grant cannot revive it.
			recs = append(recs, resultRecord(r, resultBlock(&c.block, message.ToolResultDenied, refusedResult)))
			continue
		}
		rules, err := rulesOf(conf)
		if err != nil {
			return fmt.Errorf("managedloop: confirmation of %q: %w: %w", conf.ToolCall.ID, err, ErrInvalid)
		}
		recs = append(recs, record{Kind: lineConfirm, Run: r.key, Call: conf.ToolCall.ID, Grants: rules, Input: conf.ToolCall.Input})
	}
	if len(recs) == 0 {
		return nil
	}
	if s.drive != nil && s.drive.r == r {
		// The agent's state was built before the caller refused a call or
		// changed its input. So the drive starts no other call of this step, and
		// then continues from the log.
		s.drive.stale = true
	}
	return s.appendLocked(ctx, recs...)
}

// callerResult takes the ID and the name from the log, not from the caller.
func callerResult(c *call, res message.ToolResultBlock) message.ToolResultBlock { //nolint:gocritic // returns the changed copy
	res.Type, res.ID, res.Name = "tool_result", c.block.ID, c.block.Name
	if res.State == "" {
		res.State = message.ToolResultSuccess
	}
	if res.Output == nil {
		res.Output = ""
	}
	return res
}

// goOnLocked starts the next piece of work, if there is any and somebody
// waits for it.
func (s *session) goOnLocked() {
	if s.st == nil || s.drive != nil {
		return
	}
	r := s.st.next()
	if r == nil || len(r.waiters) == 0 || len(s.st.needsOf(r)) > 0 {
		return
	}
	s.srv.hold(s.id)
	s.drive = newDrive(s, r)
	go s.drive.run()
}

// stop ends a run. A run that nobody has started yet ends too, so that it
// never starts.
func (s *session) stop(ctx context.Context, key string, results []message.ToolResultBlock, root string, allow allowFunc) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	if err := s.loadAllowed(ctx, root, allow); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		return errLost
	}
	var recs []record
	r := s.st.runs[key]
	if r != nil {
		if r.ended {
			return nil
		}
		for _, c := range s.st.open(r) {
			recs = append(recs, resultRecord(r, stopResult(r, c, results)))
		}
	}
	recs = append(recs, record{Kind: KindEnd, Run: key, End: types.ReplyInterrupted})
	if err := s.appendLocked(ctx, recs...); err != nil {
		return err
	}
	if s.drive != nil && s.drive.r == r {
		s.drive.cutLocked(cutStop)
	}
	s.goOnLocked()
	return nil
}

func stopResult(r *run, c *call, results []message.ToolResultBlock) message.ToolResultBlock {
	if !r.callerRuns(c.block.Name) {
		if c.started {
			return resultBlock(&c.block, message.ToolResultInterrupted, stoppedResult)
		}
		return resultBlock(&c.block, message.ToolResultInterrupted, notRunResult)
	}
	if i := slices.IndexFunc(results, func(res message.ToolResultBlock) bool { return res.ID == c.block.ID }); i >= 0 {
		return callerResult(c, results[i])
	}
	return resultBlock(&c.block, message.ToolResultInterrupted, noAnswerResult)
}

// needsOf returns the calls that the run still needs its caller for.
func (s *state) needsOf(r *run) []*call {
	var out []*call
	for _, id := range r.needs {
		c := s.calls[id]
		_, ask := r.asked[id]
		if !c.done && (!ask || !c.allowed) {
			out = append(out, c)
		}
	}
	return out
}

// response says how far the run is, from the log.
func (s *state) response(r *run, limit int) *Response {
	res := &Response{
		End: r.end, Outcome: r.outcome, TakenBy: r.takenBy, Error: r.err, UsageComplete: r.usageComplete(),
	}
	if r.usage != nil {
		sum := *r.usage
		res.Usage = &sum
	}
	var texts []string
	for i := range s.recs {
		rec := &s.recs[i]
		if rec.Kind != KindModel || rec.Run != r.key {
			continue
		}
		mapTexts(rec.Msg, func(part int, in message.ContentBlockType, text string) string {
			if in == message.ContentBlockText && text != "" {
				texts = append(texts, cutText(s.id, rec.seq, part, text, limit, &res.Links))
			}
			return text
		})
	}
	res.Text = strings.Join(texts, "\n\n")
	if !r.ended {
		for _, c := range s.needsOf(r) {
			if ask, ok := r.asked[c.block.ID]; ok {
				res.Asks = append(res.Asks, ask)
				continue
			}
			res.Calls = append(res.Calls, c.block)
		}
	}
	return res
}
