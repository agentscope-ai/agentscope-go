package managedloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// Agent is a plain agent registered on a Server.
type Agent struct {
	// Name is what Request.Agent names. It is also the name of the agent's
	// messages.
	Name   string
	Prompt string
	Model  model.ChatModel
	// ModelConfig sets the retries, the fallback model and the thinking. Only
	// the retries hold for a summary too.
	ModelConfig agent.ModelConfig
	// Tools returns the server's tools for a session. It is called whenever
	// the loop starts or continues a run and for a summary, so it should be
	// cheap: a tool should get its compute when it is called. Nil: no tools.
	Tools func(ctx context.Context, s Session) ([]tool.Tool, error)
	// Permissions returns the rules that a run starts from; the grants of the
	// session are added to them. Nil, or a nil result: permission.ModeDefault
	// without rules, which asks the caller before most tool calls.
	Permissions func() *permission.Context
	// Plan gives the agent the update_plan tool.
	Plan bool
	// MaxSteps is the number of model calls with tools in one run; 0: 20.
	MaxSteps int
	// MaxTokens is the budget of a run: input and output tokens of all its
	// model calls. The loop checks it before each model call, so a run can
	// exceed it by one call. 0: no budget.
	MaxTokens int64
	// Outcome sets Response.Outcome when a run ends by itself. The loop stores
	// the value and does not interpret it. Nil: no outcome.
	Outcome func(*Response) string
}

const defaultMaxSteps = 20

func (a *Agent) maxSteps() int {
	if a.MaxSteps > 0 {
		return a.MaxSteps
	}
	return defaultMaxSteps
}

// Session tells an agent's tools which session they work for.
type Session struct {
	ID   string
	From string // the session that this one started from; empty: none
	Root string // the session where the chain of From began; ID if there is none
}

// Config configures a Server.
type Config struct {
	Store  Store
	Agents []Agent
	// MaxContent is the size in bytes from which a text is long: Response and
	// LogEntry then hold its start and a link to all of it. 0: 16 KiB.
	MaxContent int
	// MaxEntries is the most entries that one Log call returns. 0: 1000.
	MaxEntries int
}

const (
	defaultMaxContent = 16 << 10
	defaultMaxEntries = 1000
	ownerCheck        = 10 * time.Second // while calls wait

	// handoverPrompt asks for the summary that a session with Request.From
	// starts from. The length is only in the prompt: with a hard limit, a
	// summary that is too long would be lost, and the session could not start.
	handoverPrompt = "Another agent will take over a task from this conversation. It sees only your summary. " +
		"Write down what the user wants, what was decided, what is done and what is open, and every name, path and " +
		"value that it needs. Answer with the summary only, in at most 500 words."
	summaryStart = "[Summary of the conversation that this task comes from]:\n"
)

// Server is a ManagedLoop in this process. It trusts its callers: use Guard
// for callers from outside. It is safe for concurrent use.
type Server struct {
	store      Store
	agents     map[string]*Agent
	maxContent int
	maxEntries int
	ownerCheck time.Duration

	mu       sync.Mutex
	sessions map[string]*session
	roots    map[string]string // the root of each started session seen so far; it never changes
}

var _ ManagedLoop = (*Server)(nil)

// NewServer returns a server for the sessions in cfg.Store. Runs that an
// earlier server left open stay paused until their callers call Run again.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("managedloop: Config.Store is nil")
	}
	s := &Server{
		store: cfg.Store, agents: make(map[string]*Agent, len(cfg.Agents)),
		maxContent: cfg.MaxContent, maxEntries: cfg.MaxEntries, ownerCheck: ownerCheck,
		sessions: make(map[string]*session), roots: make(map[string]string),
	}
	if s.maxContent <= 0 {
		s.maxContent = defaultMaxContent
	}
	if s.maxEntries <= 0 {
		s.maxEntries = defaultMaxEntries
	}
	for i := range cfg.Agents {
		a := cfg.Agents[i]
		switch {
		case a.Name == "":
			return nil, fmt.Errorf("managedloop: agent %d has no name", i)
		case a.Model == nil:
			return nil, fmt.Errorf("managedloop: agent %q has no model", a.Name)
		case s.agents[a.Name] != nil:
			return nil, fmt.Errorf("managedloop: agent %q is registered twice", a.Name)
		}
		s.agents[a.Name] = &a
	}
	return s, nil
}

// allowFunc decides whether the caller may use the sessions that started, over
// any number of steps, from root. A nil allowFunc allows everything.
type allowFunc func(ctx context.Context, root string) error

// Run implements ManagedLoop.
func (s *Server) Run(ctx context.Context, session, run string, req Request) (*Response, error) { //nolint:gocritic // the interface passes Request by value
	return s.run(ctx, session, run, &req, nil)
}

