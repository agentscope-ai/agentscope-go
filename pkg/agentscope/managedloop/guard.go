package managedloop

import (
	"context"
	"errors"
	"io"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// Access is what a connection layer knows about its callers.
type Access struct {
	// Caller returns the name of the caller that ctx belongs to, and false if
	// nobody is signed in.
	Caller func(ctx context.Context) (caller string, ok bool)
	// MayUse reports whether the caller may use a session. It is asked about
	// sessions that callers start by themselves, and also about one that does
	// not exist yet, because Run would create it. For a session with
	// Request.From it is asked about the session where that chain began,
	// except when the session is created: then it is asked about both. It must
	// not call the loop.
	MayUse func(ctx context.Context, caller, session string) (bool, error)
}

// Guard returns a ManagedLoop that lets callers use only their own sessions:
//
//   - A caller that is not signed in gets ErrNotSignedIn from every call.
//   - Whoever may use a session may use the sessions that started from it.
//     Nobody else may.
//   - Any other caller gets ErrNotAllowed, also if the session does not exist.
//     Knowing a session, a run key or a URI is not enough. Nothing is written,
//     and an open run goes on.
//
// The check and the session's work are one step: a session cannot change hands
// between them.
func Guard(s *Server, a Access) (ManagedLoop, error) {
	if s == nil || a.Caller == nil || a.MayUse == nil {
		return nil, errors.New("managedloop: Guard needs a Server, Access.Caller and Access.MayUse")
	}
	return &guard{s: s, a: a}, nil
}

type guard struct {
	s *Server
	a Access
}

func (g *guard) allow(ctx context.Context) (allowFunc, error) {
	caller, ok := g.a.Caller(ctx)
	if !ok {
		return nil, ErrNotSignedIn
	}
	return func(ctx context.Context, root string) error {
		ok, err := g.a.MayUse(ctx, caller, root)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotAllowed
		}
		return nil
	}, nil
}

func (g *guard) Run(ctx context.Context, session, run string, req Request) (*Response, error) { //nolint:gocritic // the interface passes Request by value
	allow, err := g.allow(ctx)
	if err != nil {
		return nil, err
	}
	return g.s.run(ctx, session, run, &req, allow)
}

func (g *guard) Stop(ctx context.Context, session, run string, results ...message.ToolResultBlock) error {
	allow, err := g.allow(ctx)
	if err != nil {
		return err
	}
	return g.s.stop(ctx, session, run, results, allow)
}

func (g *guard) Summarize(ctx context.Context, session, run, prompt string, maxTokens int) (*Response, error) {
	allow, err := g.allow(ctx)
	if err != nil {
		return nil, err
	}
	return g.s.summarize(ctx, session, run, prompt, maxTokens, allow)
}

func (g *guard) Log(ctx context.Context, session string, q LogQuery) ([]LogEntry, error) {
	allow, err := g.allow(ctx)
	if err != nil {
		return nil, err
	}
	return g.s.log(ctx, session, &q, allow)
}

func (g *guard) Open(ctx context.Context, session, uri string) (io.ReadCloser, error) {
	allow, err := g.allow(ctx)
	if err != nil {
		return nil, err
	}
	return g.s.open(ctx, session, uri, allow)
}
