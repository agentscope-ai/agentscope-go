package managedloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

const testTimeout = 10 * time.Second

// fakeModel gives its answers in order, and keeps what it was asked.
type fakeModel struct {
	mu      sync.Mutex
	answers []*answer
	asked   []string // each prompt, as render shows it
	tools   [][]string
	schemas []string // of the tools of the last call
	limits  []*int   // the output limit of each call
	audio   int      // audio blocks in all prompts
	empty   int      // messages without content in all prompts
}

type answer struct {
	content []message.ContentBlock
	usage   *model.ChatUsage
	stop    string
	err     error
	gate    *gate // the call waits here
}

// gate stops a model call or a tool until the test opens it.
type gate struct {
	entered chan struct{} // closed when the call has started
	open    chan struct{}
	deaf    bool // the call ignores its context
}

func newGate() *gate { return &gate{entered: make(chan struct{}), open: make(chan struct{})} }

func (g *gate) wait(ctx context.Context) error {
	close(g.entered)
	if g.deaf {
		<-g.open
		return ctx.Err()
	}
	select {
	case <-g.open:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func say(text string) *answer {
	return &answer{
		content: []message.ContentBlock{message.TextBlock{Type: "text", Text: text}},
		usage:   &model.ChatUsage{InputTokens: 10, OutputTokens: 1},
	}
}

// use answers with tool calls, written as "id tool argument".
func use(calls ...string) *answer {
	a := &answer{usage: &model.ChatUsage{InputTokens: 10, OutputTokens: 1}}
	for _, c := range calls {
		f := strings.SplitN(c, " ", 3)
		input := `{}`
		if len(f) == 3 {
			raw, _ := json.Marshal(map[string]string{"arg": f[2]})
			input = string(raw)
		}
		a.content = append(a.content, message.ToolCallBlock{Type: "tool_call", ID: f[0], Name: f[1], Input: input, State: message.ToolCallPending})
	}
	return a
}

func (a *answer) at(g *gate) *answer { a.gate = g; return a }

func newModel(answers ...*answer) *fakeModel { return &fakeModel{answers: answers} }

func (m *fakeModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...model.CallOption) (*model.ChatResponse, error) {
	var o model.CallOptions
	for _, opt := range opts {
		opt(&o)
	}
	var names []string
	var schemas []string
	for i := range o.Tools {
		names = append(names, o.Tools[i].Function.Name)
		schemas = append(schemas, string(o.Tools[i].Function.Parameters))
	}
	open := map[string]bool{}
	audio, empty := 0, 0
	for _, msg := range msgs {
		if len(msg.Content) == 0 {
			empty++
		}
		for _, b := range msg.Content {
			switch b := b.(type) {
			case message.ToolCallBlock:
				open[b.ID] = true
			case message.ToolResultBlock:
				delete(open, b.ID)
			case message.DataBlock:
				audio++
			}
		}
	}
	if len(open) > 0 {
		return nil, fmt.Errorf("400: calls without a result: %v", open) // as providers do
	}
	m.mu.Lock()
	m.schemas = schemas
	m.limits = append(m.limits, o.MaxTokens)
	m.audio += audio
	m.empty += empty
	n := len(m.asked)
	m.asked = append(m.asked, render(msgs))
	m.tools = append(m.tools, names)
	if n >= len(m.answers) {
		m.mu.Unlock()
		return nil, fmt.Errorf("the test has no answer number %d", n+1)
	}
	a := m.answers[n]
	m.mu.Unlock()
	if a.gate != nil {
		if err := a.gate.wait(ctx); err != nil {
			return nil, err
		}
	}
	if a.err != nil {
		return nil, a.err
	}
	return &model.ChatResponse{Content: a.content, Usage: a.usage, StopReason: a.stop, IsLast: true}, nil
}

func (m *fakeModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, errors.New("not used")
}

func (m *fakeModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

func (m *fakeModel) prompts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.asked...)
}

// racingModel answers at once, any number of times.
type racingModel struct{ fakeModel }

func (*racingModel) Chat(context.Context, []*message.Msg, ...model.CallOption) (*model.ChatResponse, error) {
	a := say("ok")
	return &model.ChatResponse{Content: a.content, Usage: a.usage, IsLast: true}, nil
}

// render writes a prompt on one line, without the system prompt.
func render(msgs []*message.Msg) string {
	var out []string
	for _, msg := range msgs {
		if msg.Role == message.RoleSystem {
			continue
		}
		for _, b := range msg.Content {
			switch b := b.(type) {
			case message.TextBlock:
				out = append(out, string(msg.Role)+":"+b.Text)
			case message.ToolCallBlock:
				out = append(out, "call:"+b.ID)
			case message.ToolResultBlock:
				out = append(out, fmt.Sprintf("result:%s=%v", b.ID, b.Output))
			case message.HintBlock:
				out = append(out, fmt.Sprintf("hint:%v", b.Hint))
			}
		}
	}
	return strings.Join(out, " | ")
}

// fakeTool is a server tool. It counts how often it ran.
type fakeTool struct {
	tool.BaseTool
	mu   sync.Mutex
	args []string
	fn   func(ctx context.Context, arg string) (*tool.ToolResponse, error)
}

func newTool(name string, fn func(ctx context.Context, arg string) (*tool.ToolResponse, error)) *fakeTool {
	t := &fakeTool{fn: fn}
	t.ToolName, t.ToolDescription = name, "a tool of the test"
	t.ToolSchema = json.RawMessage(`{"type":"object","properties":{"arg":{"type":"string"}}}`)
	return t
}

func echo(name string) *fakeTool {
	return newTool(name, func(_ context.Context, arg string) (*tool.ToolResponse, error) {
		return tool.NewTextResponse(name + "(" + arg + ")"), nil
	})
}

func (t *fakeTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	arg, _ := input["arg"].(string)
	t.mu.Lock()
	t.args = append(t.args, arg)
	t.mu.Unlock()
	return t.fn(ctx, arg)
}

func (t *fakeTool) ran() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.args...)
}

