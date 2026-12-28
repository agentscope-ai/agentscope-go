package imagegen

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// DashScope image generation endpoint contract (documented, not live-verified):
//
// Submit:
//
//	POST {BaseURL}/api/v1/services/aigc/text2image/image-synthesis
//	Authorization: Bearer <API key>
//	X-DashScope-Async: enable
//	{"model": "...", "input": {"prompt": "...", "negative_prompt": "..."},
//	 "parameters": {"size": "1024*1024", "n": 1}}
//	→ {"output": {"task_id": "...", "task_status": "PENDING"}}
//
// Poll:
//
//	GET {BaseURL}/api/v1/tasks/{task_id}
//	→ {"output": {"task_status": "PENDING|RUNNING|SUCCEEDED|FAILED|UNKNOWN",
//	              "results": [{"url": "..."}], "code": "...", "message": "..."},
//	   "usage": {"image_count": 1}}
//
// Live-provider testing has NOT been performed; tests use httptest only.

const (
	defaultImageBaseURL      = "https://dashscope.aliyuncs.com"
	defaultImageSize         = "1024*1024"
	defaultImagePollInterval = 2 * time.Second
	defaultImageWaitTimeout  = 5 * time.Minute
	maxImageCount            = 4
)

// DashScopeConfig configures the DashScope image generation model.
type DashScopeConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com
	Model        string          // e.g. "wanx2.1-t2i-turbo"
	HTTPClient   *http.Client

	PollInterval time.Duration // task poll interval, default 2s
	WaitTimeout  time.Duration // overall wait budget, default 5m
}

// DashScopeImageModel implements Model using DashScope's asynchronous
// text-to-image synthesis API. It is safe for concurrent use.
type DashScopeImageModel struct {
	apiKey       string
	baseURL      string
	model        string
	client       *http.Client
	pollInterval time.Duration
	waitTimeout  time.Duration
}

// NewDashScopeImageModel creates a DashScope image generation model.
func NewDashScopeImageModel(cfg *DashScopeConfig) (*DashScopeImageModel, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("imagegen: DashScope API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("imagegen: model is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultImageBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultImagePollInterval
	}
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = defaultImageWaitTimeout
	}
	return &DashScopeImageModel{
		apiKey:       apiKey,
		baseURL:      baseURL,
		model:        cfg.Model,
		client:       client,
		pollInterval: cfg.PollInterval,
		waitTimeout:  cfg.WaitTimeout,
	}, nil
}

func (m *DashScopeImageModel) ModelName() string { return m.model }

// Generate submits a synthesis task and waits for it to succeed.
func (m *DashScopeImageModel) Generate(ctx context.Context, req Request) (*Response, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, fmt.Errorf("imagegen: prompt is required")
	}
	if req.Count == 0 {
		req.Count = 1
	}
	if req.Count < 1 || req.Count > maxImageCount {
		return nil, fmt.Errorf("imagegen: count must be between 1 and %d", maxImageCount)
	}
	if req.Size == "" {
		req.Size = defaultImageSize
	}

	submitBody := map[string]any{
		"model": m.model,
		"input": map[string]any{"prompt": req.Prompt},
		"parameters": map[string]any{
			"size": req.Size,
			"n":    req.Count,
		},
	}
	if req.NegativePrompt != "" {
		submitBody["input"].(map[string]any)["negative_prompt"] = req.NegativePrompt
	}
	headers := map[string]string{
		"Content-Type":      "application/json",
		"Authorization":     "Bearer " + m.apiKey,
		"X-DashScope-Async": "enable",
	}
	url := m.baseURL + "/api/v1/services/aigc/text2image/image-synthesis"
	var submit struct {
		Output struct {
			TaskID string `json:"task_id"`
		} `json:"output"`
	}
	if err := httpx.DoJSONRequest(ctx, m.client, http.MethodPost, url, submitBody, &submit, headers); err != nil {
		return nil, fmt.Errorf("imagegen: submit task: %w", err)
	}
	if submit.Output.TaskID == "" {
		return nil, fmt.Errorf("imagegen: submit response missing task_id")
	}

	task, err := m.waitTask(ctx, submit.Output.TaskID)
	if err != nil {
		return nil, err
	}
	images := make([]Image, 0, len(task.Output.Results))
	for _, result := range task.Output.Results {
		if result.URL == "" && result.B64Image == "" {
			continue
		}
		images = append(images, Image{URL: result.URL, Base64: result.B64Image, MediaType: "image/png"})
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("imagegen: task %s succeeded without images", submit.Output.TaskID)
	}
	var usage *Usage
	if task.Usage.ImageCount > 0 {
		usage = &Usage{ImageCount: task.Usage.ImageCount}
	}
	return &Response{Images: images, TaskID: submit.Output.TaskID, Usage: usage}, nil
}

func (m *DashScopeImageModel) waitTask(ctx context.Context, taskID string) (*dashScopeImageTask, error) {
	waitCtx, cancel := context.WithTimeout(ctx, m.waitTimeout)
	defer cancel()
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	url := m.baseURL + "/api/v1/tasks/" + taskID
	for {
		var task dashScopeImageTask
		if err := m.getJSON(waitCtx, url, &task); err != nil {
			return nil, err
		}
		switch task.Output.TaskStatus {
		case "SUCCEEDED":
			return &task, nil
		case "FAILED", "UNKNOWN":
			return nil, fmt.Errorf("imagegen: task %s failed: %s: %s", taskID, task.Output.Code, task.Output.Message)
		case "PENDING", "RUNNING":
		default:
			return nil, fmt.Errorf("imagegen: unexpected task status %q", task.Output.TaskStatus)
		}
		select {
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (m *DashScopeImageModel) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("imagegen: new task request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("imagegen: task query: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("imagegen: read task response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("imagegen: task query status %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("imagegen: decode task response: %w", err)
	}
	return nil
}

type dashScopeImageTask struct {
	Output struct {
		TaskID     string `json:"task_id"`
		TaskStatus string `json:"task_status"`
		Code       string `json:"code"`
		Message    string `json:"message"`
		Results    []struct {
			URL      string `json:"url"`
			B64Image string `json:"b64_image"`
		} `json:"results"`
	} `json:"output"`
	Usage struct {
		ImageCount int `json:"image_count"`
	} `json:"usage"`
}
