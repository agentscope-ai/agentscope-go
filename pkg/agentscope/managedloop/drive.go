package managedloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/runctx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/truncated"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// drive lets a UnifiedAgent work on the active run until the run ends, pauses
// or needs its caller. There is only one way to start one: the agent's state
// is built from the log, as if the server had just restarted, and
// ResumeReplyStream continues the reply. So a restart, a pause and the answer
// of a caller all take the same path.
//
// The log is written in three places. OnModelCall writes each answer before
// the agent uses it. OnActing writes a line before a server tool runs, and its
// result after. SaveState, which the agent calls after each step, writes the
// results of calls that ran no tool, such as a refused one. When a write
// fails, the agent does not go on.
type drive struct {
	s      *session
	r      *run
	def    *Agent
	tk     *tool.Toolkit
	ua     *agent.UnifiedAgent
	cancel context.CancelFunc
	steps  int // the limit for the agent

	// Guarded by s.mu.
	gap     bool // the agent will add results in another order than the log
	stale   bool // see answerLocked
	why     cutReason
	failure string // what goes into Response.Error if the run ends
}

// cutReason says why the loop ended the agent's reply early. Once it is set,
// nothing that the agent still reports is written: its tools and waits are
// being canceled, and their results are not real.
type cutReason int

const (
	cutNone   cutReason = iota
	cutPause            // nobody waits for the run
	cutStop             // Stop ended the run
	cutCaller           // the caller has to run or approve a call
	cutReload           // continue from the log at once
	cutFail             // the run ends with failure
	cutLost             // the session was given up
)

func newDrive(s *session, r *run) *drive { return &drive{s: s, r: r} }

func (d *drive) cutLocked(why cutReason) {
	if d.why != cutNone {
		return
	}
	d.why = why
	if d.cancel != nil {
		d.cancel()
	}
}

func (d *drive) run() {
	if d.begin() {
		for d.once() {
		}
	}
	s := d.s
	s.mu.Lock()
	s.drive = nil
	s.goOnLocked()
	s.wakeLocked()
	s.mu.Unlock()
	s.srv.release(s)
}

// begin gives the run its turn, unless it had it already. If the session
// started from another one, the first run makes the summary of the runs that
// had ended there. That is a step like any other: a pause lets it finish, Stop
// cancels it, and if it fails, the next call tries again.
func (d *drive) begin() bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, r := d.s, d.r
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why != cutNone || r.begun {
		return d.why == cutNone
	}
	var recs []record
	if from, last := s.st.from, s.st.last; last != "" && !s.st.summed {
		if s.appendLocked(ctx, record{Kind: lineRequest, Run: r.key}) != nil {
			return false
		}
		d.cancel = cancel
		s.mu.Unlock()
		msg, usage, err := s.srv.handover(ctx, from, last)
		s.mu.Lock()
		if d.why != cutNone {
			return false
		}
		if err != nil {
			failWaiters(r, err)
			return false
		}
		recs = append(recs, record{Kind: KindSummary, Run: r.key, Msg: msg, Usage: usage})
	}
	recs = append(recs, record{Kind: lineBegin, Run: r.key, Reply: agentscope.GenerateID()})
	return s.appendLocked(ctx, recs...) == nil
}

// once runs the agent once and reports whether to do it again.
func (d *drive) once() bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, scope := runctx.New(ctx)

	st, ready := d.prepare(cancel)
	if !ready {
		return false
	}
	last, err := d.reply(ctx, st)
	// The stream can close before the agent has returned from a tool that
	// ignores its context. Nothing else may run in the session until then.
	cancel()
	scope.Close()
	return d.settle(last, err)
}