// allow lets these tools run without a question.
func allow(names ...string) func() *permission.Context {
	return func() *permission.Context {
		c := permission.NewContext(permission.ModeDefault)
		e := permission.NewEngine(c)
		for _, n := range names {
			e.AddRule(permission.Rule{ToolName: n, Behavior: permission.BehaviorAllow, Source: "test"})
		}
		return c
	}
}

func tools(ts ...tool.Tool) func(context.Context, Session) ([]tool.Tool, error) {
	return func(context.Context, Session) ([]tool.Tool, error) { return ts, nil }
}

func newAgent(m model.ChatModel) Agent {
	return Agent{Name: "main", Prompt: "You are the main agent.", Model: m, ModelConfig: agent.ModelConfig{MaxRetries: 1}}
}

func newServer(t *testing.T, store Store, agents ...Agent) *Server {
	t.Helper()
	s, err := NewServer(Config{Store: store, Agents: agents})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ask(text string) Request { return askMain(message.UserMsg("user", text)) }

func askMain(msgs ...*message.Msg) Request { return Request{Agent: "main", Input: msgs} }

func steer(text string) Request {
	r := ask(text)
	r.Steer = true
	return r
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// pendingRun is one Run call in its own goroutine.
type pendingRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	res    *Response
	err    error
}

func goRun(t *testing.T, l ManagedLoop, session, run string, req Request) *pendingRun { //nolint:gocritic // as the interface
	t.Helper()
	ctx, cancel := context.WithCancel(testCtx(t))
	p := &pendingRun{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.res, p.err = l.Run(ctx, session, run, req)
	}()
	t.Cleanup(func() { cancel(); <-p.done })
	return p
}

func (p *pendingRun) wait(t *testing.T) *Response {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(testTimeout):
		t.Fatal("Run did not return")
	}
	if p.err != nil {
		t.Fatalf("Run: %v", p.err)
	}
	return p.res
}

func (p *pendingRun) running(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		t.Fatalf("Run returned too early: %+v, %v", p.res, p.err)
	default:
	}
}

