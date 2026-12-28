// Package realtime provides the model layer of a realtime audio subsystem:
// a normalized event stream and a model-adapter interface for speech-to-speech
// providers, following the staged design in issue #66.
//
// PROVISIONAL: this package is a draft alignment of PR #331's realtime slice
// toward the design in
// https://github.com/agentscope-ai/agentscope-go/issues/66. It is pending
// celanwang's confirmation of the reconciliation direction; the event
// taxonomy, interface shapes and package layout may change before the design
// is agreed. Do not treat this API as settled.
//
// # Distinction from tts.RealtimeModel
//
// pkg/agentscope/tts already defines a RealtimeModel interface
// (DashScopeRealtimeTTS): streaming text-to-speech over HTTP, where the caller
// pushes text and receives audio. This package is a different, broader
// "realtime": bidirectional speech-to-speech model sessions over WebSocket,
// with provider VAD, turn semantics, tool calls and a unified event stream.
// The two abstractions are unrelated and must not be conflated.
//
// # Stage-1 scope
//
// Stage 1 covers the model layer only (issue #66): the event taxonomy
// (events.go), the model-adapter interface (model.go), one provider adapter
// (the dashscope subpackage) and an offline fixture harness (the realtimetest
// subpackage). Audio is PCM16 mono at provider-default sample rates
// (DashScope: 16 kHz in, 24 kHz out); sample-rate conversion is explicitly out
// of scope. There is no audio-device layer and no agent integration yet:
// verification uses WAV files as audio input/output so the whole stage is
// testable offline.
//
// The terminal transport (capture/playout/barge-in) is stage 2 and the
// RealtimeAgent state machine is stage 3. PlayoutPosition and AudioClearer
// reserve the barge-in semantics here without implementing them.
//
// # Opt-in WebSocket dependency
//
// This package has no WebSocket dependency. Provider adapters live in
// subpackages (dashscope) and use github.com/coder/websocket; importing
// realtime alone does not compile it. Conn and Dialer (transport.go) are the
// injectable transport contract shared by adapters and tests.
//
// # Legacy placeholder
//
// Client, Stream and EchoClient (realtime.go, echo_client.go) predate this
// design and are retained unchanged for the realtime_echo example. New code
// should use Model and Session.
//
// Python reference:
// https://github.com/agentscope-ai/agentscope/blob/main/src/agentscope/realtime/_base.py
// https://github.com/agentscope-ai/agentscope/blob/main/src/agentscope/realtime/_events.py
package realtime
