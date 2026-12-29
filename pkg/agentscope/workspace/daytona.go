package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	pathpkg "path"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

const daytonaMaxResponseBytes = 32 << 20

// DaytonaConfig configures a DaytonaWorkspace.
type DaytonaConfig struct {
	BaseURL        string // Lifecycle API URL, for example https://app.daytona.io/api.
	APIKey         string
	SecretAPIKey   model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	WorkspaceID    string          // Sandbox ID or name; resolved to the sandbox ID on construction.
	CommandTimeout time.Duration   // Default: 30s; sent as the process timeout and used as the HTTP timeout.
	Lease          time.Duration   // Zero or -1 leaves provider lifetime unmanaged; positive manages auto-stop and TTL.
	RenewInterval  time.Duration   // Zero defaults to Lease/2.
}

// DaytonaWorkspace implements Workspace using the Daytona lifecycle and
// toolbox APIs. The adapter attaches to an existing sandbox; it does not create
// or delete one. When Lease is positive it raises a shorter finite auto-stop
// interval and renews an existing TTL before workspace operations.
type DaytonaWorkspace struct {
	baseURL        string
	apiKey         string
	sandboxID      string
	toolboxURL     string
	commandTimeout time.Duration
	lease          *workspaceLease
	ttlDeadline    time.Time
	httpClient     *http.Client
}

// Compile-time interface check.
var _ Workspace = (*DaytonaWorkspace)(nil)

// NewDaytonaWorkspace creates a Daytona workspace client and verifies that the
// sandbox exists by calling GET /sandbox/{idOrName}. The sandbox ID and its
// toolbox proxy URL come from the lifecycle response.
func NewDaytonaWorkspace(cfg DaytonaConfig) (*DaytonaWorkspace, error) { //nolint:gocritic // configuration is passed by value for compatibility
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("daytona: base URL is required")
	}
	if err := validateDaytonaURL(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("daytona: base URL %w", err)
	}
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("daytona: API key is required")
	}
	if cfg.WorkspaceID == "" {
		return nil, fmt.Errorf("daytona: workspace ID is required")
	}

	timeout := cfg.CommandTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if timeout < time.Millisecond {
		return nil, fmt.Errorf("daytona: command timeout must be at least one millisecond")
	}
	if cfg.Lease == 0 {
		cfg.Lease = -1
	}
	lease, interval, err := leaseConfigWithUnit("daytona", cfg.Lease, cfg.RenewInterval, time.Minute, "minute")
	if err != nil {
		return nil, err
	}

	w := &DaytonaWorkspace{
		baseURL:        strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:         apiKey,
		commandTimeout: timeout,
		httpClient: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var sandbox struct {
		ID                string  `json:"id"`
		ToolboxProxyURL   string  `json:"toolboxProxyUrl"`
		AutoStopInterval  float64 `json:"autoStopInterval"`
		AutoPauseInterval float64 `json:"autoPauseInterval"`
		AutoDestroyAt     *string `json:"autoDestroyAt"`
	}
	if err := w.apiJSON(ctx, http.MethodGet, "/sandbox/"+url.PathEscape(cfg.WorkspaceID), nil, &sandbox); err != nil {
		var status *httpx.StatusError
		if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("daytona: sandbox %q not found: %w", cfg.WorkspaceID, err)
		}
		return nil, fmt.Errorf("daytona: verify sandbox %q: %w", cfg.WorkspaceID, err)
	}
	if sandbox.ID == "" {
		return nil, fmt.Errorf("daytona: sandbox response has no sandbox ID")
	}

	toolboxProxyURL := sandbox.ToolboxProxyURL
	if toolboxProxyURL == "" {
		var proxy struct {
			URL string `json:"url"`
		}
		if err := w.apiJSON(ctx, http.MethodGet, "/sandbox/"+url.PathEscape(sandbox.ID)+"/toolbox-proxy-url", nil, &proxy); err != nil {
			return nil, fmt.Errorf("daytona: get toolbox proxy URL: %w", err)
		}
		toolboxProxyURL = proxy.URL
	}
	if toolboxProxyURL == "" {
		return nil, fmt.Errorf("daytona: sandbox response has no toolbox proxy URL")
	}
	if err := validateDaytonaURL(toolboxProxyURL); err != nil {
		return nil, fmt.Errorf("daytona: invalid toolbox proxy URL: %w", err)
	}
	w.sandboxID = sandbox.ID
	w.toolboxURL = strings.TrimRight(toolboxProxyURL, "/") + "/" + url.PathEscape(sandbox.ID)

	if lease > 0 {
		if sandbox.AutoDestroyAt != nil && *sandbox.AutoDestroyAt != "" {
			ttlDeadline, err := time.Parse(time.RFC3339, *sandbox.AutoDestroyAt)
			if err != nil {
				return nil, fmt.Errorf("daytona: invalid autoDestroyAt %q: %w", *sandbox.AutoDestroyAt, err)
			}
			w.ttlDeadline = ttlDeadline
		}
		leaseMinutes := int64(lease / time.Minute)
		if sandbox.AutoPauseInterval == 0 && sandbox.AutoStopInterval > 0 && sandbox.AutoStopInterval < float64(leaseMinutes) {
			if err := w.setAutoStopInterval(ctx, leaseMinutes); err != nil {
				return nil, fmt.Errorf("daytona: raise auto-stop interval: %w", err)
			}
		}
		w.lease = newWorkspaceLease(lease, interval)
	}

	return w, nil
}

func validateDaytonaURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("must be an HTTP(S) URL without credentials, query or fragment")
	}
	return nil
}

func (w *DaytonaWorkspace) setAutoStopInterval(ctx context.Context, minutes int64) error {
	return w.apiJSON(ctx, http.MethodPost,
		"/sandbox/"+url.PathEscape(w.sandboxID)+"/autostop/"+strconv.FormatInt(minutes, 10), nil, nil)
}

func (w *DaytonaWorkspace) setTTL(ctx context.Context, minutes int64) error {
	return w.apiJSON(ctx, http.MethodPost,
		"/sandbox/"+url.PathEscape(w.sandboxID)+"/ttl/"+strconv.FormatInt(minutes, 10), nil, nil)
}

func (w *DaytonaWorkspace) prepareLease(ctx context.Context) error {
	return w.lease.prepare(ctx, w.renewLease)
}

func (w *DaytonaWorkspace) renewLease(ctx context.Context) error {
	if w.lease == nil || w.ttlDeadline.IsZero() {
		return nil
	}
	now := w.lease.now()
	deadline := now.Add(w.lease.duration)
	if !deadline.After(w.ttlDeadline) {
		return nil
	}
	if err := w.setTTL(ctx, int64(w.lease.duration/time.Minute)); err != nil {
		return err
	}
	w.ttlDeadline = deadline
	return nil
}

// BasePath returns the default working directory in a Daytona sandbox.
func (w *DaytonaWorkspace) BasePath() string { return "/home/daytona" }

// Execute runs a command in the Daytona sandbox via the toolbox API. The
// toolbox exposes a single Result string, so ExecResult.Stdout holds it and
// ExecResult.Stderr is empty.
func (w *DaytonaWorkspace) Execute(ctx context.Context, command string) (*ExecResult, error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	timeoutSeconds := int64((w.commandTimeout + time.Second - 1) / time.Second)
	payload, err := json.Marshal(daytonaExecRequest{Command: command, Timeout: timeoutSeconds})
	if err != nil {
		return nil, fmt.Errorf("daytona: marshal exec request: %w", err)
	}

	data, err := w.toolboxRequest(ctx, http.MethodPost, "/process/execute", nil, bytes.NewReader(payload), "application/json")
	if err != nil {
		return nil, fmt.Errorf("daytona: execute: %w", err)
	}
	var execResp daytonaExecResponse
	if err := json.Unmarshal(data, &execResp); err != nil {
		return nil, fmt.Errorf("daytona: decode execute response: %w", err)
	}
	if execResp.Result == nil {
		return nil, fmt.Errorf("daytona: execute response missing result")
	}
	return &ExecResult{
		Stdout:   *execResp.Result,
		ExitCode: execResp.ExitCode,
	}, nil
}

