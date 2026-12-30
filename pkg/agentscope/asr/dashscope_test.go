package asr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func TestNewDashScopeASRModelValidation(t *testing.T) {
	if _, err := NewDashScopeASRModel(&DashScopeConfig{Model: "qwen3-asr-flash"}); err == nil {
		t.Fatal("expected error for missing API key")
	}
	if _, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k"}); err == nil {
		t.Fatal("expected error for missing model")
	}
	if _, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "m", Language: "en"}); err != nil {
		t.Fatalf("optional language rejected: %v", err)
	}
}

func TestDashScopeASRTranscribeRequestAndResponse(t *testing.T) {
	audio := []byte{0x52, 0x49, 0x46, 0x46, 0x01, 0x02}
	var gotPath, gotAuth string
	var gotBody dashScopeASRRequest
	var gotRaw map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		payload, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(payload, &gotBody); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		if err := json.Unmarshal(payload, &gotRaw); err != nil {
			t.Errorf("bad request body (raw): %v", err)
		}
		// Success response in the documented native shape (adapted from the
		// qwen-asr API reference example; token counts exercise both details).
		_, _ = w.Write([]byte(`{
			"output": {"choices": [{"finish_reason": "stop", "message": {
				"annotations": [{"language": "en", "type": "audio_info", "emotion": "neutral"}],
				"content": [{"text": "hello world"}],
				"role": "assistant"
			}}]},
			"usage": {"input_tokens_details": {"text_tokens": 12}, "output_tokens_details": {"text_tokens": 3}, "seconds": 1},
			"request_id": "req-1"
		}`))
	}))
	defer server.Close()

	model, err := NewDashScopeASRModel(&DashScopeConfig{
		APIKey:     "test-key",
		BaseURL:    server.URL + "/compatible-mode/v1",
		Model:      "qwen3-asr-flash",
		Language:   "en",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Transcribe(context.Background(), audio, "clip.WAV")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "hello world" || !resp.IsLast {
		t.Errorf("response = %+v", resp)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 3 {
		t.Errorf("usage = %+v", resp.Usage)
	}

	if gotPath != "/api/v1/services/aigc/multimodal-generation/generation" {
		t.Errorf("path = %q (compatible-mode suffix should be normalized)", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotBody.Model != "qwen3-asr-flash" {
		t.Errorf("model = %q", gotBody.Model)
	}
	if gotBody.Parameters.ResultFormat != "message" {
		t.Errorf("parameters.result_format = %q, want \"message\"", gotBody.Parameters.ResultFormat)
	}
	if gotBody.Parameters.ASROptions == nil || gotBody.Parameters.ASROptions.Language != "en" {
		t.Errorf("parameters.asr_options = %+v, want language en", gotBody.Parameters.ASROptions)
	}
	content := gotBody.Input.Messages[0].Content[0]
	prefix := "data:audio/wav;base64,"
	if !strings.HasPrefix(content.Audio, prefix) {
		t.Fatalf("audio data URI prefix wrong: %q", content.Audio)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(content.Audio, prefix))
	if err != nil || !bytes.Equal(decoded, audio) {
		t.Errorf("audio round-trip failed: %v", err)
	}
	rawParams, _ := gotRaw["parameters"].(map[string]any)
	for _, key := range []string{"format", "language_hints"} {
		if _, present := rawParams[key]; present {
			t.Errorf("parameters carries undocumented key %q", key)
		}
	}
	rawInput, _ := gotRaw["input"].(map[string]any)
	rawMessages, _ := rawInput["messages"].([]any)
	rawMsg, _ := rawMessages[0].(map[string]any)
	rawContent, _ := rawMsg["content"].([]any)
	rawItem, _ := rawContent[0].(map[string]any)
	if _, present := rawItem["input_audio"]; present {
		t.Errorf("content[0] uses input_audio (compatible-mode shape): %v", rawItem)
	}
	if _, ok := rawItem["audio"].(string); !ok {
		t.Errorf("content[0].audio missing: %v", rawItem)
	}
}

// TestDashScopeASRDocumentedSuccessResponse replays the success response
// documented for qwen3-asr-flash in the DashScope-native HTTP API reference:
// https://www.alibabacloud.com/help/en/model-studio/qwen-asr-api-reference
// (DashScope synchronous calls -> response example). The transcript lives in
// output.choices[0].message.content[0].text, not output.text.
func TestDashScopeASRDocumentedSuccessResponse(t *testing.T) {
	const documentedResponse = `{
  "output": {
    "choices": [
      {
        "finish_reason": "stop",
        "message": {
          "annotations": [
            {"language": "zh", "type": "audio_info", "emotion": "neutral"}
          ],
          "content": [
            {"text": "Welcome to Alibaba Cloud."}
          ],
          "role": "assistant"
        }
      }
    ]
  },
  "usage": {
    "input_tokens_details": {"text_tokens": 0},
    "output_tokens_details": {"text_tokens": 6},
    "seconds": 1
  },
  "request_id": "568e2bf0-d6f2-97f8-9f15-a57b11dc6977"
}`
	audio := []byte{0x52, 0x49, 0x46, 0x46, 0x01, 0x02}
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(payload, &gotBody); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		_, _ = w.Write([]byte(documentedResponse))
	}))
	defer server.Close()

	model, err := NewDashScopeASRModel(&DashScopeConfig{
		APIKey:     "test-key",
		BaseURL:    server.URL,
		Model:      "qwen3-asr-flash",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Transcribe(context.Background(), audio, "clip.wav")

	// Request shape: the native contract carries the audio as a string in
	// content[0].audio; input_audio.data is the OpenAI-compatible-mode shape.
	input, _ := gotBody["input"].(map[string]any)
	messages, _ := input["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %v", gotBody["input"])
	}
	msg, _ := messages[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v", msg)
	}
	item, _ := content[0].(map[string]any)
	if _, hasInputAudio := item["input_audio"]; hasInputAudio {
		t.Errorf("content[0] uses input_audio (compatible-mode shape), want native audio string: %v", item)
	}
	audioField, ok := item["audio"].(string)
	if !ok {
		t.Errorf("content[0].audio missing or not a string: %v", item)
	} else {
		const prefix = "data:audio/wav;base64,"
		if !strings.HasPrefix(audioField, prefix) {
			t.Errorf("audio data URI prefix wrong: %q", audioField)
		}
		decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(audioField, prefix))
		if decErr != nil || !bytes.Equal(decoded, audio) {
			t.Errorf("audio round-trip failed: %v", decErr)
		}
	}
	params, _ := gotBody["parameters"].(map[string]any)
	if params["result_format"] != "message" {
		t.Errorf("parameters.result_format = %v, want \"message\"", params["result_format"])
	}
	for _, key := range []string{"format", "language_hints"} {
		if _, present := params[key]; present {
			t.Errorf("parameters carries undocumented key %q", key)
		}
	}
	if _, present := params["asr_options"]; present {
		t.Errorf("asr_options should be omitted when no language is configured: %v", params)
	}

	if err != nil {
		t.Fatalf("documented success response rejected: %v", err)
	}
	if resp.Text != "Welcome to Alibaba Cloud." || !resp.IsLast {
		t.Errorf("response = %+v", resp)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 0 || resp.Usage.OutputTokens != 6 {
		t.Errorf("usage = %+v, want input_tokens_details/output_tokens_details mapped", resp.Usage)
	}
}

func TestDashScopeASRInputValidation(t *testing.T) {
	model, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "m", BaseURL: "http://127.0.0.1:0"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := model.Transcribe(context.Background(), nil, "a.wav"); err == nil {
		t.Error("expected error for empty audio")
	}
	if _, err := model.Transcribe(context.Background(), []byte{1}, ""); err == nil {
		t.Error("expected error for empty filename")
	}
	if _, err := model.Transcribe(context.Background(), []byte{1}, "a.xyz"); err == nil {
		t.Error("expected error for unsupported format")
	}
}

func TestDashScopeASRHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "InvalidParameter", "message": "bad audio"}`))
	}))
	defer server.Close()

	model, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "m", BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := model.Transcribe(context.Background(), []byte{1}, "a.wav"); err == nil {
		t.Fatal("expected 400 error")
	} else {
		var statusErr *httpx.StatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 StatusError, got %v", err)
		}
	}
}

func TestDashScopeASRMissingText(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty output", `{"output": {}}`},
		{"empty choices", `{"output": {"choices": []}}`},
		{"empty content", `{"output": {"choices": [{"message": {"content": []}}]}}`},
		{"no text block", `{"output": {"choices": [{"message": {"content": [{"type": "audio_info"}]}}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			model, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "m", BaseURL: server.URL})
			if err != nil {
				t.Fatalf("constructor: %v", err)
			}
			_, err = model.Transcribe(context.Background(), []byte{1}, "a.wav")
			if err == nil || !strings.Contains(err.Error(), "did not contain text") {
				t.Fatalf("expected missing-text error, got %v", err)
			}
		})
	}
}

func TestDashScopeASRTextBlocks(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"concatenated blocks", `[{"text": "Hello "}, {"text": "world"}]`, "Hello world"},
		{"present empty text", `[{"text": ""}]`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"output": {"choices": [{"message": {"content": ` + tc.content + `}}]}}`))
			}))
			defer server.Close()

			model, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "m", BaseURL: server.URL})
			if err != nil {
				t.Fatalf("constructor: %v", err)
			}
			resp, err := model.Transcribe(context.Background(), []byte{1}, "a.wav")
			if err != nil {
				t.Fatalf("transcribe: %v", err)
			}
			if resp.Text != tc.want || !resp.IsLast {
				t.Errorf("response = %+v, want text %q", resp, tc.want)
			}
			if resp.Usage != nil {
				t.Errorf("usage = %+v, want nil without token details", resp.Usage)
			}
		})
	}
}

func TestDashScopeASRModelNameAndInterface(t *testing.T) {
	var _ Model = (*DashScopeASRModel)(nil)
	model, err := NewDashScopeASRModel(&DashScopeConfig{APIKey: "k", Model: "qwen3-asr-flash"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if model.ModelName() != "qwen3-asr-flash" {
		t.Errorf("ModelName = %q", model.ModelName())
	}
}