// Stop implements ManagedLoop.
func (s *Server) Stop(ctx context.Context, session, run string, results ...message.ToolResultBlock) error {
	return s.stop(ctx, session, run, results, nil)
}

// Summarize implements ManagedLoop. For a run whose input another run took, it
// answers from the conversation up to the end of that other run.
func (s *Server) Summarize(ctx context.Context, session, run, prompt string, maxTokens int) (*Response, error) {
	return s.summarize(ctx, session, run, prompt, maxTokens, nil)
}

// Log implements ManagedLoop.
func (s *Server) Log(ctx context.Context, session string, q LogQuery) ([]LogEntry, error) {
	return s.log(ctx, session, &q, nil)
}

// Open implements ManagedLoop.
func (s *Server) Open(ctx context.Context, session, uri string) (io.ReadCloser, error) {
	return s.open(ctx, session, uri, nil)
}

func (s *Server) run(ctx context.Context, id, key string, req *Request, allow allowFunc) (*Response, error) {
	if id == "" || key == "" {
		return nil, fmt.Errorf("managedloop: run: empty session or run: %w", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := s.authorize(ctx, id, allow)
	if err != nil {
		return nil, err
	}
	if err := checkRequest(req); err != nil {
		return nil, err
	}
	ses := s.hold(id)
	defer s.release(ses)
	for {
		err := ses.register(ctx, key, req, root, allow)
		if err == nil {
			var res *Response
			if res, err = ses.wait(ctx, key, req); err == nil {
				return res, nil
			}
		}
		if !errors.Is(err, errLost) || ctx.Err() != nil {
			return nil, err
		}
	}
}

func (s *Server) stop(ctx context.Context, id, key string, results []message.ToolResultBlock, allow allowFunc) error {
	if id == "" || key == "" {
		return fmt.Errorf("managedloop: stop: empty session or run: %w", ErrInvalid)
	}
	root, err := s.authorize(ctx, id, allow)
	if err != nil {
		return err
	}
	ses := s.hold(id)
	defer s.release(ses)
	for {
		if err := ses.stop(ctx, key, results, root, allow); !errors.Is(err, errLost) || ctx.Err() != nil {
			return err
		}
	}
}

func (s *Server) summarize(ctx context.Context, id, key, prompt string, maxTokens int, allow allowFunc) (*Response, error) {
	if prompt == "" || maxTokens < 0 {
		return nil, fmt.Errorf("managedloop: summarize: empty prompt or negative maxTokens: %w", ErrInvalid)
	}
	root, err := s.authorize(ctx, id, allow)
	if err != nil {
		return nil, err
	}
	st, err := s.read(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.stillAllowed(ctx, id, root, allow); err != nil {
		return nil, err
	}
	return s.summary(ctx, st, key, prompt, maxTokens)
}

func (s *Server) log(ctx context.Context, id string, q *LogQuery, allow allowFunc) ([]LogEntry, error) {
	root, err := s.authorize(ctx, id, allow)
	if err != nil {
		return nil, err
	}
	limit := s.maxEntries
	if q.Limit > 0 && q.Limit < limit {
		limit = q.Limit
	}
	var out []LogEntry
	for after, more := q.After, true; more; after += logPage {
		// One page at a time: most readers want only the last few entries.
		lines, err := s.store.Read(ctx, id, after, logPage)
		if err != nil {
			return nil, err
		}
		recs, err := decode(lines, after)
		if err != nil {
			return nil, err
		}
		more = len(lines) == logPage
		for i := range recs {
			if !q.wants(&recs[i]) {
				continue
			}
			if len(out) == limit {
				more = false
				break
			}
			out = append(out, s.entry(id, &recs[i]))
		}
	}
	if len(out) == 0 {
		// Nothing new, or no such session.
		first, err := s.store.Read(ctx, id, 0, 1)
		if err != nil {
			return nil, err
		}
		if len(first) == 0 {
			return nil, noSession(id)
		}
	}
	if err := s.stillAllowed(ctx, id, root, allow); err != nil {
		return nil, err
	}
	return out, nil
}

const logPage = 256

func (q *LogQuery) wants(rec *record) bool {
	return rec.visible() &&
		(q.Run == "" || (rec.Run == q.Run && rec.Kind != KindAsk)) &&
		(len(q.Kinds) == 0 || slices.Contains(q.Kinds, rec.Kind))
}

func (s *Server) entry(id string, rec *record) LogEntry {
	e := LogEntry{
		Seq: rec.seq, Run: rec.Run, Kind: rec.Kind, Call: rec.Call, Plan: rec.Plan, End: rec.End, TakenBy: rec.TakenBy,
	}
	if rec.Kind == KindEnd {
		e.Error = rec.Error
	}
	if rec.Msg != nil {
		e.Msg, e.Links = cut(id, rec.seq, rec.Msg, s.maxContent)
	}
	return e
}

func (s *Server) open(ctx context.Context, id, uri string, allow allowFunc) (io.ReadCloser, error) {
	root, err := s.authorize(ctx, id, allow)
	if err != nil {
		return nil, err
	}
	content, err := openLink(ctx, s.store, id, uri)
	if err != nil {
		return nil, err
	}
	if err := s.stillAllowed(ctx, id, root, allow); err != nil {
		return nil, err
	}
	return content, nil
}

func noSession(id string) error {
	return fmt.Errorf("managedloop: session %q: %w", id, ErrNotFound)
}

// read builds the state of a session from the store. It claims nothing, so it
// does not disturb the loop that owns the session.
func (s *Server) read(ctx context.Context, id string) (*state, error) {
	lines, err := s.store.Read(ctx, id, 0, 0)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, noSession(id)
	}
	recs, err := decode(lines, 0)
	if err != nil {
		return nil, err
	}
	st := newState(id)
	st.apply(recs...)
	return st, nil
}

// authorize asks allow about the session where id's chain of From began, and
// returns that session. A session that has not started yet is its own root.
func (s *Server) authorize(ctx context.Context, id string, allow allowFunc) (root string, err error) {
	if allow == nil {
		return "", nil
	}
	if root, err = s.root(ctx, id); err != nil {
		return "", err
	}
	return root, allow(ctx, root)
}

// stillAllowed asks again if the session, which did not exist when the caller
// was checked against root, has meanwhile started from another one. A call that
// only reads makes this check after it has read.
func (s *Server) stillAllowed(ctx context.Context, id, root string, allow allowFunc) error {
	if allow == nil {
		return nil
	}
	now, err := s.root(ctx, id)
	if err != nil || now == root {
		return err
	}
	return allow(ctx, now)
}

func (s *Server) root(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	root, ok := s.roots[id]
	s.mu.Unlock()
	if ok {
		return root, nil
	}
	st, err := s.read(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return id, nil
	}
	if err != nil {
		return "", err
	}
	if st.started {
		s.mu.Lock()
		s.roots[id] = st.root
		s.mu.Unlock()
	}
	return st.root, nil
}

// hold returns the session's object and keeps it in memory until release.
func (s *Server) hold(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses := s.sessions[id]
	if ses == nil {
		ses = newSession(s, id)
		s.sessions[id] = ses
	}
	ses.holds++
	return ses
}

func (s *Server) release(ses *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses.holds--
	if ses.holds == 0 {
		// Everything that matters is in the log. The next call reads it again.
		delete(s.sessions, ses.id)
	}
}

// summary asks the agent of a run for a text about the conversation up to the
// end of that run.
func (s *Server) summary(ctx context.Context, st *state, key, prompt string, maxTokens int) (*Response, error) {
	r := st.runs[key]
	for r != nil && r.takenBy != "" {
		r = st.runs[r.takenBy]
	}
	if r == nil {
		return nil, fmt.Errorf("managedloop: session %q, run %q: %w", st.id, key, ErrNotFound)
	}
	if !r.ended {
		return nil, fmt.Errorf("managedloop: session %q, run %q: %w", st.id, r.key, ErrRunOpen)
	}
	def := s.agents[r.agent]
	if def == nil {
		return nil, unknownAgent(r.agent)
	}
	// No tool runs. The schemas are there for the provider's prompt cache, so
	// tools of the caller that the run could not use are left out.
	tk, err := s.toolkit(ctx, def, st, r.tools)
	if bad := (*badToolsError)(nil); errors.As(err, &bad) {
		tk, err = s.toolkit(ctx, def, st, nil)
	}
	if err != nil {
		return nil, err
	}
	msgs := append([]*message.Msg{message.SystemMsg(def.Name, def.Prompt)},
		st.conversation(r.endSeq, "The tool call was still running at this point.")...)
	ua := agent.NewUnifiedAgent(def.Name, def.Prompt, def.Model, agent.WithModelConfig(def.ModelConfig))
	res, err := ua.ForkSummary(ctx, &agent.ForkSnapshot{Messages: msgs, Tools: tk.GetToolSchemas()},
		agent.ForkRequest{Prompt: prompt, MaxTokens: maxTokens})
	if err != nil {
		return nil, fmt.Errorf("managedloop: summarize: %w", err)
	}
	return &Response{Text: res.Text, End: types.ReplyCompleted, Usage: res.Usage, UsageComplete: res.Usage != nil}, nil
}

// handover returns the first message of a session that starts from another one:
// a summary up to the end of its run last.
func (s *Server) handover(ctx context.Context, from, last string) (*message.Msg, *model.ChatUsage, error) {
	st, err := s.read(ctx, from)
	if err != nil {
		return nil, nil, err
	}
	res, err := s.summary(ctx, st, last, handoverPrompt, 0)
	if err != nil {
		return nil, nil, err
	}
	return message.UserMsg(st.runs[last].agent, summaryStart+res.Text), res.Usage, nil
}

func unknownAgent(name string) error {
	return fmt.Errorf("managedloop: no agent %q is registered: %w", name, ErrInvalid)
}

// toolkit returns the server's tools for the session and the caller's tools.
// The caller cannot replace a tool of the server.
func (s *Server) toolkit(ctx context.Context, def *Agent, st *state, caller []model.ToolSchema) (*tool.Toolkit, error) {
	var tools []tool.Tool
	if def.Tools != nil {
		var err error
		if tools, err = def.Tools(ctx, Session{ID: st.id, From: st.from, Root: st.root}); err != nil {
			return nil, fmt.Errorf("managedloop: tools of agent %q: %w", def.Name, err)
		}
	}
	names := make(map[string]bool, len(tools)+len(caller))
	for _, t := range tools {
		if t.IsExternalTool() {
			return nil, &badToolsError{fmt.Sprintf("the server's tool %q is external: nobody would run it", t.Name())}
		}
		if names[t.Name()] {
			return nil, &badToolsError{fmt.Sprintf("the server has two tools named %q", t.Name())}
		}
		names[t.Name()] = true
	}
	if def.Plan {
		names[planToolName] = true
	}
	for i := range caller {
		f := &caller[i].Function
		if names[f.Name] {
			return nil, &badToolsError{fmt.Sprintf("the caller's tool %q has the name of another tool", f.Name)}
		}
		names[f.Name] = true
		tools = append(tools, newCallerTool(f))
	}
	return tool.NewToolkit(tools...), nil
}

const planToolName = "update_plan"

// badToolsError ends the run: the same key always has the same tools, so
// trying again cannot help.
type badToolsError struct{ msg string }

func (e *badToolsError) Error() string { return "managedloop: " + e.msg }

// callerTool is a tool that the caller runs.
type callerTool struct{ tool.BaseTool }

func newCallerTool(f *model.ToolFunction) *callerTool {
	t := &callerTool{}
	t.ToolName, t.ToolDescription, t.ToolSchema = f.Name, f.Description, f.Parameters
	if len(t.ToolSchema) == 0 || string(t.ToolSchema) == "null" { // null: from the log
		t.ToolSchema = json.RawMessage(`{"type":"object"}`)
	}
	return t
}

// IsExternalTool makes the agent hand the call over.
func (t *callerTool) IsExternalTool() bool { return true }

// CheckPermissions allows the call: whoever runs the tool checks it, and can
// refuse it or ask a person first. Deny and ask rules of the agent still apply.
func (t *callerTool) CheckPermissions(map[string]any, *permission.Context) permission.Decision {
	return permission.Decision{Behavior: permission.BehaviorAllow, Message: "the caller checks its own tools"}
}

// checkRequest rejects what could never run, before anything is written.
func checkRequest(req *Request) error {
	for i, m := range req.Input {
		if err := checkInput(m); err != nil {
			return fmt.Errorf("managedloop: input %d: %w: %w", i, err, ErrInvalid)
		}
	}
	for i := range req.Tools {
		if req.Tools[i].Function.Name == "" {
			return fmt.Errorf("managedloop: tool %d has no name: %w", i, ErrInvalid)
		}
	}
	return nil
}

func checkInput(m *message.Msg) error {
	if m == nil {
		return errors.New("nil message")
	}
	if m.Role == message.RoleSystem {
		return errors.New("a system message is not allowed")
	}
	if len(m.Content) == 0 {
		return errors.New("empty message")
	}
	for _, b := range m.Content {
		if b == nil {
			return errors.New("nil block")
		}
		switch b.GetType() {
		case message.ContentBlockToolCall, message.ContentBlockToolResult,
			message.ContentBlockThinking, message.ContentBlockRedactedThinking:
			return fmt.Errorf("a %s block is not allowed", b.GetType())
		}
	}
	return nil
}

// rulesOf converts the rules of a confirmation. They are permission.Rule
// values, or JSON objects if they came over a network.
func rulesOf(c *event.ConfirmResult) ([]permission.Rule, error) {
	var rules []permission.Rule
	for _, r := range c.Rules {
		rule, ok := r.(permission.Rule)
		if !ok {
			raw, err := json.Marshal(r)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &rule); err != nil {
				return nil, err
			}
		}
		if rule.ToolName == "" || rule.Behavior == "" {
			return nil, errors.New("a permission rule needs a tool name and a behavior")
		}
		rules = append(rules, rule)
	}
	return rules, nil
}
