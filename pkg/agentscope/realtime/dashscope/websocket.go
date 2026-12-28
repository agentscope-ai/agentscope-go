package dashscope

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime"
)

// Dialer is the default realtime.Dialer, backed by github.com/coder/websocket
// (ISC license, context-first API). It is safe for concurrent use.
type Dialer struct {
	HandshakeTimeout time.Duration // default 15s
}

var _ realtime.Dialer = Dialer{}

// Dial opens a WebSocket connection honoring ctx.
func (d Dialer) Dial(ctx context.Context, url string, header http.Header) (realtime.Conn, error) {
	timeout := d.HandshakeTimeout
	if timeout <= 0 {
		timeout = defaultHandshakeTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("realtime: websocket dial: %w", err)
	}
	conn.SetReadLimit(8 << 20)
	return &wsConn{conn: conn}, nil
}

type wsConn struct {
	conn *websocket.Conn
}

func (c *wsConn) WriteMessage(data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

func (c *wsConn) ReadMessage() ([]byte, error) {
	_, data, err := c.conn.Read(context.Background())
	return data, err
}

// Close attempts a normal close handshake bounded to one second, then force
// closes so any pending ReadMessage unblocks promptly even against a silent
// peer. coder/websocket serializes writes and makes Close/CloseNow safe to
// call concurrently with Read and Write.
func (c *wsConn) Close() error {
	done := make(chan struct{})
	go func() {
		_ = c.conn.Close(websocket.StatusNormalClosure, "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return c.conn.CloseNow()
}
