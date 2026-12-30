package dashscope

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/realtime"
)

// Session is one live DashScope speech-to-speech connection. It implements
// realtime.Session. Control methods are safe for concurrent use. Events must
// be drained (or Close called) to keep the reader running. Close terminates
// the reader and closes the event channel.
type Session struct {
	conn   realtime.Conn
	events chan realtime.Event

	writeMu sync.Mutex

	stateMu   sync.Mutex
	itemID    string
	toolNames map[string]string
	toolArgs  map[string]string

	done       chan struct{}
	closeOnce  sync.Once
	readerDone chan struct{}
	ready      chan struct{}
	readyOnce  sync.Once
	setupErr   chan error
	setupDone  atomic.Bool
}

var _ realtime.Session = (*Session)(nil)

func newSession(conn realtime.Conn, eventBuffer int) *Session {
	return &Session{
		conn:       conn,
		events:     make(chan realtime.Event, eventBuffer),
		toolNames:  make(map[string]string),
		toolArgs:   make(map[string]string),
		done:       make(chan struct{}),
		readerDone: make(chan struct{}),
		ready:      make(chan struct{}),
		setupErr:   make(chan error, 1),
	}
}

// Events returns the normalized event stream. It is closed when the session
// ends; the final events are realtime.EventModelError (on abnormal closure)
// and realtime.EventSessionEnded.
func (s *Session) Events() <-chan realtime.Event { return s.events }

// InputSampleRate reports the PCM sample rate expected by PushAudio.
func (s *Session) InputSampleRate() int { return DefaultInputSampleRate }

// OutputSampleRate reports the PCM sample rate of emitted audio events.
func (s *Session) OutputSampleRate() int { return DefaultOutputSampleRate }

// PushAudio appends PCM16 mono 16 kHz audio to the input buffer.
func (s *Session) PushAudio(ctx context.Context, pcm []byte) error {
	return s.sendJSON(ctx, map[string]any{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(pcm),
	})
}

// PushText is unsupported: the DashScope omni API accepts audio input only,
// matching Python's DashScopeRealtimeModel.push_text.
func (s *Session) PushText(ctx context.Context, text string) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return fmt.Errorf("%w: PushText (DashScope omni accepts audio input only)", realtime.ErrNotSupported)
}

// PushToolResult feeds a tool result back as a function_call_output item.
func (s *Session) PushToolResult(ctx context.Context, result *message.ToolResultBlock) error {
	return s.sendJSON(ctx, map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "function_call_output",
			"call_id": result.ID,
			"output":  toolResultOutput(result),
		},
	})
}

