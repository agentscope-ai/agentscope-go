package dashscope

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime"
)

type fakeConn struct {
	mu       sync.Mutex
	frames   []map[string]any
	onWrite  func(map[string]any)
	writeErr error

	incoming  chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		incoming: make(chan []byte, 32),
		closed:   make(chan struct{}),
	}
}

func (f *fakeConn) WriteMessage(data []byte) error {
	select {
	case <-f.closed:
		return errors.New("fake conn closed")
	default:
	}
	if f.writeErr != nil {
		return f.writeErr
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		return err
	}
	f.mu.Lock()
	f.frames = append(f.frames, frame)
	hook := f.onWrite
	f.mu.Unlock()
	if hook != nil {
		hook(frame)
	}
	return nil
}

func (f *fakeConn) ReadMessage() ([]byte, error) {
	select {
	case data := <-f.incoming:
		return data, nil
	case <-f.closed:
		return nil, errors.New("fake conn closed")
	}
}

func (f *fakeConn) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeConn) push(payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	select {
	case f.incoming <- data:
	case <-f.closed:
	}
}

func (f *fakeConn) written() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.frames...)
}

type fakeDialer struct {
	conn   *fakeConn
	err    error
	url    string
	header http.Header
}

func (d *fakeDialer) Dial(_ context.Context, url string, header http.Header) (realtime.Conn, error) {
	d.url = url
	d.header = header
	if d.err != nil {
		return nil, d.err
	}
	return d.conn, nil
}

func connectFakeSession(t *testing.T, mutate func(*Config)) (realtime.Session, *fakeConn, *fakeDialer) {
	t.Helper()
	conn := newFakeConn()
	conn.onWrite = func(frame map[string]any) {
		if frame["type"] == "session.update" {
			conn.push(map[string]any{"type": "session.updated"})
		}
	}
	cfg := Config{
		Model:           "qwen3-omni-flash-realtime",
		APIKey:          "test-key",
		Dialer:          &fakeDialer{conn: conn},
		TranscribeInput: true,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	dialer := cfg.Dialer.(*fakeDialer)
	client, err := NewClient(&cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	session, err := client.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session, conn, dialer
}

func collectEvents(t *testing.T, session realtime.Session, count int) []realtime.Event {
	t.Helper()
	events := make([]realtime.Event, 0, count)
	deadline := time.After(5 * time.Second)
	for len(events) < count {
		select {
		case event, ok := <-session.Events():
			if !ok {
				t.Fatalf("event channel closed after %d events, want %d", len(events), count)
			}
			events = append(events, event)
		case <-deadline:
			t.Fatalf("timed out after %d events, want %d", len(events), count)
		}
	}
	return events
}

func TestNewClientValidation(t *testing.T) {
	if _, err := NewClient(&Config{Model: "m"}); err == nil {
		t.Error("expected error for missing API key")
	}
	if _, err := NewClient(&Config{APIKey: "k"}); err == nil {
		t.Error("expected error for missing model")
	}
	if _, err := NewClient(&Config{APIKey: "k", Model: "m", TurnDetection: "magic"}); err == nil {
		t.Error("expected error for invalid turn detection")
	}
}

func TestEndpointURL(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{"https://dashscope.aliyuncs.com", "wss://dashscope.aliyuncs.com/api-ws/v1/realtime?model=m"},
		{"http://127.0.0.1:8080", "ws://127.0.0.1:8080/api-ws/v1/realtime?model=m"},
		{"wss://example.com/ignored", "wss://example.com/api-ws/v1/realtime?model=m"},
	}
	for _, tc := range cases {
		got, err := endpointURL(tc.base, "m")
		if err != nil || got != tc.want {
			t.Errorf("endpointURL(%q) = %q, %v; want %q", tc.base, got, err, tc.want)
		}
	}
	if _, err := endpointURL("ftp://example.com", "m"); err == nil {
		t.Error("expected error for unsupported scheme")
	}
	if _, err := endpointURL("not a url", "m"); err == nil {
		t.Error("expected error for invalid URL")
	}
}

func TestSessionConnectHandshake(t *testing.T) {
	session, conn, dialer := connectFakeSession(t, func(cfg *Config) {
		cfg.Instructions = "be brief"
		cfg.Voice = "Chelsie"
	})
	if session.OutputSampleRate() != DefaultOutputSampleRate {
		t.Errorf("OutputSampleRate = %d", session.OutputSampleRate())
	}
	if session.InputSampleRate() != DefaultInputSampleRate {
		t.Errorf("InputSampleRate = %d", session.InputSampleRate())
	}
	if dialer.url != "wss://dashscope.aliyuncs.com/api-ws/v1/realtime?model=qwen3-omni-flash-realtime" {
		t.Errorf("dial url = %q", dialer.url)
	}
	if dialer.header.Get("Authorization") != "Bearer test-key" || dialer.header.Get("X-DashScope-DataInspection") != "disable" {
		t.Errorf("dial headers = %v", dialer.header)
	}
	frames := conn.written()
	if len(frames) != 1 || frames[0]["type"] != "session.update" {
		t.Fatalf("expected one session.update frame, got %v", frames)
	}
	sessionPayload := frames[0]["session"].(map[string]any)
	if sessionPayload["instructions"] != "be brief" || sessionPayload["voice"] != "Chelsie" ||
		sessionPayload["input_audio_format"] != "pcm" || sessionPayload["output_audio_format"] != "pcm" {
		t.Errorf("session payload wrong: %v", sessionPayload)
	}
	turnDetection := sessionPayload["turn_detection"].(map[string]any)
	if turnDetection["type"] != "server_vad" || turnDetection["threshold"] != 0.5 || turnDetection["silence_duration_ms"] != float64(800) {
		t.Errorf("turn detection wrong: %v", turnDetection)
	}
	transcription := sessionPayload["input_audio_transcription"].(map[string]any)
	if transcription["model"] != "qwen3-asr-flash-realtime" {
		t.Errorf("input transcription wrong: %v", transcription)
	}
}

func TestSessionTurnDetectionNone(t *testing.T) {
	_, conn, _ := connectFakeSession(t, func(cfg *Config) {
		cfg.TurnDetection = "none"
		cfg.TranscribeInput = false
	})
	sessionPayload := conn.written()[0]["session"].(map[string]any)
	if sessionPayload["turn_detection"] != nil {
		t.Errorf("turn_detection should be null, got %v", sessionPayload["turn_detection"])
	}
	if _, ok := sessionPayload["input_audio_transcription"]; ok {
		t.Error("input transcription should be omitted when disabled")
	}
}

func TestSessionToolsInSessionUpdate(t *testing.T) {
	_, conn, _ := connectFakeSession(t, func(cfg *Config) {
		cfg.Tools = []map[string]any{{"type": "function", "name": "lookup"}}
	})
	sessionPayload := conn.written()[0]["session"].(map[string]any)
	tools, ok := sessionPayload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected one tool in session.update, got %v", sessionPayload["tools"])
	}
}