// WriteFile uploads file content to the Daytona sandbox.
func (w *DaytonaWorkspace) WriteFile(ctx context.Context, path string, data []byte) error {
	if err := w.prepareLease(ctx); err != nil {
		return err
	}
	fullPath := w.resolvePath(path)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", pathpkg.Base(fullPath))
	if err != nil {
		return fmt.Errorf("daytona: create upload: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("daytona: write upload: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("daytona: finish upload: %w", err)
	}

	_, err = w.toolboxRequest(ctx, http.MethodPost, "/files/upload-v2",
		url.Values{"path": {fullPath}}, &body, writer.FormDataContentType())
	if err != nil {
		return fmt.Errorf("daytona: write file: %w", err)
	}
	return nil
}

// ReadFile downloads file content from the Daytona sandbox.
func (w *DaytonaWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	fullPath := w.resolvePath(path)
	data, err := w.toolboxRequest(ctx, http.MethodGet, "/files/download",
		url.Values{"path": {fullPath}}, nil, "")
	if err != nil {
		return nil, fmt.Errorf("daytona: read file: %w", err)
	}
	return data, nil
}

// ListFiles lists one level of a directory in the Daytona sandbox.
func (w *DaytonaWorkspace) ListFiles(ctx context.Context, dir string) ([]FileInfo, error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	fullDir := w.resolvePath(dir)
	data, err := w.toolboxRequest(ctx, http.MethodGet, "/files",
		url.Values{"path": {fullDir}}, nil, "")
	if err != nil {
		return nil, fmt.Errorf("daytona: list files: %w", err)
	}

	var entries []daytonaFileInfo
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("daytona: decode file list: %w", err)
	}
	files := make([]FileInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.Name == "" {
			return nil, fmt.Errorf("daytona: directory entry missing name")
		}
		entryPath := entry.Path
		if entryPath == "" {
			entryPath = pathpkg.Join(fullDir, entry.Name)
		}
		files = append(files, FileInfo{
			Name:  entry.Name,
			Path:  entryPath,
			IsDir: entry.IsDir,
			Size:  entry.Size,
		})
	}
	return files, nil
}

// RemoveFile deletes a file from the Daytona sandbox.
func (w *DaytonaWorkspace) RemoveFile(ctx context.Context, path string) error {
	if err := w.prepareLease(ctx); err != nil {
		return err
	}
	fullPath := w.resolvePath(path)
	_, err := w.toolboxRequest(ctx, http.MethodDelete, "/files",
		url.Values{"path": {fullPath}}, nil, "")
	if err != nil {
		return fmt.Errorf("daytona: remove file: %w", err)
	}
	return nil
}

// setAuth adds Bearer token authorization to a request.
func (w *DaytonaWorkspace) setAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+w.apiKey)
}

// apiJSON sends a JSON request to the lifecycle API and decodes the response.
func (w *DaytonaWorkspace) apiJSON(ctx context.Context, method, route string, body, result any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("daytona: marshal request: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	data, err := w.request(ctx, method, w.baseURL+route, reader, "application/json")
	if err != nil {
		return err
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			return fmt.Errorf("daytona: decode response: %w", err)
		}
	}
	return nil
}

// toolboxRequest sends a request to the sandbox's toolbox proxy.
func (w *DaytonaWorkspace) toolboxRequest(ctx context.Context, method, endpoint string, query url.Values, body io.Reader, contentType string) ([]byte, error) {
	target := w.toolboxURL + endpoint
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return w.request(ctx, method, target, body, contentType)
}

func (w *DaytonaWorkspace) request(ctx context.Context, method, target string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("daytona: create request: %w", err)
	}
	w.setAuth(req)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("daytona: request: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, daytonaMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("daytona: read response: %w", err)
	}
	if len(data) > daytonaMaxResponseBytes {
		return nil, fmt.Errorf("daytona: response exceeds 32 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpx.StatusError{StatusCode: resp.StatusCode, Body: data}
	}
	return data, nil
}

// resolvePath returns the full path for a given workspace-relative path.
// ExecPath implements ExecPathResolver: this backend's Execute runs the
// command with the caller's path resolved the same way ReadFile resolves it,
// which for this workspace means the absolute in-sandbox path. A relative path
// would be resolved by the shell against the image/sandbox working directory
// instead, i.e. against a different file.
func (w *DaytonaWorkspace) ExecPath(callerPath string) string { return w.resolvePath(callerPath) }

func (w *DaytonaWorkspace) resolvePath(path string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	return "/home/daytona/" + path
}

// Internal types for Daytona API communication.

type daytonaExecRequest struct {
	Command string `json:"command"`
	Timeout int64  `json:"timeout,omitempty"`
}

type daytonaExecResponse struct {
	Result   *string `json:"result"`
	ExitCode int     `json:"exitCode"`
}

type daytonaFileInfo struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
}
