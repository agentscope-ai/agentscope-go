package realtime

import (
	"context"
	"net/http"
)

// Conn is the bounded WebSocket transport used by a session. WriteMessage is
// called under the session's write lock; ReadMessage has a single reader.
// Close must unblock any pending ReadMessage.
type Conn interface {
	WriteMessage(data []byte) error
	ReadMessage() ([]byte, error)
	Close() error
}

// Dialer opens a transport connection. Implementations must honor ctx.
// Default implementations live in provider subpackages (for example
// dashscope.Dialer) so this package carries no WebSocket dependency.
type Dialer interface {
	Dial(ctx context.Context, url string, header http.Header) (Conn, error)
}
