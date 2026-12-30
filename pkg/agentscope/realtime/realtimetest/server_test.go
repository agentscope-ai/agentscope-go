package realtimetest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialFixture(t *testing.T, server *Server, path string, header http.Header) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + path
	conn, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatalf("dial fixture: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func sendFrame(t *testing.T, conn *websocket.Conn, payload string) {
	t.Helper()
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(payload)); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readFrame(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, data, err := conn.Read(context.Background())
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("decode frame %s: %v", data, err)
	}
	return frame
}

func TestServerReplaysScript(t *testing.T) {
	server := NewServer(t,
		Cue{After: "session.update", Send: []string{
			`{"type":"session.updated"}`,
			`{"type":"response.created","response":{"id":"r1"}}`,
		}},
	)
	conn := dialFixture(t, server, "", nil)
	sendFrame(t, conn, `{"type":"session.update"}`)
	if got := readFrame(t, conn)["type"]; got != "session.updated" {
		t.Errorf("first frame = %v", got)
	}
	if got := readFrame(t, conn)["type"]; got != "response.created" {
		t.Errorf("second frame = %v", got)
	}
}

func TestServerWaitsForCue(t *testing.T) {
	server := NewServer(t,
		Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
		Cue{After: "input_audio_buffer.commit", Send: []string{`{"type":"response.created"}`}},
	)
	conn := dialFixture(t, server, "", nil)
	sendFrame(t, conn, `{"type":"session.update"}`)
	if got := readFrame(t, conn)["type"]; got != "session.updated" {
		t.Fatalf("handshake frame = %v", got)
	}

	frames := make(chan map[string]any, 1)
	go func() {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var frame map[string]any
		if json.Unmarshal(data, &frame) == nil {
			frames <- frame
		}
	}()
	select {
	case frame := <-frames:
		t.Errorf("expected no frame before the commit cue, got %v", frame)
	case <-time.After(100 * time.Millisecond):
	}

	sendFrame(t, conn, `{"type":"input_audio_buffer.commit"}`)
	select {
	case frame := <-frames:
		if frame["type"] != "response.created" {
			t.Errorf("post-commit frame = %v", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the post-commit frame")
	}
}

func TestServerDisconnect(t *testing.T) {
	server := NewServer(t,
		Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}, Close: true},
	)
	conn := dialFixture(t, server, "", nil)
	sendFrame(t, conn, `{"type":"session.update"}`)
	if got := readFrame(t, conn)["type"]; got != "session.updated" {
		t.Fatalf("handshake frame = %v", got)
	}
	if _, _, err := conn.Read(context.Background()); err == nil {
		t.Error("expected close after disconnect cue")
	}
}

func TestServerRecordsClientFrames(t *testing.T) {
	server := NewServer(t,
		Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
	)
	conn := dialFixture(t, server, "", nil)
	sendFrame(t, conn, `{"type":"session.update"}`)
	sendFrame(t, conn, `{"type":"input_audio_buffer.append","audio":"aGk="}`)
	readFrame(t, conn)

	deadline := time.Now().Add(2 * time.Second)
	for len(server.Received()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	received := server.Received()
	if len(received) != 2 || received[0]["type"] != "session.update" || received[1]["type"] != "input_audio_buffer.append" {
		t.Fatalf("received = %v", received)
	}
}

func TestServerRequestMetadata(t *testing.T) {
	server := NewServer(t,
		Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
	)
	header := http.Header{"Authorization": {"Bearer test-key"}}
	conn := dialFixture(t, server, "/api-ws/v1/realtime?model=m", header)
	sendFrame(t, conn, `{"type":"session.update"}`)
	readFrame(t, conn)

	if got := server.RequestURL(); got != "/api-ws/v1/realtime?model=m" {
		t.Errorf("request URL = %q", got)
	}
	if got := server.RequestHeader().Get("Authorization"); got != "Bearer test-key" {
		t.Errorf("Authorization = %q", got)
	}
}
