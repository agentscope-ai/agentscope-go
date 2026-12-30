// Package asr provides batch speech-to-text (ASR/transcription) model clients,
// ported from the Python agentscope.asr module.
//
// Two backends are included: DashScope's native multimodal generation API and
// the OpenAI Audio Transcriptions API. Endpoint contracts are documented on
// each client. Live-provider testing has NOT been performed; the tests
// exercise httptest-mocked HTTP boundaries only.
package asr

import "context"

// Response holds the result of a transcription call.
type Response struct {
	Text   string // recognized text
	IsLast bool   // true for the final result of a batch call
	Usage  *Usage
}

// Usage tracks resource consumption for a transcription call.
type Usage struct {
	InputTokens  int
	OutputTokens int
	Time         float64 // elapsed seconds
}

// Model abstracts a batch speech recognition engine. audio is a complete
// encoded recording; filename supplies the format extension (e.g. "a.wav").
type Model interface {
	Transcribe(ctx context.Context, audio []byte, filename string) (*Response, error)
	ModelName() string
}

// DummyModel is a placeholder that returns an empty transcript. Useful for tests.
type DummyModel struct{}

func (DummyModel) Transcribe(_ context.Context, _ []byte, _ string) (*Response, error) {
	return &Response{Text: "", IsLast: true}, nil
}

func (DummyModel) ModelName() string { return "dummy" }
