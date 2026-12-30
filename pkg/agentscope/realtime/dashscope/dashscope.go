// Package dashscope is the stage-1 realtime provider adapter for DashScope's
// Qwen-Omni realtime API (speech-to-speech over WebSocket), aligned to the
// model-adapter design in issue #66.
//
// PROVISIONAL: this is a draft alignment of PR #331's realtime.SessionClient
// toward issue #66, pending celanwang's confirmation of the reconciliation
// direction. The API may change before the design is agreed.
//
// Importing this package compiles github.com/coder/websocket; importing the
// parent realtime package alone does not (the dependency is opt-in).
//
// Endpoint contract (documented, not live-verified):
//
//	wss://{host}/api-ws/v1/realtime?model={model}
//	Authorization: Bearer <API key>
//	X-DashScope-DataInspection: disable
//
// The protocol is OpenAI-realtime-shaped JSON frames: the client sends
// session.update, input_audio_buffer.append (base64 PCM16 mono 16 kHz),
// input_audio_buffer.commit, conversation.item.create (function_call_output),
// response.create and response.cancel; the server emits session.updated,
// response.created, response.audio.delta (base64 PCM16 mono 24 kHz),
// response.audio_transcript.delta, response.function_call_arguments.*,
// conversation.item.input_audio_transcription.completed/failed,
// input_audio_buffer.speech_started/stopped, response.done and error.
//
// Audio scope (stage 1): PCM16 mono, 16 kHz in / 24 kHz out, no sample-rate
// conversion. Text input is not supported by the omni API (PushText returns
// realtime.ErrNotSupported), matching Python's DashScopeRealtimeModel.
//
// The transport is injectable (realtime.Dialer/realtime.Conn); Dialer (coder
// /websocket) is the default. Live-provider testing has NOT been performed:
// tests use a fake in-memory Conn and the realtimetest fixture server only.
package dashscope

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime"
)

// Sample rates fixed by the DashScope realtime contract.
const (
	DefaultInputSampleRate  = 16000
	DefaultOutputSampleRate = 24000

	defaultHandshakeTimeout = 15 * time.Second
	defaultEventBuffer      = 64
	defaultBaseURL          = "https://dashscope.aliyuncs.com"
)

// Config configures a DashScope realtime speech-to-speech adapter.
type Config struct {
	Model        string // e.g. "qwen3-omni-flash-realtime"
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com; http(s) and ws(s) accepted

	Instructions string // system instructions for the session
	Voice        string // default: "Cherry"

	// TurnDetection is "server_vad" (default), "semantic_vad" or "none".
	TurnDetection        string
	VADThreshold         float64 // default 0.5
	VADSilenceDurationMS int     // default 800

	// TranscribeInput enables user-speech transcription (opt-in; the Python
	// adapter enables it by default).
	TranscribeInput bool

	// Tools carries JSON tool schemas injected at session.update. The
	// provider emits realtime.EventToolCall for them; results go back via
	// Session.PushToolResult.
	Tools []map[string]any

	Dialer           realtime.Dialer // default: Dialer (coder/websocket)
	HandshakeTimeout time.Duration   // default 15s
	EventBuffer      int             // event channel capacity, default 64
}

// Client opens realtime speech-to-speech sessions with DashScope. It
// implements realtime.Model and is safe for concurrent use; each Connect
// returns an independent Session.
type Client struct {
	cfg    Config
	apiKey string
	dialer realtime.Dialer
}

var _ realtime.Model = (*Client)(nil)

// NewClient validates cfg and creates a DashScope realtime adapter.
func NewClient(cfg *Config) (*Client, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("realtime: API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("realtime: model is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.Voice == "" {
		cfg.Voice = "Cherry"
	}
	switch cfg.TurnDetection {
	case "":
		cfg.TurnDetection = "server_vad"
	case "server_vad", "semantic_vad", "none":
	default:
		return nil, fmt.Errorf("realtime: turn detection must be server_vad, semantic_vad or none, got %q", cfg.TurnDetection)
	}
	if cfg.VADThreshold == 0 {
		cfg.VADThreshold = 0.5
	}
	if cfg.VADSilenceDurationMS == 0 {
		cfg.VADSilenceDurationMS = 800
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.EventBuffer <= 0 {
		cfg.EventBuffer = defaultEventBuffer
	}
	dialer := cfg.Dialer
	if dialer == nil {
		dialer = Dialer{}
	}
	return &Client{cfg: *cfg, apiKey: apiKey, dialer: dialer}, nil
}

// Connect opens the WebSocket, sends session.update and waits for
// session.updated. On failure the connection is closed before returning.
func (c *Client) Connect(ctx context.Context) (realtime.Session, error) {
	endpoint, err := endpointURL(c.cfg.BaseURL, c.cfg.Model)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.apiKey)
	header.Set("X-DashScope-DataInspection", "disable")

	conn, err := c.dialer.Dial(ctx, endpoint, header)
	if err != nil {
		return nil, fmt.Errorf("realtime: dial: %w", err)
	}
	session := newSession(conn, c.cfg.EventBuffer)
	go session.readLoop()

	if err := session.sendJSON(ctx, c.sessionUpdate()); err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("realtime: send session.update: %w", err)
	}

	timer := time.NewTimer(c.cfg.HandshakeTimeout)
	defer timer.Stop()
	select {
	case <-session.ready:
		return session, nil
	case err := <-session.setupErr:
		_ = session.Close()
		return nil, err
	case <-ctx.Done():
		_ = session.Close()
		return nil, ctx.Err()
	case <-timer.C:
		_ = session.Close()
		return nil, fmt.Errorf("realtime: timed out waiting for session setup")
	case <-session.readerDone:
		_ = session.Close()
		return nil, fmt.Errorf("realtime: connection closed during session setup")
	}
}

func (c *Client) sessionUpdate() map[string]any {
	var turnDetection any
	if c.cfg.TurnDetection != "none" {
		turnDetection = map[string]any{
			"type":                c.cfg.TurnDetection,
			"threshold":           c.cfg.VADThreshold,
			"silence_duration_ms": c.cfg.VADSilenceDurationMS,
		}
	}
	session := map[string]any{
		"instructions":        c.cfg.Instructions,
		"modalities":          []string{"audio", "text"},
		"voice":               c.cfg.Voice,
		"input_audio_format":  "pcm",
		"output_audio_format": "pcm",
		"turn_detection":      turnDetection,
	}
	if c.cfg.TranscribeInput {
		session["input_audio_transcription"] = map[string]any{"model": "qwen3-asr-flash-realtime"}
	}
	if len(c.cfg.Tools) > 0 {
		session["tools"] = c.cfg.Tools
	}
	return map[string]any{"type": "session.update", "session": session}
}

func endpointURL(baseURL, modelName string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("realtime: invalid base URL %q", baseURL)
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("realtime: unsupported base URL scheme %q", parsed.Scheme)
	}
	parsed.Path = "/api-ws/v1/realtime"
	parsed.RawQuery = url.Values{"model": {modelName}}.Encode()
	parsed.Fragment = ""
	return parsed.String(), nil
}