// prepare closes what a crash left open and builds the agent's state from the
// log. It returns false if there is nothing left to do.
func (d *drive) prepare(cancel context.CancelFunc) (*agent.AgentState, bool) {
	s, r := d.s, d.r
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why == cutStop || d.why == cutLost || s.st == nil || r.ended {
		return nil, false
	}
	d.why, d.cancel, d.gap, d.stale = cutNone, cancel, false, false
	r.needs, r.asked = nil, nil

	d.def = s.srv.agents[r.agent]
	if d.def == nil {
		failWaiters(r, unknownAgent(r.agent))
		return nil, false
	}
	ctx := context.Background()
	if r.answers > 0 && r.final {
		// Only the end entry was missing.
		end := types.ReplyCompleted
		switch {
		case r.forced:
			end = types.ReplyExceedMaxIters
		case r.failed != "":
			end = types.ReplyError
		}
		d.endLocked(ctx, end, r.failed)
		return nil, false
	}
	var unknown []record
	open := s.st.open(r)
	for _, c := range open {
		if c.started {
			unknown = append(unknown, resultRecord(r, resultBlock(&c.block, message.ToolResultInterrupted, unknownResult)))
		}
	}
	if len(unknown) > 0 && s.appendLocked(ctx, unknown...) != nil {
		return nil, false
	}

	// The agent adds the results of open calls after those that are there.
	before := false
	for _, id := range r.step {
		done := s.st.calls[id].done
		d.gap = d.gap || (done && before)
		before = before || !done
	}
	step := r.answers // the step that the next model call belongs to
	d.steps = d.def.maxSteps()
	if len(open) > len(unknown) {
		// The last step still has calls to run, even if a server that was
		// started since then allows fewer steps.
		step--
		d.steps = max(d.steps, step+1)
	}
	return &agent.AgentState{
		SchemaVersion: 2,
		SessionID:     s.id,
		Context:       s.st.conversation(uint64(len(s.st.recs)), ""),
		ReplyID:       r.reply,
		Plan:          append([]tool.PlanItem(nil), s.st.plan...),
		ReplyRecovery: &agent.ReplyRecoveryState{
			Version: 1, ReplyID: r.reply, Active: true, NextIteration: min(step, d.steps),
			Budgets: middleware.ReplyBudgetSnapshot{Version: 1},
		},
	}, true
}

// reply runs the agent until its reply ends and returns the end event.
func (d *drive) reply(ctx context.Context, st *agent.AgentState) (*event.ReplyEndEvent, error) {
	s := d.s
	s.mu.Lock()
	log := s.st
	var grants []permission.Rule
	if log != nil {
		grants = append(grants, log.grants...)
	}
	s.mu.Unlock()
	if log == nil {
		return nil, errLost
	}
	tk, err := s.srv.toolkit(ctx, d.def, log, d.r.tools)
	if err != nil {
		return nil, err
	}
	d.tk = tk

	pctx := permission.NewContext(permission.ModeDefault)
	if d.def.Permissions != nil {
		if own := d.def.Permissions(); own != nil {
			pctx = permission.NewEngine(own).SnapshotContext()
		}
	}
	opts := []agent.AgentOption{
		agent.WithState(st),
		agent.WithToolkit(tk),
		agent.WithReactConfig(agent.ReactConfig{MaxIters: d.steps}),
		agent.WithModelConfig(d.def.ModelConfig),
		agent.WithPermissionContext(pctx),
		agent.WithStateSaver(resultSaver{d}),
		agent.WithReplyRecovery(),
		agent.WithMiddlewares(&tap{d: d}),
		agent.WithBoundaryInput(d.boundary),
	}
	if d.def.Plan {
		opts = append(opts, agent.WithPlanTool())
	}
	d.ua = agent.NewUnifiedAgent(d.def.Name, d.def.Prompt, d.def.Model, opts...)
	for _, rule := range grants {
		if dir, ok := permission.ParseGrantDirRule(rule); ok {
			d.ua.PermissionEngine().AddWorkingDirectory(permission.WorkingDirectory{Path: dir, Source: "granted"})
			continue
		}
		d.ua.PermissionEngine().AddRule(rule)
	}

	stream, err := d.ua.ResumeReplyStream(ctx)
	if err != nil {
		return nil, fmt.Errorf("managedloop: start agent %q: %w", d.def.Name, err)
	}
	var last *event.ReplyEndEvent
	for evt := range stream {
		switch e := evt.(type) {
		case event.RequireUserConfirmEvent:
			for i := range e.ToolCalls {
				d.ask(ctx, e.ReplyID, &e.ToolCalls[i])
			}
		case event.RequireExternalExecutionEvent:
			for i := range e.ToolCalls {
				d.handOver(e.ToolCalls[i].ID)
			}
		case event.ReplyEndEvent:
			last = &e
		}
	}
	return last, nil
}

