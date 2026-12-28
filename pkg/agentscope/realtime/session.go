package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// Speech-to-speech session client for DashScope's Qwen-Omni realtime API,
// ported from the Python agentscope.realtime DashScopeRealtimeModel.
//
// Endpoint contract (documented, not live-verified):
//
//	wss://{host}/api-ws/v1/realtime?model={model}
//	Authorization: Bearer <API key>
//	X-DashScope-DataInspection: disable
//
// The protocol is OpenAI-realtime-shaped JSON frames: the client sends
// session.update, input_audio_buffer.append (base64 PCM16 mono 16 kHz),
// input_audio_buffer.commit, response.create and response.cancel; the server
// emits session.updated, response.created, response.audio.delta (base64 PCM16
// mono 24 kHz), response.audio_transcript.delta,
// conversation.item.input_audio_transcription.completed/failed,
// input_audio_buffer.speech_started/stopped, response.done and error.
//
// The transport is injectable (Dialer/Conn); GorillaDialer is the default.
// Live-provider testing has NOT been performed: tests use a fake in-memory
// Conn and an httptest WebSocket server only.

// Sample rates fixed by the DashScope realtime contract.
const (
	DefaultInputSampleRate  = 16000
	DefaultOutputSampleRate = 24000

	defaultHandshakeTimeout = 15 * time.Second
	defaultEventBuffer      = 64
	defaultRealtimeBaseURL  = "https://dashscope.aliyuncs.com"
)

// ErrSessionClosed is returned by session operations after Close.
var ErrSessionClosed = errors.New("realtime: session closed")

// Conn is the bounded WebSocket transport used by a session. WriteMessage is
// called under the session's write lock; ReadMessage has a single reader.
// Close must unblock any pending ReadMessage.
type Conn interface {
	WriteMessage(data []byte) error
	ReadMessage() ([]byte, error)
	Close() error
}

// Dialer opens a transport connection. Implementations must honor ctx.
type Dialer interface {
	Dial(ctx context.Context, url string, header http.Header) (Conn, error)
}

// EventType discriminates normalized session events.
type EventType string

const (
	EventSpeechStarted            EventType = "speech_started"
	EventSpeechStopped            EventType = "speech_stopped"
	EventInputTranscription       EventType = "input_transcription"
	EventInputTranscriptionFailed EventType = "input_transcription_failed"
	EventResponseCreated          EventType = "response_created"
	EventAudioDelta               EventType = "audio_delta"
	EventTranscriptDelta          EventType = "transcript_delta"
	EventResponseDone             EventType = "response_done"
	EventError                    EventType = "error"
	EventSessionEnded             EventType = "session_ended"
)

// Event is one normalized server event. Only the fields relevant to Type are
// populated.
type Event struct {
	Type         EventType
	ItemID       string
	Text         string // transcript text or delta
	Audio        []byte // PCM16 mono at SampleRate for EventAudioDelta
	SampleRate   int    // output sample rate for audio events
	AtMS         int    // audio position for speech started/stopped
	InputTokens  int    // usage for EventResponseDone
	OutputTokens int    // usage for EventResponseDone
	Reason       string // for EventSessionEnded
	Err          error  // for EventError
}

// SessionConfig configures a DashScope realtime speech-to-speech client.
type SessionConfig struct {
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

	Dialer           Dialer        // default: GorillaDialer
	HandshakeTimeout time.Duration // default 15s
	EventBuffer      int           // event channel capacity, default 64
}

// SessionClient opens realtime speech-to-speech sessions. It is safe for
// concurrent use; each Connect returns an independent Session.
type SessionClient struct {
	cfg    SessionConfig
	apiKey string
	dialer Dialer
}

// NewSessionClient validates cfg and creates a session client.
func NewSessionClient(cfg *SessionConfig) (*SessionClient, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("realtime: API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("realtime: model is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultRealtimeBaseURL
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
		dialer = GorillaDialer{}
	}
	return &SessionClient{cfg: *cfg, apiKey: apiKey, dialer: dialer}, nil
}

