package managedloop

import (
	"context"
	"errors"
	"io"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// ManagedLoop runs agents on a server. A session has one main conversation and does one run at a time.
type ManagedLoop interface {
	// Run waits until the agent has finished or needs the caller. The caller chooses the run's key.
	// Repeating a call is safe: the same key always means the same run.
	//
	// Canceling ctx does not abort the run. It pauses the run after its current step, and so does a
	// deadline of ctx that expires. The next call with the same key continues it. Only Stop ends a
	// run early.
	Run(ctx context.Context, session, run string, req Request) (*Response, error)
	// Stop ends a run at once and keeps the results passed with it. A server tool that is still
	// running is canceled, and the next run waits until it has returned.
	Stop(ctx context.Context, session, run string, results ...message.ToolResultBlock) error
	// Summarize answers a prompt from the conversation up to the end of a run, and changes nothing.
	// It fails while that run is open.
	Summarize(ctx context.Context, session, run, prompt string, maxTokens int) (*Response, error)
	// Log reads a part of the session's log and returns at once. The reader decides what it reads
	// and how much. It can be called at any time and does not touch a run.
	Log(ctx context.Context, session string, q LogQuery) ([]LogEntry, error)
	// Open reads the content behind a link of this session.
	Open(ctx context.Context, session, uri string) (io.ReadCloser, error)
}

// Request starts a run or continues it. Only the first call with a key sets
// Agent, Tools, Input and Steer; later values are ignored.
type Request struct {
	From    string                    // the session that a new session starts from; ignored if the session exists
	Agent   string                    // registered on the server: a plain agent, a goal or a workflow
	Tools   []model.ToolSchema        // tools that the caller runs
	Input   []*message.Msg            // starts the run
	Steer   bool                      // the open run may take Input at its next step; otherwise this run waits its turn
	Results []message.ToolResultBlock // for Response.Calls
	Confirm []event.ConfirmResult     // for Response.Asks
}

// Response says how far a run is. Text, Links and Usage cover the whole run so
// far. A run that failed is a Response with Error, not a Go error.
type Response struct {
	Text    string                    // what the agent wrote in this run
	Links   []Link                    // large content, which stays on the server
	Calls   []message.ToolCallBlock   // the caller runs these, then calls Run again
	Asks    []message.ToolCallBlock   // the caller approves or refuses these, then calls Run again
	End     types.ReplyFinishedReason // empty while the run is open
	Outcome string                    // set by the registered agent, for example a goal's "passed" or "exhausted"
	TakenBy string                    // the run that took Input and answers it; empty: this run answers it itself
	Error   string
	Usage   *model.ChatUsage
	// UsageComplete is false if Usage misses a model call, for example one that a crash cut off.
	UsageComplete bool
}

// LogQuery chooses the entries that Log returns.
type LogQuery struct {
	After uint64   // only entries after this number
	Run   string   // empty: every run
	Kinds []string // empty: every kind
	Limit int      // at most this many; 0: the server's own limit, which always applies
}

// The kinds of a LogEntry.
const (
	KindInput   = "input"   // a message that starts a run or steers another one
	KindModel   = "model"   // a finished model answer
	KindStart   = "start"   // a server tool is about to run
	KindResult  = "result"  // the result of a tool call
	KindSummary = "summary" // a summary that the conversation continues from
	KindPlan    = "plan"    // the plan after a change
	KindAsk     = "ask"     // a background session that waits for an approval
	KindEnd     = "end"     // a run, or a step of LogEntry.Agent, has ended
)

// LogEntry is one entry of a session's log as a reader sees it. Entries come
// in the order of Seq and never change. Seq can have gaps.
type LogEntry struct {
	Seq     uint64
	Run     string
	Agent   string                    // a goal's verifier or an agent of a workflow; empty: the main conversation
	Kind    string                    // input, model, start, result, summary, plan, ask, end
	Msg     *message.Msg              // input, model, result, summary, ask; long content is cut
	Links   []Link                    // the content that was cut
	Call    string                    // start, result: the ID of the tool call
	Plan    []tool.PlanItem           // plan: the whole plan after a change
	End     types.ReplyFinishedReason // end
	TakenBy string                    // end: the run that took the input of this run
	Error   string                    // end
	// Session is set only for ask: the background session that waits. Run is then a run of that session.
	Session string
}

// Link names content that stays on the server. It always names the same
// content and works as long as its session exists.
type Link struct {
	URI     string
	Summary string
	Size    int64
}

var (
	// ErrInvalid is wrapped by the error for a request that cannot be served
	// as it is written.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound is wrapped by the error for a session, run or link that
	// does not exist.
	ErrNotFound = errors.New("not found")
	// ErrRunOpen is returned by Summarize while the run has not ended.
	ErrRunOpen = errors.New("the run is still open")
	// ErrNotOwner is returned by a Store when a newer owner has claimed the
	// session, and by the calls that wait for a run of that session.
	ErrNotOwner = errors.New("another loop owns the session")
	// ErrNotSignedIn is returned by Guard for a caller that is not signed in.
	ErrNotSignedIn = errors.New("the caller is not signed in")
	// ErrNotAllowed is returned by Guard for a session that the caller may
	// not use. It does not say whether the session exists.
	ErrNotAllowed = errors.New("the caller may not use this session")
)