// settle records how the agent's reply ended. It reports whether to continue
// from the log at once.
func (d *drive) settle(last *event.ReplyEndEvent, err error) bool {
	s, r := d.s, d.r
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	switch d.why {
	case cutReload:
		return true
	case cutFail:
		d.endLocked(ctx, types.ReplyError, d.failure)
		return false
	case cutPause, cutStop, cutCaller, cutLost:
		return false
	}
	var bad *badToolsError
	switch {
	case errors.As(err, &bad):
		d.endLocked(ctx, types.ReplyError, bad.msg)
	case err != nil:
		failWaiters(r, err)
	case last == nil || last.FinishedReason == types.ReplyInterrupted:
		failWaiters(r, fmt.Errorf("managedloop: agent %q stopped without an end", d.def.Name))
	case last.Error != nil:
		d.endLocked(ctx, types.ReplyError, last.Error.Message)
	default:
		d.endLocked(ctx, last.FinishedReason, d.failure)
	}
	return false
}

// endLocked ends the run. The registered agent's Outcome may look at the
// response; it runs without the lock. Every call gets a result, because
// providers refuse a conversation in which one is missing.
func (d *drive) endLocked(ctx context.Context, end types.ReplyFinishedReason, failure string) {
	s, r := d.s, d.r
	if s.st == nil || r.ended {
		return
	}
	rec := record{Kind: KindEnd, Run: r.key, End: end, Error: failure}
	if d.def.Outcome != nil {
		res := s.st.response(r, s.srv.maxContent)
		res.End, res.Error = end, failure
		s.mu.Unlock()
		rec.Outcome = d.def.Outcome(res)
		s.mu.Lock()
		if s.st == nil || r.ended {
			return // stopped meanwhile
		}
	}
	var recs []record
	for _, c := range s.st.open(r) {
		recs = append(recs, resultRecord(r, stopResult(r, c, nil)))
	}
	_ = s.appendLocked(ctx, append(recs, rec)...) // everyone who waits has the error
}

// mayGoOnLocked is asked before each model call, which is where a step of the
// run ends.
func (d *drive) mayGoOnLocked() bool {
	switch {
	case d.why != cutNone:
	case d.gap || d.stale:
		// Continue with what a restarted server would see.
		d.cutLocked(cutReload)
	case len(d.r.waiters) == 0:
		d.cutLocked(cutPause)
	case d.def.MaxTokens > 0 && d.r.tokens() >= d.def.MaxTokens:
		d.failure = fmt.Sprintf("the run used its budget of %d tokens", d.def.MaxTokens)
		d.cutLocked(cutFail)
	default:
		return true
	}
	return false
}

// boundary takes the inputs that wait with Steer, in the order in which they
// came. The agent asks for them right before a model call, when no tool call
// waits for its result. The end entries of the taken runs are the record of
// it, and they are in the log before the model sees the input.
func (d *drive) boundary(ctx context.Context) (*agent.ThreadUpdate, error) {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if !d.mayGoOnLocked() {
		return nil, context.Canceled
	}
	var taken []*run
	var recs []record
	for _, r := range s.st.order {
		if r.steer && !r.begun && !r.ended && r.agent == d.r.agent && len(r.waiters) > 0 {
			taken = append(taken, r)
			recs = append(recs, record{Kind: KindEnd, Run: r.key, End: types.ReplyCompleted, TakenBy: d.r.key})
		}
	}
	if len(taken) == 0 {
		return nil, nil
	}
	if err := s.appendLocked(ctx, recs...); err != nil {
		return nil, err
	}
	u := &agent.ThreadUpdate{}
	for _, r := range taken {
		for _, m := range r.added {
			u.Messages = append(u.Messages, copyMsg(m))
		}
	}
	return u, nil
}

// ask answers the agent's question from the log, or leaves it to the caller.
func (d *drive) ask(ctx context.Context, replyID string, tc *message.ToolCallBlock) {
	if !d.approved(ctx, tc) {
		return
	}
	// It fails only if ctx has ended, and then nobody waits for the answer.
	_ = d.ua.SubmitUserConfirmContext(ctx, &event.UserConfirmResultEvent{
		ReplyID: replyID, ConfirmResults: []event.ConfirmResult{{Confirmed: true, ToolCall: *tc}},
	})
}

// approved reports whether the caller has approved the call. If not, it cuts
// the reply.
func (d *drive) approved(ctx context.Context, tc *message.ToolCallBlock) bool {
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why != cutNone {
		return false
	}
	c := s.st.calls[tc.ID]
	if d.stale || c == nil || c.started {
		// Started: the tool met the edge of its workspace, and the agent wants
		// to run it again with a wider one. A call never starts twice here, so
		// the model sees the error of the tool, which is in the log.
		d.cutLocked(cutReload)
		return false
	}
	if c.allowed {
		return true // its rules are in the engine already, with the other grants
	}
	if !c.asked && s.appendLocked(ctx, record{Kind: lineAsk, Run: d.r.key, Call: tc.ID}) != nil {
		return false
	}
	d.r.needs = []string{tc.ID}
	d.r.asked = map[string]message.ToolCallBlock{tc.ID: *tc}
	d.cutLocked(cutCaller)
	return false
}