func mustRun(t *testing.T, l ManagedLoop, session, run string, req Request) *Response { //nolint:gocritic // as the interface
	t.Helper()
	res, err := l.Run(testCtx(t), session, run, req)
	if err != nil {
		t.Fatalf("Run(%s): %v", run, err)
	}
	return res
}

func mustStop(t *testing.T, l ManagedLoop, session, run string, results ...message.ToolResultBlock) {
	t.Helper()
	if err := l.Stop(testCtx(t), session, run, results...); err != nil {
		t.Fatalf("Stop(%s): %v", run, err)
	}
}

func mustLog(t *testing.T, l ManagedLoop, session string, q LogQuery) []LogEntry { //nolint:gocritic // as the interface
	t.Helper()
	log, err := l.Log(testCtx(t), session, q)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	return log
}

// lines writes a log as "run kind detail".
func lines(log []LogEntry) []string {
	var out []string
	for i := range log {
		e := &log[i]
		s := e.Run + " " + e.Kind
		switch e.Kind {
		case KindInput, KindModel, KindSummary:
			s += " " + render([]*message.Msg{e.Msg})
		case KindStart:
			s += " " + e.Call
		case KindResult:
			s += " " + e.Call + "=" + fmt.Sprint(e.Msg.Content[0].(message.ToolResultBlock).Output)
		case KindEnd:
			s += " " + string(e.End)
			if e.TakenBy != "" {
				s += " by " + e.TakenBy
			}
		}
		out = append(out, s)
	}
	return out
}

func wantLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(testTimeout); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func reached(t *testing.T, g *gate) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(testTimeout):
		t.Fatal("the call never started")
	}
}

// waiting waits until a caller waits for the run, so that its input is in the
// log and the open run may take it.
func waiting(t *testing.T, s *Server, session, run string) {
	t.Helper()
	eventually(t, "a caller waits for "+run, func() bool {
		s.mu.Lock()
		ses := s.sessions[session]
		s.mu.Unlock()
		if ses == nil {
			return false
		}
		ses.mu.Lock()
		defer ses.mu.Unlock()
		return ses.st != nil && ses.st.runs[run] != nil && len(ses.st.runs[run].waiters) > 0
	})
}

// idle waits until nothing works on the session any more.
func idle(t *testing.T, s *Server, session string) {
	t.Helper()
	eventually(t, "session "+session+" is idle", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.sessions[session] == nil
	})
}

func wantEnd(t *testing.T, res *Response, end types.ReplyFinishedReason, text string) {
	t.Helper()
	if res.End != end || res.Text != text {
		t.Errorf("got end %q, text %q, error %q; want end %q, text %q", res.End, res.Text, res.Error, end, text)
	}
}

func result(id, output string) message.ToolResultBlock {
	return message.ToolResultBlock{Type: "tool_result", ID: id, Output: output, State: message.ToolResultSuccess}
}

func callerTools(names ...string) []model.ToolSchema {
	var out []model.ToolSchema
	for _, n := range names {
		out = append(out, model.ToolSchema{Type: "function", Function: model.ToolFunction{
			Name: n, Description: "a tool of the caller",
			Parameters: json.RawMessage(`{"type":"object","properties":{"arg":{"type":"string"}}}`),
		}})
	}
	return out
}

// crashStore is a store whose server can crash: from then on, the server's
// writes are lost. Another server can go on with the same log.
type crashStore struct {
	*MemoryStore
	mu      sync.Mutex
	crashed bool
	after   func(rec *record) bool // crash after the append that has such a line
}

var errCrashed = errors.New("the server crashed")

func (c *crashStore) Append(ctx context.Context, session string, owner uint64, ls [][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crashed {
		return errCrashed
	}
	if err := c.MemoryStore.Append(ctx, session, owner, ls); err != nil {
		return err
	}
	recs, err := decode(ls, 0)
	if err != nil {
		return err
	}
	for i := range recs {
		if c.after != nil && c.after(&recs[i]) {
			c.crashed = true
			return errCrashed
		}
	}
	return nil
}
