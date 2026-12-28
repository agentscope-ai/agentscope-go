package realtime

import (
	"context"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// Stream is the minimal streaming interface, used as a placeholder.
//
// Legacy: Client/Stream predate the issue #66 design and are retained for the
// realtime_echo example. New code should use Model/Session (model.go).
type Stream interface {
	Recv() (*message.Msg, error)
	Close() error
}

// Client abstracts a realtime model interface, for example a WebSocket-based
// streaming API.
//
// Legacy placeholder; see Stream.
type Client interface {
	// Start begins a new streaming session using the initial messages.
	Start(ctx context.Context, initMsgs []*message.Msg) (Stream, error)
}