// handOver leaves a call of the caller's tools to the caller, together with
// the calls right after it that are the caller's too and need no approval.
func (d *drive) handOver(id string) {
	s, r := d.s, d.r
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why != cutNone {
		return
	}
	if c := s.st.calls[id]; d.stale || c == nil || c.done {
		d.cutLocked(cutReload)
		return
	}
	r.needs = nil
	for _, c := range s.st.open(r) {
		if c.block.ID != id && (len(r.needs) == 0 || !d.canHandOver(c)) {
			if len(r.needs) > 0 {
				break
			}
			continue
		}
		r.needs = append(r.needs, c.block.ID)
	}
	d.cutLocked(cutCaller)
}

// canHandOver makes the checks that the agent makes before it hands a call
// over.
func (d *drive) canHandOver(c *call) bool {
	if !d.r.callerRuns(c.block.Name) {
		return false
	}
	t := d.tk.Get(c.block.Name)
	input, err := c.block.ParseInput()
	if t == nil || err != nil || tool.ValidateInput(t.InputSchema(), input) != nil {
		return false
	}
	if c.allowed {
		return true
	}
	dec, err := d.ua.PermissionEngine().CheckPermission(t, input)
	return err == nil && dec.Behavior == permission.BehaviorAllow
}

// tap writes model answers and server tools to the log.
type tap struct {
	middleware.BaseMiddleware
	d *drive
}

func (t *tap) Key() string { return "managedloop" }

