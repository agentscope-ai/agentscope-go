package realtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestGorillaDialerSessionRoundTrip(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api-ws/v1/realtime" {
			t.Errorf("server path = %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("model") != "qwen3-omni-flash-realtime" {
			t.Errorf("model query = %q", r.URL.Query().Get("model"))
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()

		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read session.update: %v", err)
			return
		}
		var update map[string]any
		if err := json.Unmarshal(data, &update); err != nil || update["type"] != "session.update" {
			t.Errorf("first frame = %s (%v)", data, err)
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.updated"}`)); err != nil {
			return
		}

		_, data, err = conn.ReadMessage()
		if err != nil {
			t.Errorf("read append: %v", err)
			return
		}
		var appendFrame struct {
			Type  string `json:"type"`
			Audio string `json:"audio"`
		}
		if err := json.Unmarshal(data, &appendFrame); err != nil {
			t.Errorf("append frame: %v", err)
			return
		}
		decoded, _ := base64.StdEncoding.DecodeString(appendFrame.Audio)
		if appendFrame.Type != "input_audio_buffer.append" || string(decoded) != "hello" {
			t.Errorf("append frame wrong: %s", data)
			return
		}

		replies := []string{
			`{"type":"response.created","response":{"id":"r1"}}`,
			`{"type":"response.audio.delta","delta":"` + base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}) + `"}`,
			`{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":1,"output_tokens":2}}}`,
		}
		for _, reply := range replies {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(reply)); err != nil {
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	client, err := NewSessionClient(&SessionConfig{
		Model:   "qwen3-omni-flash-realtime",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("NewSessionClient: %v", err)
	}
	ctx := context.Background()
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect over real websocket: %v", err)
	}
	defer session.Close()

	if err := session.PushAudio(ctx, []byte("hello")); err != nil {
		t.Fatalf("PushAudio: %v", err)
	}
	events := collectEvents(t, session, 3)
	if events[0].Type != EventResponseCreated {
		t.Errorf("event 0 = %+v", events[0])
	}
	if events[1].Type != EventAudioDelta || !bytes.Equal(events[1].Audio, []byte{0x01, 0x02}) {
		t.Errorf("event 1 = %+v", events[1])
	}
	if events[2].Type != EventResponseDone || events[2].OutputTokens != 2 {
		t.Errorf("event 2 = %+v", events[2])
	}
}

func TestGorillaDialerHandshakeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client, err := NewSessionClient(&SessionConfig{Model: "m", APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewSessionClient: %v", err)
	}
	_, err = client.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "websocket dial") {
		t.Fatalf("expected dial error, got %v", err)
	}
}
