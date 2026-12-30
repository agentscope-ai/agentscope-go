package managedloop

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// Kinds of lines that a reader does not see. They leave the gaps in
// LogEntry.Seq.
const (
	lineSession = "session" // the session starts: where it came from
	lineRun     = "run"     // a run is registered; its input lines follow
	lineBegin   = "begin"   // it is the run's turn
	lineRequest = "request" // a model call is about to be made
	lineAsk     = "asked"   // the caller has to approve a call
	lineConfirm = "confirm" // the caller approved it
)

// record is one stored line. Its number is its position in the log.
type record struct {
	seq uint64

	Kind    string                    `json:"kind"`
	Run     string                    `json:"run,omitempty"`
	Msg     *message.Msg              `json:"msg,omitempty"`
	Call    string                    `json:"call,omitempty"`
	Plan    []tool.PlanItem           `json:"plan,omitempty"`
	End     types.ReplyFinishedReason `json:"end,omitempty"`
	TakenBy string                    `json:"taken_by,omitempty"`
	Error   string                    `json:"error,omitempty"` // end; model: the run fails with this answer

	From    string             `json:"from,omitempty"`    // session
	Root    string             `json:"root,omitempty"`    // session: where the chain of From began
	Last    string             `json:"last,omitempty"`    // session: the last ended run of From, which the summary covers
	Grants  []permission.Rule  `json:"grants,omitempty"`  // session: copied from From; confirm: new ones
	Agent   string             `json:"agent,omitempty"`   // run
	Tools   []model.ToolSchema `json:"tools,omitempty"`   // run
	Steer   bool               `json:"steer,omitempty"`   // run
	Reply   string             `json:"reply,omitempty"`   // begin: the agent's reply ID
	Usage   *model.ChatUsage   `json:"usage,omitempty"`   // model, summary
	Forced  bool               `json:"forced,omitempty"`  // model: the last answer, without tools, after MaxSteps
	Input   string             `json:"input,omitempty"`   // confirm: the tool input that was approved
	Outcome string             `json:"outcome,omitempty"` // end
}

// visible reports whether a reader of the log sees the record.
func (r *record) visible() bool {
	switch r.Kind {
	case KindInput, KindModel, KindStart, KindResult, KindSummary, KindPlan, KindAsk, KindEnd:
		return true
	}
	return false
}

func encode(recs []record) ([][]byte, error) {
	lines := make([][]byte, len(recs))
	for i := range recs {
		line, err := json.Marshal(&recs[i])
		if err != nil {
			return nil, fmt.Errorf("managedloop: a %s line cannot be stored: %w: %w", recs[i].Kind, err, ErrInvalid)
		}
		lines[i] = line
	}
	return lines, nil
}

func decode(lines [][]byte, after uint64) ([]record, error) {
	recs := make([]record, len(lines))
	for i, line := range lines {
		seq := after + uint64(i) + 1
		if err := json.Unmarshal(line, &recs[i]); err != nil {
			return nil, fmt.Errorf("managedloop: line %d of the log: %w", seq, err)
		}
		recs[i].seq = seq
	}
	return recs, nil
}

// state is what the log says about a session. Only apply changes it, so a
// restarted server gets the same state from the same lines.
type state struct {
	id      string
	recs    []record
	started bool // the session line is in the log
	from    string
	root    string // whose users may use the session
	last    string // the run of from that the summary goes up to; empty: no summary
	summed  bool   // the summary is in the log
	grants  []permission.Rule
	plan    []tool.PlanItem

	runs   map[string]*run
	order  []*run // in the order in which they came
	active *run   // it had its turn and has not ended
	calls  map[string]*call
	placed map[string]bool // IDs of the input messages in the conversation
}

type run struct {
	key   string
	agent string
	tools []model.ToolSchema
	steer bool
	input []*message.Msg

	begun     bool
	reply     string
	added     []*message.Msg // the input messages that this run added to the conversation
	answers   int            // model answers
	final     bool           // the last answer has no tool calls
	forced    bool           // the last answer came after MaxSteps
	failed    string         // the last answer cannot be used
	step      []string       // the calls of the last answer
	calls     int            // model calls made; more than there are answers if one was cut off
	summaries int
	noUsage   bool // a model call did not report its usage
	usage     *model.ChatUsage

	ended   bool
	endSeq  uint64
	end     types.ReplyFinishedReason
	outcome string
	takenBy string
	err     string

	// Not from the log: who waits for the run, and what it needs from them.
	waiters map[*waiter]struct{}
	needs   []string // calls that the caller has to run or to approve
	asked   map[string]message.ToolCallBlock
}

type call struct {
	block   message.ToolCallBlock
	run     *run
	started bool
	done    bool
	asked   bool
	allowed bool // by the caller
}

