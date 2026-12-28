package videogen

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

// DashScope video generation endpoint contract (documented, not live-verified):
//
// Submit:
//
//	POST {BaseURL}/api/v1/services/aigc/video-generation/video-synthesis
//	Authorization: Bearer <API key>
//	X-DashScope-Async: enable
//	{"model": "...", "input": {"prompt": "...", "img_url": "..."},
//	 "parameters": {"size": "1920*1080", "duration": 5}}
//	→ {"output": {"task_id": "...", "task_status": "PENDING"}}
//
// Poll:
//
//	GET {BaseURL}/api/v1/tasks/{task_id}
//	→ {"output": {"task_status": "PENDING|RUNNING|SUCCEEDED|FAILED|UNKNOWN",
//	              "video_url": "...", "code": "...", "message": "..."},
//	   "usage": {"video_count": 1, "video_duration": 5}}
//
// Live-provider testing has NOT been performed; tests use httptest only.

const (
	defaultVideoBaseURL      = "https://dashscope.aliyuncs.com"
	defaultVideoSize         = "1920*1080"
	defaultVideoDuration     = 5
	defaultVideoPollInterval = 5 * time.Second
	defaultVideoWaitTimeout  = 15 * time.Minute
)

// DashScopeConfig configures the DashScope video generation model.
type DashScopeConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com
	Model        string          // e.g. "wan2.2-t2v-plus"
	HTTPClient   *http.Client

	PollInterval time.Duration // task poll interval, default 5s
	WaitTimeout  time.Duration // overall wait budget, default 15m
}

// DashScopeVideoModel implements Model using DashScope's asynchronous video
// synthesis API. It is safe for concurrent use.
type DashScopeVideoModel struct {
	apiKey       string
	baseURL      string
	model        string
	client       *http.Client
	pollInterval time.Duration
	waitTimeout  time.Duration
}

// NewDashScopeVideoModel creates a DashScope video generation model.
func NewDashScopeVideoModel(cfg *DashScopeConfig) (*DashScopeVideoModel, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("videogen: DashScope API key is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("videogen: model is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultVideoBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultVideoPollInterval
	}
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = defaultVideoWaitTimeout
	}
	return &DashScopeVideoModel{
		apiKey:       apiKey,
		baseURL:      baseURL,
		model:        cfg.Model,
		client:       client,
		pollInterval: cfg.PollInterval,
		waitTimeout:  cfg.WaitTimeout,
	}, nil
}

func (m *DashScopeVideoModel) ModelName() string { return m.model }

// Generate submits a synthesis task and waits for it to succeed.
func (m *DashScopeVideoModel) Generate(ctx context.Context, req Request) (*Response, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, fmt.Errorf("videogen: prompt is required")
	}
	if req.Size == "" {
		req.Size = defaultVideoSize
	}
	if req.Duration == 0 {
		req.Duration = defaultVideoDuration
	}
	if req.Duration < 0 {
		return nil, fmt.Errorf("videogen: duration must not be negative")
	}

	input := map[string]any{"prompt": req.Prompt}
	if req.ImageURL != "" {
		input["img_url"] = req.ImageURL
	}
	submitBody := map[string]any{
		"model":      m.model,
		"input":      input,
		"parameters": map[string]any{"size": req.Size, "duration": req.Duration},
	}
	headers := map[string]string{
		"Content-Type":      "application/json",
		"Authorization":     "Bearer " + m.apiKey,
		"X-DashScope-Async": "enable",
	}
	url := m.baseURL + "/api/v1/services/aigc/video-generation/video-synthesis"
	var submit struct {
		Output struct {
			TaskID string `json:"task_id"`
		} `json:"output"`
	}
	if err := httpx.DoJSONRequest(ctx, m.client, http.MethodPost, url, submitBody, &submit, headers); err != nil {
		return nil, fmt.Errorf("videogen: submit task: %w", err)
	}
	if submit.Output.TaskID == "" {
		return nil, fmt.Errorf("videogen: submit response missing task_id")
	}

	task, err := m.waitTask(ctx, submit.Output.TaskID)
	if err != nil {
		return nil, err
	}
	if task.Output.VideoURL == "" {
		return nil, fmt.Errorf("videogen: task %s succeeded without video_url", submit.Output.TaskID)
	}
	var usage *Usage
	if task.Usage.VideoCount > 0 || task.Usage.VideoDuration > 0 {
		usage = &Usage{VideoCount: task.Usage.VideoCount, VideoDuration: task.Usage.VideoDuration}
	}
	return &Response{
		VideoURL:  task.Output.VideoURL,
		TaskID:    submit.Output.TaskID,
		MediaType: "video/mp4",
		Usage:     usage,
	}, nil
}

func (m *DashScopeVideoModel) waitTask(ctx context.Context, taskID string) (*dashScopeVideoTask, error) {
	waitCtx, cancel := context.WithTimeout(ctx, m.waitTimeout)
	defer cancel()
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	url := m.baseURL + "/api/v1/tasks/" + taskID
	for {
		var task dashScopeVideoTask
		if err := m.getJSON(waitCtx, url, &task); err != nil {
			return nil, err
		}
		switch task.Output.TaskStatus {
		case "SUCCEEDED":
			return &task, nil
		case "FAILED", "UNKNOWN":
			return nil, fmt.Errorf("videogen: task %s failed: %s: %s", taskID, task.Output.Code, task.Output.Message)
		case "PENDING", "RUNNING":
		default:
			return nil, fmt.Errorf("videogen: unexpected task status %q", task.Output.TaskStatus)
		}
		select {
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (m *DashScopeVideoModel) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("videogen: new task request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("videogen: task query: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("videogen: read task response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("videogen: task query status %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("videogen: decode task response: %w", err)
	}
	return nil
}

type dashScopeVideoTask struct {
	Output struct {
		TaskID     string `json:"task_id"`
		TaskStatus string `json:"task_status"`
		Code       string `json:"code"`
		Message    string `json:"message"`
		VideoURL   string `json:"video_url"`
	} `json:"output"`
	Usage struct {
		VideoCount    int `json:"video_count"`
		VideoDuration int `json:"video_duration"`
	} `json:"usage"`
}
