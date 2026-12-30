package imagegen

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

func TestNewDashScopeImageModelValidation(t *testing.T) {
	if _, err := NewDashScopeImageModel(&DashScopeConfig{Model: "wanx2.1-t2i-turbo"}); err == nil {
		t.Error("expected error for missing API key")
	}
	if _, err := NewDashScopeImageModel(&DashScopeConfig{APIKey: "k"}); err == nil {
		t.Error("expected error for missing model")
	}
	var _ Model = (*DashScopeImageModel)(nil)
}

func TestDashScopeImageGenerateSuccess(t *testing.T) {
	var submitBody map[string]any
	var gotAsyncHeader, gotAuth, gotTaskPath string
	var taskCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/services/aigc/text2image/image-synthesis":
			gotAsyncHeader = r.Header.Get("X-DashScope-Async")
			gotAuth = r.Header.Get("Authorization")
			payload, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(payload, &submitBody); err != nil {
				t.Errorf("submit body: %v", err)
			}
			_, _ = w.Write([]byte(`{"output": {"task_id": "task-1", "task_status": "PENDING"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/tasks/"):
			gotTaskPath = r.URL.Path
			if taskCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"output": {"task_status": "RUNNING"}}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"output": {"task_status": "SUCCEEDED", "results": [
					{"url": "https://cdn.example.com/1.png"},
					{"b64_image": "aGVsbG8="}
				]},
				"usage": {"image_count": 2}
			}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	model, err := NewDashScopeImageModel(&DashScopeConfig{
		APIKey:       "test-key",
		BaseURL:      server.URL,
		Model:        "wanx2.1-t2i-turbo",
		HTTPClient:   server.Client(),
		PollInterval: time.Millisecond,
		WaitTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := model.Generate(context.Background(), Request{
		Prompt:         "a red panda",
		NegativePrompt: "blurry",
		Count:          2,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.TaskID != "task-1" || len(resp.Images) != 2 {
		t.Fatalf("response = %+v", resp)
	}
	if resp.Images[0].URL != "https://cdn.example.com/1.png" || resp.Images[0].MediaType != "image/png" {
		t.Errorf("image 0 = %+v", resp.Images[0])
	}
	if resp.Images[1].Base64 != "aGVsbG8=" {
		t.Errorf("image 1 = %+v", resp.Images[1])
	}
	if resp.Usage == nil || resp.Usage.ImageCount != 2 {
		t.Errorf("usage = %+v", resp.Usage)
	}

	if gotAsyncHeader != "enable" || gotAuth != "Bearer test-key" {
		t.Errorf("submit headers: async=%q auth=%q", gotAsyncHeader, gotAuth)
	}
	if gotTaskPath != "/api/v1/tasks/task-1" {
		t.Errorf("task path = %q", gotTaskPath)
	}
	input := submitBody["input"].(map[string]any)
	params := submitBody["parameters"].(map[string]any)
	if submitBody["model"] != "wanx2.1-t2i-turbo" || input["prompt"] != "a red panda" || input["negative_prompt"] != "blurry" ||
		params["size"] != "1024*1024" || params["n"] != float64(2) {
		t.Errorf("submit body = %v", submitBody)
	}
	if taskCalls.Load() < 2 {
		t.Errorf("expected polling, got %d task calls", taskCalls.Load())
	}
}

func TestDashScopeImageGenerateTaskFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
			_, _ = w.Write([]byte(`{"output": {"task_status": "FAILED", "code": "InvalidParameter", "message": "bad size"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"output": {"task_id": "task-2"}}`))
	}))
	defer server.Close()

	model, err := NewDashScopeImageModel(&DashScopeConfig{
		APIKey: "k", BaseURL: server.URL, Model: "m", PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	_, err = model.Generate(context.Background(), Request{Prompt: "p"})
	if err == nil || !strings.Contains(err.Error(), "InvalidParameter") || !strings.Contains(err.Error(), "bad size") {
		t.Fatalf("expected task failure error, got %v", err)
	}
}

func TestDashScopeImageGenerateSubmitErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Fail") == "status" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code": "InvalidParameter", "message": "nope"}`))
			return
		}
		_, _ = w.Write([]byte(`{"output": {}}`))
	}))
	defer server.Close()

	model, err := NewDashScopeImageModel(&DashScopeConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := model.Generate(context.Background(), Request{Prompt: " "}); err == nil {
		t.Error("expected error for empty prompt")
	}
	if _, err := model.Generate(context.Background(), Request{Prompt: "p", Count: 5}); err == nil {
		t.Error("expected error for count > 4")
	}
	if _, err := model.Generate(context.Background(), Request{Prompt: "p"}); err == nil || !strings.Contains(err.Error(), "task_id") {
		t.Errorf("expected missing task_id error, got %v", err)
	}
}

func TestDashScopeImageGenerateContextCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
			_, _ = w.Write([]byte(`{"output": {"task_status": "RUNNING"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"output": {"task_id": "task-3"}}`))
	}))
	defer server.Close()

	model, err := NewDashScopeImageModel(&DashScopeConfig{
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