func newState(id string) *state {
	return &state{
		id: id, root: id,
		runs: make(map[string]*run), calls: make(map[string]*call), placed: make(map[string]bool),
	}
}

// run returns the run with this key, and registers an unknown one.
func (s *state) run(key string) *run {
	r := s.runs[key]
	if r == nil {
		r = &run{key: key, waiters: make(map[*waiter]struct{})}
		s.runs[key] = r
		s.order = append(s.order, r)
	}
	return r
}

func (s *state) apply(recs ...record) {
	for i := range recs {
		s.applyOne(&recs[i])
		s.recs = append(s.recs, recs[i])
	}
}

func (s *state) applyOne(rec *record) {
	switch rec.Kind {
	case lineSession:
		s.started, s.from, s.root, s.last = true, rec.From, rec.Root, rec.Last
		s.grants = append(s.grants, rec.Grants...)
	case lineRun:
		r := s.run(rec.Run)
		r.agent, r.tools, r.steer = rec.Agent, rec.Tools, rec.Steer
	case KindInput:
		r := s.run(rec.Run)
		r.input = append(r.input, rec.Msg)
	case lineBegin:
		r := s.run(rec.Run)
		r.begun, r.reply = true, rec.Reply
		s.active = r
		s.place(r)
	case lineRequest:
		s.run(rec.Run).calls++
	case KindModel:
		r := s.run(rec.Run)
		r.answers++
		r.addUsage(rec.Usage)
		r.step = nil
		for _, b := range rec.Msg.Content {
			if tc, ok := b.(message.ToolCallBlock); ok {
				r.step = append(r.step, tc.ID)
				s.calls[tc.ID] = &call{block: tc, run: r}
			}
		}
		r.final, r.forced, r.failed = len(r.step) == 0, rec.Forced, rec.Error
	case KindSummary:
		r := s.run(rec.Run) // it pays for the summary
		r.summaries++
		r.addUsage(rec.Usage)
		s.summed = true
	case KindStart:
		if c := s.calls[rec.Call]; c != nil {
			c.started = true
		}
	case lineAsk:
		if c := s.calls[rec.Call]; c != nil {
			c.asked = true
		}
	case lineConfirm:
		if c := s.calls[rec.Call]; c != nil && !c.allowed {
			c.allowed = true
			if rec.Input != "" {
				c.block.Input = rec.Input
			}
		}
		s.grants = append(s.grants, rec.Grants...)
	case KindResult:
		if c := s.calls[rec.Call]; c != nil {
			c.done = true
		}
	case KindPlan:
		s.plan = rec.Plan
	case KindEnd:
		r := s.run(rec.Run)
		r.ended, r.endSeq = true, rec.seq
		r.end, r.outcome, r.takenBy, r.err = rec.End, rec.Outcome, rec.TakenBy, rec.Error
		if s.active == r {
			s.active = nil
		}
		if rec.TakenBy != "" {
			s.place(r)
		}
	}
}

// place puts a run's input at the end of the conversation. It skips a message
// whose ID is already there. Input that never got here, because its run was
// stopped first, does not count.
func (s *state) place(r *run) {
	for _, m := range r.input {
		if m.ID != "" && s.placed[m.ID] {
			continue
		}
		s.placed[m.ID] = true
		r.added = append(r.added, m)
	}
}

func (r *run) addUsage(u *model.ChatUsage) {
	if u == nil {
		r.noUsage = true
		return
	}
	if r.usage == nil {
		sum := *u
		r.usage = &sum
		return
	}
	total := r.usage.EffectiveInputTokens() + u.EffectiveInputTokens()
	hasTotal := r.usage.TotalInputTokens > 0 || u.TotalInputTokens > 0
	r.usage.InputTokens += u.InputTokens
	r.usage.OutputTokens += u.OutputTokens
	r.usage.Time += u.Time
	r.usage.CacheCreationInputTokens += u.CacheCreationInputTokens
	r.usage.CacheInputTokens += u.CacheInputTokens
	if hasTotal {
		r.usage.TotalInputTokens = total
	}
}

// usageComplete reports whether usage covers every model call: a call without
// an answer in the log was cut off or failed, and what it cost is unknown. The
// retries of ModelConfig are inside a call, so the log does not show them.
func (r *run) usageComplete() bool {
	return !r.noUsage && r.calls == r.answers+r.summaries
}

// tokens is what counts against the run's budget.
func (r *run) tokens() int64 {
	if r.usage == nil {
		return 0
	}
	return int64(r.usage.EffectiveInputTokens()) + int64(r.usage.OutputTokens)
}

// callerRuns reports whether the caller of r runs this tool.
func (r *run) callerRuns(name string) bool {
	return slices.ContainsFunc(r.tools, func(t model.ToolSchema) bool { return t.Function.Name == name })
}