func TestSessionPushAudioAndEventStream(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	ctx := context.Background()
	pcm := []byte{0x01, 0x02, 0x03, 0x04}
	if err := session.PushAudio(ctx, pcm); err != nil {
		t.Fatalf("PushAudio: %v", err)
	}
	frames := conn.written()
	appendFrame := frames[len(frames)-1]
	if appendFrame["type"] != "input_audio_buffer.append" ||
		appendFrame["audio"] != base64.StdEncoding.EncodeToString(pcm) {
		t.Fatalf("append frame wrong: %v", appendFrame)
	}

	conn.push(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "u1", "audio_start_ms": 120})
	conn.push(map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "u1", "audio_end_ms": 900})
	conn.push(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "u1", "transcript": "hi there"})
	conn.push(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
	conn.push(map[string]any{"type": "response.audio.delta", "delta": base64.StdEncoding.EncodeToString([]byte{0xAA, 0xBB})})
	conn.push(map[string]any{"type": "response.audio_transcript.delta", "delta": "hello"})
	conn.push(map[string]any{"type": "response.done", "response": map[string]any{"id": "r1", "usage": map[string]any{"input_tokens": 10, "output_tokens": 20}}})

	events := collectEvents(t, session, 7)
	if events[0].Type != realtime.EventSpeechStarted || events[0].AtMS != 120 {
		t.Errorf("speech started event wrong: %+v", events[0])
	}
	if events[1].Type != realtime.EventSpeechEnded || events[1].AtMS != 900 {
		t.Errorf("speech ended event wrong: %+v", events[1])
	}
	if events[2].Type != realtime.EventInputTranscription || events[2].Text != "hi there" {
		t.Errorf("input transcription event wrong: %+v", events[2])
	}
	if events[3].Type != realtime.EventResponseCreated || events[3].ItemID != "r1" {
		t.Errorf("response created event wrong: %+v", events[3])
	}
	if events[4].Type != realtime.EventAudioDelta || !bytes.Equal(events[4].Audio, []byte{0xAA, 0xBB}) ||
		events[4].SampleRate != DefaultOutputSampleRate || events[4].ItemID != "r1" {
		t.Errorf("audio delta event wrong: %+v", events[4])
	}
	if events[5].Type != realtime.EventTranscriptDelta || events[5].Text != "hello" {
		t.Errorf("transcript delta event wrong: %+v", events[5])
	}
	if events[6].Type != realtime.EventResponseDone || events[6].InputTokens != 10 || events[6].OutputTokens != 20 {
		t.Errorf("response done event wrong: %+v", events[6])
	}
}

