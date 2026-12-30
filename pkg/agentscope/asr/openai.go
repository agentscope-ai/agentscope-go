package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// OpenAI ASR endpoint contract (documented, not live-verified):
//
//	POST {BaseURL}/audio/transcriptions
//	Authorization: Bearer <API key>
//	Content-Type: multipart/form-data
//	  file:            (filename, audio bytes)
//	  model:           e.g. "gpt-4o-mini-transcribe"
//	  response_format: "json"
//	  language:        optional ISO-639-1 code
//	  prompt:          optional transcription guidance
//
// The JSON response carries {"text": "..."}. This mirrors the Python
// OpenAIASRModel, which calls openai.audio.transcriptions.create.
//
// Live-provider testing has NOT been performed; tests use httptest only.

const defaultOpenAIASRBaseURL = "https://api.openai.com/v1"

// OpenAIConfig holds configuration for the OpenAI Audio Transcriptions model.
type OpenAIConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://api.openai.com/v1
	Model        string          // e.g. "gpt-4o-mini-transcribe"

	Language string // optional ISO-639-1 language code
	Prompt   string // optional transcription guidance

	HTTPClient *http.Client
}

// OpenAIASRModel implements Model using the OpenAI Audio Transcriptions API.
// It is safe for concurrent use. Requests are not automatically retried
// because the multipart body is streamed.
type OpenAIASRModel struct {
	apiKey   string
	baseURL  string
	model    string
	language string
	prompt   string
	client   *http.Client
}

// NewOpenAIASRModel creates an OpenAI batch ASR model.
func NewOpenAIASRModel(cfg *OpenAIConfig) (*OpenAIASRModel, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("asr: OpenAI API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("asr: model is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultOpenAIASRBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &OpenAIASRModel{
		apiKey:   apiKey,
		baseURL:  baseURL,
		model:    cfg.Model,
		language: cfg.Language,
		prompt:   cfg.Prompt,
		client:   client,
	}, nil
}

func (m *OpenAIASRModel) ModelName() string { return m.model }

// Transcribe uploads a complete recording and returns the final transcript.
func (m *OpenAIASRModel) Transcribe(ctx context.Context, audio []byte, filename string) (*Response, error) {
	if len(audio) == 0 {
		return nil, fmt.Errorf("asr: audio must not be empty")
	}
	if filename == "" {
		return nil, fmt.Errorf("asr: filename must not be empty")
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("asr: create form file: %w", err)
	}
	if _, err := part.Write(audio); err != nil {
		return nil, fmt.Errorf("asr: write audio: %w", err)
	}
	fields := map[string]string{"model": m.model, "response_format": "json"}
	if m.language != "" {
		fields["language"] = m.language
	}
	if m.prompt != "" {
		fields["prompt"] = m.prompt
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			return nil, fmt.Errorf("asr: write field %s: %w", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("asr: close multipart writer: %w", err)
	}

	url := m.baseURL + "/audio/transcriptions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return nil, fmt.Errorf("asr: new request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+m.apiKey)

	start := time.Now()
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OpenAI ASR API call failed: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("asr: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("asr: OpenAI ASR status %d: %s", resp.StatusCode, truncateBody(payload))
	}
	var decoded struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, fmt.Errorf("asr: decode response: %w", err)
	}
	return &Response{
		Text:   decoded.Text,
		IsLast: true,
		Usage:  &Usage{Time: time.Since(start).Seconds()},
	}, nil
}

func truncateBody(payload []byte) string {
	const limit = 512
	if len(payload) > limit {
		return string(payload[:limit]) + "..."
	}
	return string(payload)
}