// Connect opens the WebSocket, sends session.update and waits for
// session.updated. On failure the connection is closed before returning.
func (c *SessionClient) Connect(ctx context.Context) (*Session, error) {
	endpoint, err := realtimeURL(c.cfg.BaseURL, c.cfg.Model)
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

func (c *SessionClient) sessionUpdate() map[string]any {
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
	return map[string]any{"type": "session.update", "session": session}
}

// Session is one live speech-to-speech connection. Control methods are safe
// for concurrent use. Events must be drained (or Close called) to keep the
// reader running. Close terminates the reader and closes the event channel.
type Session struct {
	conn   Conn
	events chan Event

	writeMu sync.Mutex

	stateMu sync.Mutex
	itemID  string

	done       chan struct{}
	closeOnce  sync.Once
	readerDone chan struct{}
	ready      chan struct{}
	readyOnce  sync.Once
	setupErr   chan error
	setupDone  atomic.Bool
}

func newSession(conn Conn, eventBuffer int) *Session {
	return &Session{
		conn:       conn,
		events:     make(chan Event, eventBuffer),
		done:       make(chan struct{}),
		readerDone: make(chan struct{}),
		ready:      make(chan struct{}),
		setupErr:   make(chan error, 1),
	}
}

// Events returns the normalized event stream. It is closed when the session
// ends; the final events are EventError (on abnormal closure) and
// EventSessionEnded.
func (s *Session) Events() <-chan Event { return s.events }

// OutputSampleRate reports the PCM sample rate of emitted audio events.
func (s *Session) OutputSampleRate() int { return DefaultOutputSampleRate }

// PushAudio appends PCM16 mono 16 kHz audio to the input buffer.
func (s *Session) PushAudio(ctx context.Context, pcm []byte) error {
	return s.sendJSON(ctx, map[string]any{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(pcm),
	})
}

// CommitTurn commits the buffered audio as one user turn.
func (s *Session) CommitTurn(ctx context.Context) error {
	return s.sendJSON(ctx, map[string]any{"type": "input_audio_buffer.commit"})
}

// RequestResponse asks for a reply, canceling one already in flight first.
func (s *Session) RequestResponse(ctx context.Context) error {
	if err := s.CancelResponse(ctx); err != nil {
		return err
	}
	return s.sendJSON(ctx, map[string]any{"type": "response.create"})
}

// CancelResponse cancels the reply in flight, if any.
func (s *Session) CancelResponse(ctx context.Context) error {
	s.stateMu.Lock()
	inFlight := s.itemID != ""
	s.stateMu.Unlock()
	if !inFlight {
		return s.checkOpen(ctx)
	}
	return s.sendJSON(ctx, map[string]any{"type": "response.cancel"})
}

// Close terminates the session. It is idempotent and waits for the reader to
// exit, so no goroutine outlives Close.
func (s *Session) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		close(s.done)
		closeErr = s.conn.Close()
		<-s.readerDone
	})
	return closeErr
}

func (s *Session) checkOpen(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
		return nil
	}
}

func (s *Session) sendJSON(ctx context.Context, payload map[string]any) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("realtime: marshal frame: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.WriteMessage(data)
}

func (s *Session) emit(event *Event) {
	select {
	case s.events <- *event:
	case <-s.done:
	}
}

func (s *Session) readLoop() {
	defer close(s.readerDone)
	defer close(s.events)
	for {
		data, err := s.conn.ReadMessage()
		if err != nil {
			select {
			case <-s.done:
			default:
				s.emit(&Event{Type: EventError, Err: err})
			}
			s.emit(&Event{Type: EventSessionEnded, Reason: "connection closed"})
			return
		}
		var frame wireFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			s.emit(&Event{Type: EventError, Err: fmt.Errorf("realtime: bad frame: %w", err)})
			continue
		}
		s.handleFrame(&frame)
	}
}

func (s *Session) handleFrame(frame *wireFrame) {
	switch frame.Type {
	case "session.updated":
		s.setupDone.Store(true)
		s.readyOnce.Do(func() { close(s.ready) })
	case "error":
		err := fmt.Errorf("realtime: provider error %s: %s", frame.Error.Code, frame.Error.Message)
		if !s.setupDone.Load() {
			select {
			case s.setupErr <- err:
			default:
			}
		}
		s.emit(&Event{Type: EventError, Err: err})
	case "response.created":
		s.stateMu.Lock()
		s.itemID = frame.Response.ID
		s.stateMu.Unlock()
		s.emit(&Event{Type: EventResponseCreated, ItemID: frame.Response.ID})
	case "response.done":
		s.stateMu.Lock()
		itemID := s.itemID
		s.itemID = ""
		s.stateMu.Unlock()
		if frame.Response.ID != "" {
			itemID = frame.Response.ID
		}
		s.emit(&Event{
			Type:         EventResponseDone,
			ItemID:       itemID,
			InputTokens:  frame.Response.Usage.InputTokens,
			OutputTokens: frame.Response.Usage.OutputTokens,
		})
	case "response.audio.delta":
		if frame.Delta == "" {
			return
		}
		pcm, err := base64.StdEncoding.DecodeString(frame.Delta)
		if err != nil {
			s.emit(&Event{Type: EventError, Err: fmt.Errorf("realtime: decode audio delta: %w", err)})
			return
		}
		s.emit(&Event{Type: EventAudioDelta, ItemID: s.currentItemID(), Audio: pcm, SampleRate: DefaultOutputSampleRate})
	case "response.audio_transcript.delta":
		if frame.Delta == "" {
			return
		}
		s.emit(&Event{Type: EventTranscriptDelta, ItemID: s.currentItemID(), Text: frame.Delta})
	case "conversation.item.input_audio_transcription.completed":
		s.emit(&Event{Type: EventInputTranscription, ItemID: frame.ItemID, Text: frame.Transcript})
	case "conversation.item.input_audio_transcription.failed":
		s.emit(&Event{Type: EventInputTranscriptionFailed, ItemID: frame.ItemID})
	case "input_audio_buffer.speech_started":
		s.emit(&Event{Type: EventSpeechStarted, ItemID: frame.ItemID, AtMS: frame.AudioStartMS})
	case "input_audio_buffer.speech_stopped":
		s.emit(&Event{Type: EventSpeechStopped, ItemID: frame.ItemID, AtMS: frame.AudioStartMS})
	}
}

func (s *Session) currentItemID() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.itemID
}

type wireFrame struct {
	Type         string `json:"type"`
	ItemID       string `json:"item_id"`
	Delta        string `json:"delta"`
	Transcript   string `json:"transcript"`
	AudioStartMS int    `json:"audio_start_ms"`
	Response     struct {
		ID    string `json:"id"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"response"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func realtimeURL(baseURL, modelName string) (string, error) {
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
