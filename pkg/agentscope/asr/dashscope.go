package asr

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// DashScope ASR endpoint contract (documented, not live-verified):
//
//	POST {BaseURL}/api/v1/services/aigc/multimodal-generation/generation
//	Authorization: Bearer <API key>
//	{
//	  "model": "<qwen ASR model>",
//	  "input": {"messages": [{"role": "user", "content": [
//	    {"type": "input_audio", "input_audio": {"data": "data:audio/wav;base64,..."}}
//	  ]}]},
//	  "parameters": {"format": "wav", "language_hints": ["zh", "en"]}
//	}
//
// The response carries output.text with the transcript. This mirrors the
// Python DashScopeASRModel, which sends a base64 data URI through
// dashscope.MultiModalConversation.call and reads output.text.
//
// Live-provider testing has NOT been performed; tests use httptest only.

const defaultDashScopeASRBaseURL = "https://dashscope.aliyuncs.com"

var audioFormats = map[string]struct {
	format    string
	mediaType string
}{
	".aac":  {"aac", "audio/aac"},
	".amr":  {"amr", "audio/amr"},
	".flac": {"flac", "audio/flac"},
	".m4a":  {"m4a", "audio/mp4"},
	".mp3":  {"mp3", "audio/mpeg"},
	".mp4":  {"mp4", "audio/mp4"},
	".mpeg": {"mpeg", "audio/mpeg"},
	".ogg":  {"ogg", "audio/ogg"},
	".opus": {"opus", "audio/opus"},
	".wav":  {"wav", "audio/wav"},
	".webm": {"webm", "audio/webm"},
}

// DashScopeConfig holds configuration for the DashScope ASR model.
type DashScopeConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com; compatible-mode URLs are normalized
	Model        string          // e.g. "qwen3-asr-flash"

	// LanguageHints optionally biases recognition toward up to four languages.
	LanguageHints []string

	HTTPClient *http.Client
}

// DashScopeASRModel implements Model using DashScope's native multimodal
// generation API. It is safe for concurrent use.
type DashScopeASRModel struct {
	apiKey        string
	baseURL       string
	model         string
	languageHints []string
	client        *http.Client
}

// NewDashScopeASRModel creates a DashScope batch ASR model.
func NewDashScopeASRModel(cfg *DashScopeConfig) (*DashScopeASRModel, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("asr: DashScope API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("asr: model is required")
	}
	if len(cfg.LanguageHints) > 4 {
		return nil, fmt.Errorf("asr: at most four language hints are supported")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultDashScopeASRBaseURL
	}
	const compatibleSuffix = "/compatible-mode/v1"
	baseURL = strings.TrimSuffix(baseURL, compatibleSuffix)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &DashScopeASRModel{
		apiKey:        apiKey,
		baseURL:       baseURL,
		model:         cfg.Model,
		languageHints: append([]string(nil), cfg.LanguageHints...),
		client:        client,
	}, nil
}

func (m *DashScopeASRModel) ModelName() string { return m.model }

// Transcribe sends a complete recording and returns the final transcript.
func (m *DashScopeASRModel) Transcribe(ctx context.Context, audio []byte, filename string) (*Response, error) {
	if len(audio) == 0 {
		return nil, fmt.Errorf("asr: audio must not be empty")
	}
	if filename == "" {
		return nil, fmt.Errorf("asr: filename must not be empty")
	}
	suffix := strings.ToLower(filepath.Ext(filename))
	audioFormat, ok := audioFormats[suffix]
	if !ok {
		return nil, fmt.Errorf("asr: unsupported audio file format: %q", suffix)
	}

	dataURI := "data:" + audioFormat.mediaType + ";base64," + base64.StdEncoding.EncodeToString(audio)
	params := dashScopeASRParameters{Format: audioFormat.format, LanguageHints: m.languageHints}
	reqBody := dashScopeASRRequest{
		Model: m.model,
		Input: dashScopeASRInput{
			Messages: []dashScopeASRMessage{{
				Role:    "user",
				Content: []dashScopeASRContent{{Type: "input_audio", InputAudio: dashScopeASRAudio{Data: dataURI}}},
			}},
		},
		Parameters: params,
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + m.apiKey,
	}
	url := m.baseURL + "/api/v1/services/aigc/multimodal-generation/generation"

	start := time.Now()
	var resp dashScopeASRResponse
	if err := httpx.DoJSONRequest(ctx, m.client, http.MethodPost, url, reqBody, &resp, headers); err != nil {
		return nil, fmt.Errorf("DashScope ASR API call failed: %w", err)
	}
	if resp.Output.Text == nil {
		return nil, fmt.Errorf("asr: DashScope response did not contain text")
	}

	var usage *Usage
	if resp.Usage.InputTokens > 0 || resp.Usage.OutputTokens > 0 {
		usage = &Usage{
			InputTokens:  resp.Usage.InputTokens,
			OutputTokens: resp.Usage.OutputTokens,
			Time:         time.Since(start).Seconds(),
		}
	}
	return &Response{Text: *resp.Output.Text, IsLast: true, Usage: usage}, nil
}

// --- wire types ---

type dashScopeASRRequest struct {
	Model      string                 `json:"model"`
	Input      dashScopeASRInput      `json:"input"`
	Parameters dashScopeASRParameters `json:"parameters"`
}

type dashScopeASRInput struct {
	Messages []dashScopeASRMessage `json:"messages"`
}

type dashScopeASRMessage struct {
	Role    string                `json:"role"`
	Content []dashScopeASRContent `json:"content"`
}

type dashScopeASRContent struct {
	Type       string            `json:"type"`
	InputAudio dashScopeASRAudio `json:"input_audio"`
}

type dashScopeASRAudio struct {
	Data string `json:"data"`
}

type dashScopeASRParameters struct {
	Format        string   `json:"format"`
	LanguageHints []string `json:"language_hints,omitempty"`
}

type dashScopeASRResponse struct {
	Output struct {
		Text *string `json:"text"`
	} `json:"output"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}
