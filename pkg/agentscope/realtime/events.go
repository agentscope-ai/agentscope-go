package realtime

import "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"

// EventType discriminates normalized model events. The taxonomy is the
// stage-1 subset of Python AgentScope's ModelEvent types (issue #66): speech
// started/ended, response created/done, audio/transcript deltas, tool call,
// model error and session ended, plus the input-transcription events already
// normalized by PR #331 (both also exist in Python).
type EventType string

const (
	EventSpeechStarted            EventType = "speech_started"
	EventSpeechEnded              EventType = "speech_ended"
	EventResponseCreated          EventType = "response_created"
	EventResponseDone             EventType = "response_done"
	EventAudioDelta               EventType = "audio_delta"
	EventTranscriptDelta          EventType = "transcript_delta"
	EventToolCall                 EventType = "tool_call"
	EventModelError               EventType = "model_error"
	EventSessionEnded             EventType = "session_ended"
	EventInputTranscription       EventType = "input_transcription"
	EventInputTranscriptionFailed EventType = "input_transcription_failed"
)

// Event is one normalized model event, the Go equivalent of Python's
// ModelEvent subclasses. Only the fields relevant to Type are populated.
type Event struct {
	Type       EventType
	ItemID     string
	Text       string // transcript text or delta
	Audio      []byte // PCM16 mono at SampleRate for EventAudioDelta
	SampleRate int    // output sample rate for audio events
	AtMS       int    // audio position for speech started/ended

	InputTokens  int // usage for EventResponseDone
	OutputTokens int // usage for EventResponseDone

	ToolCall *message.ToolCallBlock // for EventToolCall

	Code     string // provider error code for EventModelError
	Err      error  // for EventModelError
	Response *Event // terminal EventResponseDone when a model error is scoped to one reply

	Reason string // for EventSessionEnded
}
