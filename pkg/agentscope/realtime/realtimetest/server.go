// Package realtimetest provides the stage-1 offline fixture harness for the
// realtime model layer (issue #66): a WebSocket test server that replays
// recorded provider frame sequences, plus PCM16 mono WAV helpers for
// WAV-driven audio checks.
//
// PROVISIONAL: draft alignment to issue #66, pending celanwang's confirmation.
//
// It uses github.com/coder/websocket and is opt-in: importing realtime alone
// does not compile it. No live provider is contacted; scripts are recorded or
// synthetic frame sequences. Live-provider runs must be reported separately.
package realtimetest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// Cue is one step of a replay script.
type Cue struct {
	// After waits for a client frame of this type before sending ("" sends
	// immediately after the previous cue).
	After string
	// Send holds recorded server frames (raw JSON) sent in order.
	Send []string
	// Close closes the WebSocket after sending, simulating a disconnect.
	Close bool
}

// Server is a WebSocket test server that replays a recorded frame script and
// records the client frames it receives. Serve one connection at a time.
type Server struct {
	// URL is the http:// base URL to pass as a provider BaseURL.
	URL string

	server *httptest.Server

	mu            sync.Mutex
	received      []map[string]any
	notify        chan struct{}
	conns         map[*websocket.Conn]struct{}
	requestURL    string
	requestHeader http.Header
}

// NewServer starts a fixture server replaying script. It is closed
// automatically via t.Cleanup.
func NewServer(t testing.TB, script ...Cue) *Server {
	t.Helper()
	s := &Server{
		notify: make(chan struct{}),
		conns:  make(map[*websocket.Conn]struct{}),
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requestURL = r.URL.String()
		s.requestHeader = r.Header.Clone()
		s.mu.Unlock()

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()
			_ = conn.CloseNow()
		}()

		recordDone := make(chan struct{})
		go func() {
			defer close(recordDone)
			s.recordLoop(conn)
		}()
		s.replay(conn, script, recordDone)
		<-recordDone
	}))
	s.URL = s.server.URL
	t.Cleanup(s.Close)
	return s
}

func (s *Server) recordLoop(conn *websocket.Conn) {
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			frame = map[string]any{"_raw": string(data)}
		}
		s.mu.Lock()
		s.received = append(s.received, frame)
		close(s.notify)
		s.notify = make(chan struct{})
		s.mu.Unlock()
	}
}

func (s *Server) replay(conn *websocket.Conn, script []Cue, recordDone <-chan struct{}) {
	s.mu.Lock()
	cursor := len(s.received)
	s.mu.Unlock()
	for _, cue := range script {
		if cue.After != "" {
			var ok bool
			cursor, ok = s.waitFor(cue.After, cursor, recordDone)
			if !ok {
				return
			}
		}
		for _, frame := range cue.Send {
			if err := conn.Write(context.Background(), websocket.MessageText, []byte(frame)); err != nil {
				return
			}
		}
		if cue.Close {
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

func (s *Server) waitFor(frameType string, cursor int, recordDone <-chan struct{}) (int, bool) {
	for {
		s.mu.Lock()
		for index := cursor; index < len(s.received); index++ {
			if kind, _ := s.received[index]["type"].(string); kind == frameType {
				s.mu.Unlock()
				return index + 1, true
			}
		}
		notify := s.notify
		s.mu.Unlock()
		select {
		case <-recordDone:
			return cursor, false
		case <-notify:
		}
	}
}

// Received returns a copy of the client frames received so far, in order.
func (s *Server) Received() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.received...)
}

// RequestURL returns the path and query of the most recent upgrade request.
func (s *Server) RequestURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestURL
}

// RequestHeader returns a copy of the most recent upgrade request's headers.
func (s *Server) RequestHeader() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestHeader.Clone()
}

// Close shuts down the server and any live connection.
func (s *Server) Close() {
	s.mu.Lock()
	for conn := range s.conns {
		_ = conn.CloseNow()
	}
	s.mu.Unlock()
	s.server.Close()
}