func (t *tap) OnModelCall(ctx context.Context, input *middleware.ModelCallInput, next middleware.ModelCallHandler) (*model.ChatResponse, error) {
	d, s := t.d, t.d.s
	s.mu.Lock()
	if !d.mayGoOnLocked() {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	err := s.appendLocked(ctx, record{Kind: lineRequest, Run: d.r.key})
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// After MaxSteps the agent asks for a last answer without tools. If that
	// fails, the agent does not report it.
	last := input.ToolChoice != nil && input.ToolChoice.Mode == "none"
	resp, err := next(ctx, input)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || resp == nil || errors.Is(resp.Error, model.ErrModelContentPolicy) {
		if last {
			d.failure = "the last model call failed"
			if err != nil {
				d.failure += ": " + err.Error()
			}
		}
		return resp, err
	}
	if d.why != cutNone {
		return nil, context.Canceled
	}
	resp = d.nameCallsLocked(resp)
	// The agent drops the calls of an answer that was cut off, and those of the
	// last answer after MaxSteps.
	kept, dropped := truncated.WithoutTools(resp)
	content, failed := kept.Content, ""
	if dropped && kept.GetTextContent() == "" {
		failed = "the model's answer was cut off in its tool calls"
	}
	if last {
		d.failure = failed
		content = withoutCalls(content)
	}
	if err := s.appendLocked(ctx, record{
		Kind: KindModel, Run: d.r.key, Usage: resp.Usage, Error: failed, Forced: last,
		Msg: message.NewMsg(d.def.Name, message.RoleAssistant, content),
	}); err != nil {
		return nil, err
	}
	return resp, nil
}

// nameCallsLocked gives each tool call an ID that is new in the session, and
// the name of the tool that the toolkit finds for it. Some providers number
// their calls from zero in every answer.
func (d *drive) nameCallsLocked(resp *model.ChatResponse) *model.ChatResponse {
	cp := *resp
	cp.Content = append([]message.ContentBlock(nil), resp.Content...)
	seen := make(map[string]bool)
	for i, b := range cp.Content {
		tc, ok := b.(message.ToolCallBlock)
		if !ok {
			continue
		}
		base := tc.ID
		if base == "" {
			base = "call"
		}
		for n := 2; tc.ID == "" || seen[tc.ID] || d.s.st.calls[tc.ID] != nil; n++ {
			tc.ID = fmt.Sprintf("%s-%d", base, n)
		}
		seen[tc.ID] = true
		if t := d.tk.Get(tc.Name); t != nil {
			tc.Name = t.Name()
		}
		tc.State = message.ToolCallPending
		cp.Content[i] = tc
	}
	return &cp
}

func withoutCalls(content []message.ContentBlock) []message.ContentBlock {
	out := make([]message.ContentBlock, 0, len(content))
	for _, b := range content {
		if _, ok := b.(message.ToolCallBlock); !ok {
			out = append(out, b)
		}
	}
	return out
}

func (t *tap) OnActing(ctx context.Context, input *middleware.ActingInput, next middleware.ActingHandler) (*tool.ToolResponse, error) {
	d, s := t.d, t.d.s
	tc := input.ToolCall
	s.mu.Lock()
	if d.why != cutNone {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	if c := s.st.calls[tc.ID]; d.stale || c == nil || c.started {
		// Whatever the agent makes of this error is dropped. This does not cut
		// the reply, because tools that run at the same time have to finish.
		d.stale = true
		s.mu.Unlock()
		return nil, errStale
	}
	err := s.appendLocked(ctx, record{Kind: KindStart, Run: d.r.key, Call: tc.ID})
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	resp, err := next(ctx, input)
	if resp != nil {
		if _, bad := json.Marshal(resp.Metadata); bad != nil {
			// Neither the log nor the agent's state can hold it.
			cp := *resp
			cp.Metadata = nil
			resp = &cp
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why != cutNone {
		return resp, err // Stop has already written a result
	}
	res, plan := toolResult(&tc, resp, err)
	recs := []record{resultRecord(d.r, res)}
	if plan != nil {
		recs = append(recs, record{Kind: KindPlan, Run: d.r.key, Plan: plan.Plan})
	}
	if werr := s.appendLocked(ctx, recs...); werr != nil {
		return nil, werr
	}
	return resp, err
}

var errStale = errors.New("managedloop: a tool call was answered meanwhile")

// toolResult turns a tool's response into the result block that the agent
// makes of it.
func toolResult(tc *message.ToolCallBlock, resp *tool.ToolResponse, err error) (message.ToolResultBlock, *tool.PlanMetadata) {
	if err != nil {
		return resultBlock(tc, message.ToolResultError, agenterrors.GetAgentMessage(err)), nil
	}
	if resp == nil {
		return resultBlock(tc, message.ToolResultSuccess, ""), nil
	}
	text := ""
	var other []message.ContentBlock
	for _, b := range resp.Content {
		if tb, ok := b.(message.TextBlock); ok {
			text += tb.Text
		} else {
			other = append(other, b)
		}
	}
	res := resultBlock(tc, resp.State, text)
	if resp.State == message.ToolResultSuccess && len(other) > 0 {
		blocks := other
		if text != "" {
			blocks = append([]message.ContentBlock{message.TextBlock{Type: "text", Text: text}}, other...)
		}
		res.Output = blocks
	}
	res.Metadata = resp.Metadata
	if plan, ok := resp.Metadata[tool.PlanMetadataKey].(tool.PlanMetadata); ok && resp.State == message.ToolResultSuccess {
		return res, &plan
	}
	return res, nil
}

// resultSaver is the agent's StateSaver. The agent saves after each step. The
// loop takes only the results that are not in its log yet: those of calls that
// ran no tool, because the rules or the caller refused them or their input was
// wrong.
type resultSaver struct{ d *drive }

var errNoState = errors.New("managedloop: the state of a session is its log")

func (v resultSaver) SaveState(ctx context.Context, _ string, st *agent.AgentState) error {
	d, s := v.d, v.d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.why != cutNone || s.st == nil {
		return context.Canceled
	}
	open := s.st.open(d.r)
	if len(open) == 0 || d.stale {
		return nil
	}
	results := make(map[string]message.ToolResultBlock)
	for _, m := range st.Context {
		for _, b := range m.Content {
			if res, ok := b.(message.ToolResultBlock); ok {
				results[res.ID] = res
			}
		}
	}
	var recs []record
	for _, c := range open {
		if res, ok := results[c.block.ID]; ok {
			recs = append(recs, resultRecord(d.r, res))
		}
	}
	if len(recs) == 0 {
		return nil
	}
	return s.appendLocked(ctx, recs...)
}

func (v resultSaver) LoadState(context.Context, string) (*agent.AgentState, error) {
	return nil, errNoState
}

func (v resultSaver) ListSessions(context.Context) ([]agent.SessionInfo, error) {
	return nil, errNoState
}

func (v resultSaver) DeleteSession(context.Context, string) error { return errNoState }