func toolResultOutput(result *message.ToolResultBlock) string {
	switch output := result.Output.(type) {
	case string:
		return output
	case []message.ContentBlock:
		var builder strings.Builder
		for _, block := range output {
			if text, ok := block.(message.TextBlock); ok {
				builder.WriteString(text.Text)
			}
		}
		return builder.String()
	default:
		return result.GetOutputText()
	}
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
		return realtime.ErrSessionClosed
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

func (s *Session) emit(event *realtime.Event) {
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
				s.emit(&realtime.Event{Type: realtime.EventModelError, Err: err})
			}
			s.emit(&realtime.Event{Type: realtime.EventSessionEnded, Reason: "connection closed"})
			return
		}
		var frame wireFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			s.emit(&realtime.Event{Type: realtime.EventModelError, Err: fmt.Errorf("realtime: bad frame: %w", err)})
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
		s.emit(&realtime.Event{Type: realtime.EventModelError, Code: frame.Error.Code, Err: err})
	case "response.created":
		s.stateMu.Lock()
		s.itemID = frame.Response.ID
		s.stateMu.Unlock()
		s.emit(&realtime.Event{Type: realtime.EventResponseCreated, ItemID: frame.Response.ID})
	case "response.done":
		s.stateMu.Lock()
		itemID := s.itemID
		s.itemID = ""
		s.stateMu.Unlock()
		if frame.Response.ID != "" {
			itemID = frame.Response.ID
		}
		done := realtime.Event{
			Type:         realtime.EventResponseDone,
			ItemID:       itemID,
			InputTokens:  frame.Response.Usage.InputTokens,
			OutputTokens: frame.Response.Usage.OutputTokens,
		}
		if frame.Response.Status == "failed" {
			code := frame.Response.StatusDetails.Error.Code
			if code == "" {
				code = "response_failed"
			}
			detail := frame.Response.StatusDetails.Error.Message
			s.emit(&realtime.Event{
				Type:     realtime.EventModelError,
				Code:     code,
				Err:      fmt.Errorf("realtime: response failed %s: %s", code, detail),
				Response: &done,
			})
			return
		}
		s.emit(&done)
	case "response.audio.delta":
		if frame.Delta == "" {
			return
		}
		pcm, err := base64.StdEncoding.DecodeString(frame.Delta)
		if err != nil {
			s.emit(&realtime.Event{Type: realtime.EventModelError, Err: fmt.Errorf("realtime: decode audio delta: %w", err)})
			return
		}
		s.emit(&realtime.Event{Type: realtime.EventAudioDelta, ItemID: s.currentItemID(), Audio: pcm, SampleRate: DefaultOutputSampleRate})
	case "response.audio_transcript.delta":
		if frame.Delta == "" {
			return
		}
		s.emit(&realtime.Event{Type: realtime.EventTranscriptDelta, ItemID: s.currentItemID(), Text: frame.Delta})
	case "conversation.item.input_audio_transcription.completed":
		s.emit(&realtime.Event{Type: realtime.EventInputTranscription, ItemID: frame.ItemID, Text: frame.Transcript})
	case "conversation.item.input_audio_transcription.failed":
		s.emit(&realtime.Event{Type: realtime.EventInputTranscriptionFailed, ItemID: frame.ItemID})
	case "input_audio_buffer.speech_started":
		s.emit(&realtime.Event{Type: realtime.EventSpeechStarted, ItemID: frame.ItemID, AtMS: frame.AudioStartMS})
	case "input_audio_buffer.speech_stopped":
		s.emit(&realtime.Event{Type: realtime.EventSpeechEnded, ItemID: frame.ItemID, AtMS: frame.AudioEndMS})
	case "response.output_item.added":
		if frame.Item.Type == "function_call" && frame.Item.Name != "" {
			s.stateMu.Lock()
			s.toolNames[frame.Item.CallID] = frame.Item.Name
			s.stateMu.Unlock()
		}
	case "response.function_call_arguments.delta":
		s.stateMu.Lock()
		s.toolArgs[frame.CallID] += frame.Delta
		if frame.Name != "" {
			s.toolNames[frame.CallID] = frame.Name
		}
		s.stateMu.Unlock()
	case "response.function_call_arguments.done":
		s.stateMu.Lock()
		accumulated := s.toolArgs[frame.CallID]
		delete(s.toolArgs, frame.CallID)
		name := s.toolNames[frame.CallID]
		delete(s.toolNames, frame.CallID)
		s.stateMu.Unlock()
		arguments := frame.Arguments
		if arguments == "" {
			arguments = accumulated
		}
		if frame.Name != "" {
			name = frame.Name
		}
		s.emit(&realtime.Event{
			Type:   realtime.EventToolCall,
			ItemID: s.currentItemID(),
			ToolCall: &message.ToolCallBlock{
				Type:  "tool_call",
				ID:    frame.CallID,
				Name:  name,
				Input: arguments,
			},
		})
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
	CallID       string `json:"call_id"`
	Name         string `json:"name"`
	Arguments    string `json:"arguments"`
	Delta        string `json:"delta"`
	Transcript   string `json:"transcript"`
	AudioStartMS int    `json:"audio_start_ms"`
	AudioEndMS   int    `json:"audio_end_ms"`
	Item         struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
	} `json:"item"`
	Response struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		StatusDetails struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"status_details"`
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