func TestSessionToolCall(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	conn.push(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
	conn.push(map[string]any{"type": "response.output_item.added", "item": map[string]any{"type": "function_call", "call_id": "c1", "name": "lookup"}})
	conn.push(map[string]any{"type": "response.function_call_arguments.delta", "call_id": "c1", "delta": `{"q":`})
	conn.push(map[string]any{"type": "response.function_call_arguments.delta", "call_id": "c1", "delta": `"hi"}`})
	conn.push(map[string]any{"type": "response.function_call_arguments.done", "call_id": "c1"})
	conn.push(map[string]any{"type": "response.function_call_arguments.delta", "call_id": "c2", "delta": "stale"})
	conn.push(map[string]any{"type": "response.function_call_arguments.done", "call_id": "c2", "name": "search", "arguments": `{"x":1}`})

	events := collectEvents(t, session, 3)
	if events[0].Type != realtime.EventResponseCreated {
		t.Fatalf("event 0 = %+v", events[0])
	}
	first := events[1]
	if first.Type != realtime.EventToolCall || first.ToolCall == nil ||
		first.ToolCall.ID != "c1" || first.ToolCall.Name != "lookup" ||
		first.ToolCall.Input != `{"q":"hi"}` || first.ItemID != "r1" {
		t.Errorf("accumulated tool call wrong: %+v", first)
	}
	second := events[2]
	if second.Type != realtime.EventToolCall || second.ToolCall == nil ||
		second.ToolCall.ID != "c2" || second.ToolCall.Name != "search" || second.ToolCall.Input != `{"x":1}` {
		t.Errorf("authoritative tool call wrong: %+v", second)
	}
}

func TestSessionPushToolResult(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	ctx := context.Background()
	if err := session.PushToolResult(ctx, &message.ToolResultBlock{ID: "c1", Output: "result-text"}); err != nil {
		t.Fatalf("PushToolResult: %v", err)
	}
	if err := session.PushToolResult(ctx, &message.ToolResultBlock{
		ID:     "c2",
		Output: []message.ContentBlock{message.TextBlock{Text: "a"}, message.TextBlock{Text: "b"}},
	}); err != nil {
		t.Fatalf("PushToolResult blocks: %v", err)
	}
	frames := conn.written()
	first := frames[len(frames)-2]["item"].(map[string]any)
	if frames[len(frames)-2]["type"] != "conversation.item.create" ||
		first["type"] != "function_call_output" || first["call_id"] != "c1" || first["output"] != "result-text" {
		t.Errorf("string tool result frame wrong: %v", frames[len(frames)-2])
	}
	second := frames[len(frames)-1]["item"].(map[string]any)
	if second["call_id"] != "c2" || second["output"] != "ab" {
		t.Errorf("block tool result frame wrong: %v", frames[len(frames)-1])
	}
}

func TestSessionPushTextUnsupported(t *testing.T) {
	session, _, _ := connectFakeSession(t, nil)
	ctx := context.Background()
	if err := session.PushText(ctx, "hi"); !errors.Is(err, realtime.ErrNotSupported) {
		t.Errorf("PushText = %v, want ErrNotSupported", err)
	}
	session.Close()
	if err := session.PushText(ctx, "hi"); !errors.Is(err, realtime.ErrSessionClosed) {
		t.Errorf("PushText after close = %v, want ErrSessionClosed", err)
	}
}

func TestSessionResponseFailed(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	conn.push(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
	conn.push(map[string]any{"type": "response.done", "response": map[string]any{
		"id": "r1", "status": "failed",
		"status_details": map[string]any{"error": map[string]any{"code": "server_error", "message": "boom"}},
		"usage":          map[string]any{"input_tokens": 3, "output_tokens": 4},
	}})
	events := collectEvents(t, session, 2)
	failed := events[1]
	if failed.Type != realtime.EventModelError || failed.Code != "server_error" || failed.Err == nil ||
		failed.Response == nil || failed.Response.Type != realtime.EventResponseDone ||
		failed.Response.InputTokens != 3 || failed.Response.OutputTokens != 4 {
		t.Errorf("failed response event wrong: %+v", failed)
	}

	conn.push(map[string]any{"type": "response.created", "response": map[string]any{"id": "r2"}})
	conn.push(map[string]any{"type": "response.done", "response": map[string]any{"id": "r2", "status": "failed"}})
	events = collectEvents(t, session, 2)
	if events[1].Type != realtime.EventModelError || events[1].Code != "response_failed" {
		t.Errorf("default failed code wrong: %+v", events[1])
	}
}

func TestSessionResponseControl(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	ctx := context.Background()

	if err := session.CommitTurn(ctx); err != nil {
		t.Fatalf("CommitTurn: %v", err)
	}
	if err := session.RequestResponse(ctx); err != nil {
		t.Fatalf("RequestResponse: %v", err)
	}
	frames := conn.written()
	if frames[len(frames)-2]["type"] != "input_audio_buffer.commit" || frames[len(frames)-1]["type"] != "response.create" {
		t.Fatalf("expected commit + response.create, got %v", frames)
	}

	conn.push(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
	collectEvents(t, session, 1)
	if err := session.RequestResponse(ctx); err != nil {
		t.Fatalf("RequestResponse with in-flight reply: %v", err)
	}
	frames = conn.written()
	if frames[len(frames)-2]["type"] != "response.cancel" || frames[len(frames)-1]["type"] != "response.create" {
		t.Fatalf("expected cancel + create, got %v", frames[len(frames)-2:])
	}
}

func TestSessionConnectProviderError(t *testing.T) {
	conn := newFakeConn()
	conn.onWrite = func(frame map[string]any) {
		if frame["type"] == "session.update" {
			conn.push(map[string]any{"type": "error", "error": map[string]any{"code": "InvalidParameter", "message": "bad voice"}})
		}
	}
	client, err := NewClient(&Config{Model: "m", APIKey: "k", Dialer: &fakeDialer{conn: conn}})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "InvalidParameter") || !strings.Contains(err.Error(), "bad voice") {
		t.Fatalf("expected provider setup error, got %v", err)
	}
}

func TestSessionConnectTimeout(t *testing.T) {
	conn := newFakeConn()
	client, err := NewClient(&Config{
		Model: "m", APIKey: "k", Dialer: &fakeDialer{conn: conn},
		HandshakeTimeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

func TestSessionConnectContextCancel(t *testing.T) {
	conn := newFakeConn()
	client, err := NewClient(&Config{Model: "m", APIKey: "k", Dialer: &fakeDialer{conn: conn}})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.Connect(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestSessionServerCloseEmitsTerminalEvents(t *testing.T) {
	session, conn, _ := connectFakeSession(t, nil)
	conn.Close()
	events := collectEvents(t, session, 2)
	if events[0].Type != realtime.EventModelError || events[0].Err == nil {
		t.Errorf("expected error event, got %+v", events[0])
	}
	if events[1].Type != realtime.EventSessionEnded {
		t.Errorf("expected session ended event, got %+v", events[1])
	}
	select {
	case _, ok := <-session.Events():
		if ok {
			t.Error("expected closed event channel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("event channel not closed")
	}
}

func TestSessionCloseIdempotentAndClosedErrors(t *testing.T) {
	session, _, _ := connectFakeSession(t, nil)
	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	ctx := context.Background()
	if err := session.PushAudio(ctx, []byte{1}); !errors.Is(err, realtime.ErrSessionClosed) {
		t.Errorf("PushAudio after close = %v", err)
	}
	if err := session.CommitTurn(ctx); !errors.Is(err, realtime.ErrSessionClosed) {
		t.Errorf("CommitTurn after close = %v", err)
	}
	if err := session.RequestResponse(ctx); !errors.Is(err, realtime.ErrSessionClosed) {
		t.Errorf("RequestResponse after close = %v", err)
	}
	for range session.Events() {
	}
}

func TestSessionConcurrentPushAndClose(t *testing.T) {
	session, _, _ := connectFakeSession(t, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iteration := 0; iteration < 50; iteration++ {
				_ = session.PushAudio(ctx, []byte{1, 2})
				_ = session.CommitTurn(ctx)
				_ = session.RequestResponse(ctx)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for event := range session.Events() {
			_ = event
		}
	}()
	time.Sleep(5 * time.Millisecond)
	session.Close()
	wg.Wait()
}
