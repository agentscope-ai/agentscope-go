package videogen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewDashScopeVideoModelValidation(t *testing.T) {
	if _, err := NewDashScopeVideoModel(&DashScopeConfig{Model: "wan2.2-t2v-plus"}); err == nil {
		t.Error("expected error for missing API key")
	}
	if _, err := NewDashScopeVideoModel(&DashScopeConfig{APIKey: "k"}); err == nil {
		t.Error("expected error for missing model")
	}
	var _ Model = (*DashScopeVideoModel)(nil)
}

func TestDashScopeVideoGenerateSuccess(t *testing.T) {
	var submitBody map[string]any
	var gotAsyncHeader, gotTaskPath string
	var taskCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/services/aigc/video-generation/video-synthesis":
			gotAsyncHeader = r.Header.Get("X-DashScope-Async")
			payload, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(payload, &submitBody); err != nil {
				t.Errorf("submit body: %v", err)
			}
			_, _ = w.Write([]byte(`{"output": {"task_id": "vt-1", "task_status": "PENDING"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/tasks/"):
			gotTaskPath = r.URL.Path
			if taskCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"output": {"task_status": "RUNNING"}}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"output": {"task_status": "SUCCEEDED", "video_url": "https://cdn.example.com/v.mp4"},
				"usage": {"video_count": 1, "video_duration": 5}
			}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	model, err := NewDashScopeVideoModel(&DashScopeConfig{
		APIKey:       "test-key",
		BaseURL:      server.URL,
		Model:        "wan2.2-t2v-plus",
		HTTPClient:   server.Client(),
		PollInterval: time.Millisecond,
		WaitTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Generate(context.Background(), Request{
		Prompt:   "a drone shot of mountains",
		ImageURL: "https://example.com/frame.png",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.VideoURL != "https://cdn.example.com/v.mp4" || resp.TaskID != "vt-1" || resp.MediaType != "video/mp4" {
		t.Errorf("response = %+v", resp)
	}
	if resp.Usage == nil || resp.Usage.VideoCount != 1 || resp.Usage.VideoDuration != 5 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if gotAsyncHeader != "enable" || gotTaskPath != "/api/v1/tasks/vt-1" {
		t.Errorf("async header = %q, task path = %q", gotAsyncHeader, gotTaskPath)
	}
	input := submitBody["input"].(map[string]any)
	params := submitBody["parameters"].(map[string]any)
	if input["prompt"] != "a drone shot of mountains" || input["img_url"] != "https://example.com/frame.png" ||
		params["size"] != "1920*1080" || params["duration"] != float64(5) {
		t.Errorf("submit body = %v", submitBody)
	}
}

func TestDashScopeVideoGenerateFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
			_, _ = w.Write([]byte(`{"output": {"task_status": "FAILED", "code": "InternalError", "message": "boom"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"output": {"task_id": "vt-2"}}`))
	}))
	defer server.Close()

	model, err := NewDashScopeVideoModel(&DashScopeConfig{
		APIKey: "k", BaseURL: server.URL, Model: "m", PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := model.Generate(context.Background(), Request{Prompt: ""}); err == nil {
		t.Error("expected error for empty prompt")
	}
	if _, err := model.Generate(context.Background(), Request{Prompt: "p", Duration: -1}); err == nil {
		t.Error("expected error for negative duration")
	}
	_, err = model.Generate(context.Background(), Request{Prompt: "p"})
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("expected task failure, got %v", err)
	}
}

func TestDashScopeVideoGenerateContextCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
			_, _ = w.Write([]byte(`{"output": {"task_status": "RUNNING"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"output": {"task_id": "vt-3"}}`))
	}))
	defer server.Close()

	model, err := NewDashScopeVideoModel(&DashScopeConfig{
		APIKey: "k", BaseURL: server.URL, Model: "m", PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = model.Generate(ctx, Request{Prompt: "p"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
}
