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
//	  "model": "qwen3-asr-flash",
//	  "input": {"messages": [{"role": "user", "content": [
//	    {"audio": "data:audio/wav;base64,..."}
//	  ]}]},
//	  "parameters": {"result_format": "message", "asr_options": {"language": "en"}}
//	}
//
// The transcript is returned in output.choices[0].message.content[].text and
// token usage in usage.input_tokens_details / usage.output_tokens_details, as
// documented for qwen3-asr-flash (DashScope synchronous calls):
// https://www.alibabacloud.com/help/en/model-studio/qwen-asr-api-reference
//
// This deliberately differs from the Python DashScopeASRModel
// (src/agentscope/asr/_dashscope/_model.py in agentscope-ai/agentscope), which
// sends input_audio.data and reads output.text through the DashScope SDK for
// its default qwen-audio-3.1-asr-flash model. input_audio is the OpenAI-compatible-mode
// content shape; this client speaks the DashScope-native HTTP contract, whose
// documented content item is a plain audio string. The core content/response
// shapes are endpoint-wide; asr_options.language is documented for qwen3-asr
// (the qwen-audio-asr family uses language_hints/format instead).
//
// Live-provider testing has NOT been performed; tests use httptest only.

const defaultDashScopeASRBaseURL = "https://dashscope.aliyuncs.com"

var audioFormats = map[string]string{
	".aac":  "audio/aac",
	".amr":  "audio/amr",
	".flac": "audio/flac",
	".m4a":  "audio/mp4",
	".mp3":  "audio/mpeg",
	".mp4":  "audio/mp4",
	".mpeg": "audio/mpeg",
	".ogg":  "audio/ogg",
	".opus": "audio/opus",
	".wav":  "audio/wav",
	".webm": "audio/webm",
}

// DashScopeConfig holds configuration for the DashScope ASR model.
type DashScopeConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com; compatible-mode URLs are normalized
	Model        string          // e.g. "qwen3-asr-flash"

	// Language optionally biases recognition toward a single language code
	// (e.g. "en", "zh"), sent as asr_options.language. Leave it empty for
	// automatic detection or mixed-language audio; the API accepts at most
	// one language.
	Language string

	HTTPClient *http.Client
}

// DashScopeASRModel implements Model using DashScope's native multimodal
// generation API. It is safe for concurrent use.
type DashScopeASRModel struct {
	apiKey   string
	baseURL  string
	model    string
	language string
	client   *http.Client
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
		apiKey:   apiKey,
		baseURL:  baseURL,
		model:    cfg.Model,
		language: cfg.Language,
		client:   client,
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
	mediaType, ok := audioFormats[suffix]
	if !ok {
		return nil, fmt.Errorf("asr: unsupported audio file format: %q", suffix)
	}

	dataURI := "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(audio)
	params := dashScopeASRParameters{ResultFormat: "message"}
	if m.language != "" {
		params.ASROptions = &dashScopeASROptions{Language: m.language}
	}
	reqBody := dashScopeASRRequest{
		Model: m.model,
		Input: dashScopeASRInput{
			Messages: []dashScopeASRMessage{{
				Role:    "user",
				Content: []dashScopeASRContent{{Audio: dataURI}},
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
	text, ok := resp.transcript()
	if !ok {
		return nil, fmt.Errorf("asr: DashScope response did not contain text")
	}

	var usage *Usage
	inTokens := resp.Usage.InputTokensDetails.TextTokens
	outTokens := resp.Usage.OutputTokensDetails.TextTokens
	if inTokens > 0 || outTokens > 0 {
		usage = &Usage{
			InputTokens:  inTokens,
			OutputTokens: outTokens,
			Time:         time.Since(start).Seconds(),
		}
	}
	return &Response{Text: text, IsLast: true, Usage: usage}, nil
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

// dashScopeASRContent is the DashScope-native multimodal content item: audio
// carries a public URL or a base64 data URI. The input_audio object is the
// OpenAI-compatible-mode shape and is not used by this endpoint.
type dashScopeASRContent struct {
	Audio string `json:"audio"`
}

type dashScopeASRParameters struct {
	// ResultFormat "message" selects the documented
	// output.choices[0].message.content response shape.
	ResultFormat string               `json:"result_format"`
	ASROptions   *dashScopeASROptions `json:"asr_options,omitempty"`
}

type dashScopeASROptions struct {
	Language string `json:"language,omitempty"`
}

type dashScopeASRResponse struct {
	Output struct {
		Choices []dashScopeASRChoice `json:"choices"`
	} `json:"output"`
	Usage struct {
		InputTokensDetails  dashScopeASRTokenDetails `json:"input_tokens_details"`
		OutputTokensDetails dashScopeASRTokenDetails `json:"output_tokens_details"`
	} `json:"usage"`
}

type dashScopeASRChoice struct {
	Message dashScopeASRChoiceMessage `json:"message"`
}

type dashScopeASRChoiceMessage struct {
	Content []dashScopeASRTextBlock `json:"content"`
}

type dashScopeASRTextBlock struct {
	Text *string `json:"text"`
}

type dashScopeASRTokenDetails struct {
	TextTokens int `json:"text_tokens"`
}

// transcript extracts the transcript from the first choice's message content,
// concatenating text blocks in order. It reports false when no text block is
// present, distinguishing a missing transcript from an empty one.
func (r *dashScopeASRResponse) transcript() (string, bool) {
	if len(r.Output.Choices) == 0 {
		return "", false
	}
	var b strings.Builder
	found := false
	for _, part := range r.Output.Choices[0].Message.Content {
		if part.Text != nil {
			b.WriteString(*part.Text)
			found = true
		}
	}
	return b.String(), found
}
