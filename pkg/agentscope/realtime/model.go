package realtime

import (
	"context"
	"errors"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// ErrSessionClosed is returned by session operations after Close.
var ErrSessionClosed = errors.New("realtime: session closed")

// ErrNotSupported is returned for operations an adapter does not support
// (Python's NotImplementedError), for example text input on an audio-only
// provider.
var ErrNotSupported = errors.New("realtime: operation not supported by this adapter")

// Model is the stage-1 model-adapter interface: it opens realtime
// speech-to-speech sessions with one provider. It is the Go equivalent of
// Python's RealtimeModelBase, split into a factory (Model) and a live
// connection (Session) so one adapter can serve concurrent sessions.
// Implementations must be safe for concurrent use.
type Model interface {
	// Connect opens a session and completes the provider handshake.
	Connect(ctx context.Context) (Session, error)
}

// Session is one live model connection, the stage-1 model-adapter surface
// (Python RealtimeModelBase's connected methods). Control methods are safe
// for concurrent use. Events must be drained (or Close called) to keep the
// reader running.
type Session interface {
	// Events returns the normalized event stream. It is closed when the
	// session ends; the final event is EventSessionEnded.
	Events() <-chan Event

	// InputSampleRate reports the PCM sample rate expected by PushAudio.
	InputSampleRate() int
	// OutputSampleRate reports the PCM sample rate of EventAudioDelta audio.
	OutputSampleRate() int

	// PushAudio appends PCM16 mono audio at InputSampleRate to the input buffer.
	PushAudio(ctx context.Context, pcm []byte) error
	// PushText feeds a text user turn. Adapters without text input return
	// ErrNotSupported.
	PushText(ctx context.Context, text string) error
	// PushToolResult feeds the result of a tool the caller executed.
	PushToolResult(ctx context.Context, result *message.ToolResultBlock) error

	// CommitTurn commits the buffered audio as one user turn.
	CommitTurn(ctx context.Context) error
	// RequestResponse asks for a reply, canceling one already in flight first.
	RequestResponse(ctx context.Context) error
	// CancelResponse cancels the reply in flight, if any.
	CancelResponse(ctx context.Context) error

	// Close terminates the session. It is idempotent.
	Close() error
}

// PlayoutPosition reports how much assistant audio actually left the speaker,
// the only sound basis for truncating a barge-in (Python's PlayoutPosition).
// It is reserved for stage 2 (terminal transport); no stage-1 type produces it.
type PlayoutPosition struct {
	ItemID   string // assistant item the position refers to
	PlayedMS int    // milliseconds of audio actually played out
}

// AudioClearer is the reserved barge-in capability (issue #66, design
// question 5): clearing queued playback returns the position before the cut.
// It belongs to the stage-2 terminal transport, not the model layer; no
// stage-1 adapter implements it. It is declared now so stage 2 can add a
// transport without breaking the stage-1 surface.
type AudioClearer interface {
	ClearAudio(ctx context.Context) (PlayoutPosition, error)
}
