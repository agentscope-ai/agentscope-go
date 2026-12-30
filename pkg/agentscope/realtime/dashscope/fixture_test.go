package dashscope

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime/realtimetest"
)

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

func TestFixtureSessionRoundTrip(t *testing.T) {
	server := realtimetest.NewServer(t,
		realtimetest.Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
		realtimetest.Cue{After: "input_audio_buffer.append", Send: []string{
			`{"type":"response.created","response":{"id":"r1"}}`,
			`{"type":"response.audio.delta","delta":"` + b64([]byte{0x01, 0x02}) + `"}`,
			`{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":1,"output_tokens":2}}}`,
		}},
	)
	client, err := NewClient(&Config{
		Model:   "qwen3-omni-flash-realtime",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect over fixture websocket: %v", err)
	}
	defer session.Close()

	if err := session.PushAudio(ctx, []byte("hello")); err != nil {
		t.Fatalf("PushAudio: %v", err)
	}
	events := collectEvents(t, session, 3)
	if events[0].Type != realtime.EventResponseCreated {
		t.Errorf("event 0 = %+v", events[0])
	}
	if events[1].Type != realtime.EventAudioDelta || !bytes.Equal(events[1].Audio, []byte{0x01, 0x02}) {
		t.Errorf("event 1 = %+v", events[1])
	}
	if events[2].Type != realtime.EventResponseDone || events[2].OutputTokens != 2 {
		t.Errorf("event 2 = %+v", events[2])
	}

	if got := server.RequestURL(); got != "/api-ws/v1/realtime?model=qwen3-omni-flash-realtime" {
		t.Errorf("request URL = %q", got)
	}
	if got := server.RequestHeader().Get("Authorization"); got != "Bearer test-key" {
		t.Errorf("Authorization = %q", got)
	}
	received := server.Received()
	if len(received) != 2 || received[0]["type"] != "session.update" || received[1]["type"] != "input_audio_buffer.append" {
		t.Fatalf("received frames = %v", received)
	}
	decoded, _ := base64.StdEncoding.DecodeString(received[1]["audio"].(string))
	if string(decoded) != "hello" {
		t.Errorf("appended audio = %q", decoded)
	}
}

func TestFixtureWAVDriven(t *testing.T) {
	inputPCM := make([]byte, 64)
	for index := range inputPCM {
		inputPCM[index] = byte(index)
	}
	inputWAV := realtimetest.EncodeWAV(inputPCM, DefaultInputSampleRate)
	decodedInput, inputRate, err := realtimetest.DecodeWAV(inputWAV)
	if err != nil || inputRate != DefaultInputSampleRate || !bytes.Equal(decodedInput, inputPCM) {
		t.Fatalf("input WAV round trip: rate=%d err=%v", inputRate, err)
	}

	outputPCM := []byte{0x10, 0x20, 0x30, 0x40}
	server := realtimetest.NewServer(t,
		realtimetest.Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
		realtimetest.Cue{After: "input_audio_buffer.append", Send: []string{
			`{"type":"response.created","response":{"id":"r1"}}`,
			`{"type":"response.audio.delta","delta":"` + b64(outputPCM) + `"}`,
			`{"type":"response.done","response":{"id":"r1"}}`,
		}},
	)
	client, err := NewClient(&Config{Model: "m", APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer session.Close()

	if err := session.PushAudio(ctx, decodedInput); err != nil {
		t.Fatalf("PushAudio: %v", err)
	}
	events := collectEvents(t, session, 3)
	var gotPCM []byte
	for _, event := range events {
		if event.Type == realtime.EventAudioDelta {
			if event.SampleRate != DefaultOutputSampleRate {
				t.Errorf("audio sample rate = %d", event.SampleRate)
			}
			gotPCM = append(gotPCM, event.Audio...)
		}
	}
	if !bytes.Equal(gotPCM, outputPCM) {
		t.Fatalf("output PCM = %v, want %v", gotPCM, outputPCM)
	}

	outputWAV := realtimetest.EncodeWAV(gotPCM, DefaultOutputSampleRate)
	roundTrip, outputRate, err := realtimetest.DecodeWAV(outputWAV)
	if err != nil || outputRate != DefaultOutputSampleRate || !bytes.Equal(roundTrip, outputPCM) {
		t.Fatalf("output WAV round trip: rate=%d err=%v", outputRate, err)
	}

	received := server.Received()
	appended, _ := base64.StdEncoding.DecodeString(received[len(received)-1]["audio"].(string))
	if !bytes.Equal(appended, inputPCM) {
		t.Errorf("WAV-driven input did not reach the wire intact")
	}
}

func TestFixtureToolCallAndDisconnect(t *testing.T) {
	server := realtimetest.NewServer(t,
		realtimetest.Cue{After: "session.update", Send: []string{`{"type":"session.updated"}`}},
		realtimetest.Cue{After: "input_audio_buffer.commit", Send: []string{
			`{"type":"response.created","response":{"id":"r1"}}`,
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"c1","name":"lookup"}}`,
			`{"type":"response.function_call_arguments.done","call_id":"c1","arguments":"{\"q\":\"x\"}"}`,
		}, Close: true},
	)
	client, err := NewClient(&Config{Model: "m", APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer session.Close()

	if err := session.CommitTurn(ctx); err != nil {
		t.Fatalf("CommitTurn: %v", err)
	}
	events := collectEvents(t, session, 4)
	if events[0].Type != realtime.EventResponseCreated {
		t.Errorf("event 0 = %+v", events[0])
	}
	if events[1].Type != realtime.EventToolCall || events[1].ToolCall == nil ||
		events[1].ToolCall.Name != "lookup" || events[1].ToolCall.Input != `{"q":"x"}` {
		t.Errorf("tool call event = %+v", events[1])
	}
	if events[3].Type != realtime.EventSessionEnded {
		t.Errorf("expected session ended after disconnect, got %+v", events[3])
	}
}

func TestDialerHandshakeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client, err := NewClient(&Config{Model: "m", APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "websocket dial") {
		t.Fatalf("expected dial error, got %v", err)
	}
}

func TestDialerContextCancel(t *testing.T) {
	client, err := NewClient(&Config{Model: "m", APIKey: "k", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Connect(ctx); err == nil {
		t.Fatal("expected dial error for canceled context")
	}
}
