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
	if _, err := NewDashScopeASRModel(&DashScopeConfig{
		APIKey: "k", Model: "m", LanguageHints: []string{"a", "b", "c", "d", "e"},
	}); err == nil {
		t.Fatal("expected error for more than four language hints")
	}
}

func TestDashScopeASRTranscribeRequestAndResponse(t *testing.T) {
	audio := []byte{0x52, 0x49, 0x46, 0x46, 0x01, 0x02}
	var gotPath, gotAuth string
	var gotBody dashScopeASRRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		payload, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(payload, &gotBody); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		_, _ = w.Write([]byte(`{"output": {"text": "hello world"}, "usage": {"input_tokens": 12, "output_tokens": 3}, "request_id": "req-1"}`))
	}))
	defer server.Close()

	model, err := NewDashScopeASRModel(&DashScopeConfig{
		APIKey:        "test-key",
		BaseURL:       server.URL + "/compatible-mode/v1",
		Model:         "qwen3-asr-flash",
		LanguageHints: []string{"en"},
		HTTPClient:    server.Client(),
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
	if gotBody.Model != "qwen3-asr-flash" || gotBody.Parameters.Format != "wav" ||
		len(gotBody.Parameters.LanguageHints) != 1 || gotBody.Parameters.LanguageHints[0] != "en" {
		t.Errorf("request parameters wrong: %+v", gotBody)
	}
	content := gotBody.Input.Messages[0].Content[0]
	if content.Type != "input_audio" {
		t.Fatalf("content type = %q", content.Type)
	}
	prefix := "data:audio/wav;base64,"
	if !strings.HasPrefix(content.InputAudio.Data, prefix) {
		t.Fatalf("data URI prefix wrong: %q", content.InputAudio.Data)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(content.InputAudio.Data, prefix))
	if err != nil || !bytes.Equal(decoded, audio) {
		t.Errorf("audio round-trip failed: %v", err)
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output": {}}`))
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