// open returns the calls of the run's last answer that have no result.
func (s *state) open(r *run) []*call {
	var out []*call
	for _, id := range r.step {
		if c := s.calls[id]; !c.done {
			out = append(out, c)
		}
	}
	return out
}

// next returns the run whose turn it is: the active one, or else the first
// that has not ended. A paused run keeps its turn.
func (s *state) next() *run {
	if s.active != nil {
		return s.active
	}
	for _, r := range s.order {
		if !r.ended {
			return r
		}
	}
	return nil
}

// conversation builds the main conversation from the log, as far as the entry
// upto. The results of a step follow its calls in the order of the calls,
// whatever the order in which the tools finished: this is how UnifiedAgent
// keeps them, and it keeps the provider's prompt cache valid. An open call
// stays without a result, so that the agent runs it; with missing != "" it
// gets this text as its result instead. A call has the input that the caller
// approved.
func (s *state) conversation(upto uint64, missing string) []*message.Msg {
	var msgs []*message.Msg
	var step []message.ToolCallBlock
	results := make(map[string]message.ToolResultBlock)

	flush := func() {
		if len(step) == 0 {
			return
		}
		last := msgs[len(msgs)-1]
		for i := range step {
			res, ok := results[step[i].ID]
			if !ok {
				if missing == "" {
					continue
				}
				res = resultBlock(&step[i], message.ToolResultInterrupted, missing)
			}
			setCallState(last, step[i].ID, message.ToolCallFinished)
			last.Content = append(last.Content, res)
		}
		step = nil
	}

	for i := range s.recs {
		rec := &s.recs[i]
		if rec.seq > upto {
			break
		}
		switch rec.Kind {
		case KindSummary:
			msgs = append(msgs, copyMsg(rec.Msg))
		case lineBegin:
			flush()
			for _, m := range s.runs[rec.Run].added {
				msgs = append(msgs, copyMsg(m))
			}
		case KindEnd:
			if rec.TakenBy != "" {
				flush()
				for _, m := range s.runs[rec.Run].added {
					msgs = append(msgs, copyMsg(m))
				}
			}
		case KindModel:
			flush()
			answer := copyMsg(rec.Msg)
			answer.Content = slices.DeleteFunc(answer.Content, isAudio)
			if len(answer.Content) == 0 {
				continue
			}
			answer.ID = s.runs[rec.Run].reply
			for j, b := range answer.Content {
				if tc, ok := b.(message.ToolCallBlock); ok {
					answer.Content[j] = s.calls[tc.ID].block
				}
			}
			if n := len(msgs); n > 0 && msgs[n-1].Role == message.RoleAssistant && msgs[n-1].Name == answer.Name {
				msgs[n-1].Content = append(msgs[n-1].Content, answer.Content...)
			} else {
				msgs = append(msgs, answer)
			}
			for _, b := range answer.Content {
				if tc, ok := b.(message.ToolCallBlock); ok {
					step = append(step, tc)
				}
			}
		case KindResult:
			if res, ok := rec.Msg.Content[0].(message.ToolResultBlock); ok {
				results[rec.Call] = res
			}
		}
	}
	flush()
	return msgs
}

// isAudio reports whether b is audio. The log keeps the audio of an answer, and
// UnifiedAgent does not send it back to the model.
func isAudio(b message.ContentBlock) bool {
	d, ok := b.(message.DataBlock)
	return ok && strings.HasPrefix(message.NormalizeMediaType(d.GetMediaType()), "audio/")
}

func setCallState(m *message.Msg, id string, st message.ToolCallState) {
	for i, b := range m.Content {
		if tc, ok := b.(message.ToolCallBlock); ok && tc.ID == id {
			tc.State = st
			m.Content[i] = tc
		}
	}
}

// copyMsg copies a message far enough that the agent, which owns the copy, can
// grow it without changing the log.
func copyMsg(m *message.Msg) *message.Msg {
	cp := *m
	cp.Content = slices.Clone(m.Content)
	cp.Metadata = maps.Clone(m.Metadata)
	return &cp
}

func resultBlock(tc *message.ToolCallBlock, st message.ToolResultState, output any) message.ToolResultBlock {
	return message.ToolResultBlock{Type: "tool_result", ID: tc.ID, Name: tc.Name, Output: output, State: st}
}

// resultRecord is the log line of a tool result.
func resultRecord(r *run, res message.ToolResultBlock) record { //nolint:gocritic // the record keeps the copy
	return record{
		Kind: KindResult, Run: r.key, Call: res.ID,
		Msg: message.NewMsg(r.agent, message.RoleAssistant, []message.ContentBlock{res}),
	}
}
