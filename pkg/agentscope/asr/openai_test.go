package asr

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewOpenAIASRModelValidation(t *testing.T) {
	if _, err := NewOpenAIASRModel(&OpenAIConfig{Model: "gpt-4o-mini-transcribe"}); err == nil {
		t.Fatal("expected error for missing API key")
	}
	if _, err := NewOpenAIASRModel(&OpenAIConfig{APIKey: "k"}); err == nil {
		t.Fatal("expected error for missing model")
	}
}

func TestOpenAIASRTranscribeMultipart(t *testing.T) {
	audio := []byte("fake-audio-bytes")
	var gotAuth, gotModel, gotFormat, gotLanguage, gotPrompt, gotFilename string
	var gotAudio []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/transcriptions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			return
		}
		gotModel = r.FormValue("model")
		gotFormat = r.FormValue("response_format")
		gotLanguage = r.FormValue("language")
		gotPrompt = r.FormValue("prompt")
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("form file: %v", err)
			return
		}
		defer file.Close()
		gotFilename = header.Filename
		gotAudio, _ = io.ReadAll(file)
		_, _ = w.Write([]byte(`{"text": "transcribed speech"}`))
	}))
	defer server.Close()

	model, err := NewOpenAIASRModel(&OpenAIConfig{
		APIKey:     "test-key",
		BaseURL:    server.URL,
		Model:      "gpt-4o-mini-transcribe",
		Language:   "en",
		Prompt:     "technical vocabulary",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Transcribe(context.Background(), audio, "speech.mp3")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "transcribed speech" || !resp.IsLast {
		t.Errorf("response = %+v", resp)
	}
	if gotAuth != "Bearer test-key" || gotModel != "gpt-4o-mini-transcribe" || gotFormat != "json" ||
		gotLanguage != "en" || gotPrompt != "technical vocabulary" || gotFilename != "speech.mp3" || !bytes.Equal(gotAudio, audio) {
		t.Errorf("multipart fields wrong: auth=%q model=%q format=%q lang=%q prompt=%q file=%q audio=%q",
			gotAuth, gotModel, gotFormat, gotLanguage, gotPrompt, gotFilename, gotAudio)
	}
}

func TestOpenAIASROmitsOptionalFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		if _, ok := r.MultipartForm.Value["language"]; ok {
			t.Error("language should be omitted when unset")
		}
		if _, ok := r.MultipartForm.Value["prompt"]; ok {
			t.Error("prompt should be omitted when unset")
		}
		_, _ = w.Write([]byte(`{"text": ""}`))
	}))
	defer server.Close()

	model, err := NewOpenAIASRModel(&OpenAIConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Transcribe(context.Background(), []byte{1}, "a.wav")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "" {
		t.Errorf("empty transcript expected, got %q", resp.Text)
	}
}

func TestOpenAIASRHTTPErrorAndValidation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error": {"message": "rate limited"}}`))
	}))
	defer server.Close()

	model, err := NewOpenAIASRModel(&OpenAIConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := model.Transcribe(context.Background(), nil, "a.wav"); err == nil {
		t.Error("expected error for empty audio")
	}
	if _, err := model.Transcribe(context.Background(), []byte{1}, ""); err == nil {
		t.Error("expected error for empty filename")
	}
	_, err = model.Transcribe(context.Background(), []byte{1}, "a.wav")
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("expected 429 error, got %v", err)
	}
}

func TestOpenAIASRModelNameAndInterface(t *testing.T) {
	var _ Model = (*OpenAIASRModel)(nil)
	model, err := NewOpenAIASRModel(&OpenAIConfig{APIKey: "k", Model: "gpt-4o-mini-transcribe"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if model.ModelName() != "gpt-4o-mini-transcribe" {
		t.Errorf("ModelName = %q", model.ModelName())
	}
}
