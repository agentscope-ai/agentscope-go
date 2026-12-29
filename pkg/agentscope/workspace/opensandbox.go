package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// OpenSandboxConfig configures an OpenSandbox workspace.
type OpenSandboxConfig struct {
	BaseURL        string // Lifecycle API URL, including /v1 (added for a bare host URL).
	APIKey         string
	SecretAPIKey   model.SecretStr   // Preferred over APIKey.
	SandboxID      string            // Connect to an existing sandbox instead of creating one; its lease is unmanaged.
	Template       string            // Native OpenSandbox templateId; mutually exclusive with Image.
	Image          string            // Container image URI; required when creating without Template.
	Entrypoint     []string          // Image entrypoint; defaults to tail -f /dev/null.
	ResourceLimits map[string]string // Defaults to cpu=500m, memory=512Mi.
	WorkDir        string            // Absolute sandbox directory; defaults to /home/user. Must exist.
	CommandTimeout time.Duration     // Default: 60s; sent to execd in milliseconds.
	Lease          time.Duration     // Zero defaults to 30m for created sandboxes; -1 disables lifetime management; unmanaged when attached.
	RenewInterval  time.Duration     // Zero defaults to Lease/2.
}

// OpenSandboxWorkspace uses the lifecycle API and its discovered execd endpoint.
// It renews its managed lease before workspace operations. Close destroys the
// sandbox, including when SandboxID was supplied; attached workspaces are unmanaged.
type OpenSandboxWorkspace struct {
	baseURL        string
	apiKey         string
	sandboxID      string
	workDir        string
	commandTimeout time.Duration
	lease          *workspaceLease
	client         *http.Client
}

var _ Workspace = (*OpenSandboxWorkspace)(nil)

// NewOpenSandboxWorkspace creates or connects to an OpenSandbox instance.
// A created sandbox uses an Image or a native Template; the old custom gateway
// payload {"template": ...} is no longer supported.
func NewOpenSandboxWorkspace(cfg OpenSandboxConfig) (*OpenSandboxWorkspace, error) { //nolint:gocritic // configuration is passed by value for compatibility
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base == nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.RawQuery != "" || base.Fragment != "" || base.User != nil {
		return nil, fmt.Errorf("opensandbox: valid HTTP(S) base URL is required")
	}
	if base.Path == "" || base.Path == "/" {
		base.Path = "/v1"
	}
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("opensandbox: API key is required")
	}
	timeout := cfg.CommandTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	if timeout < time.Millisecond {
		return nil, fmt.Errorf("opensandbox: command timeout must be at least one millisecond")
	}
	workDir := cfg.WorkDir
	if workDir == "" {
		workDir = "/home/user"
	}
	if !path.IsAbs(workDir) {
		return nil, fmt.Errorf("opensandbox: work directory must be absolute")
	}
	if cfg.SandboxID != "" {
		if cfg.Lease > 0 {
			return nil, fmt.Errorf("opensandbox: positive Lease is not supported for an attached SandboxID")
		}
		if cfg.Lease == 0 {
			cfg.Lease = -1
		}
	}
	lease, interval, err := leaseConfig("opensandbox", cfg.Lease, cfg.RenewInterval)
	if err != nil {
		return nil, err
	}
	w := &OpenSandboxWorkspace{
		baseURL:        strings.TrimRight(base.String(), "/"),
		apiKey:         apiKey,
		sandboxID:      cfg.SandboxID,
		workDir:        path.Clean(workDir),
		commandTimeout: timeout,
		client: &http.Client{
			Timeout: 5 * time.Minute,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if cfg.SandboxID != "" {
		return w, nil
	}
	if (cfg.Image == "") == (cfg.Template == "") {
		return nil, fmt.Errorf("opensandbox: provide exactly one of Image or Template when creating a sandbox")
	}
	limits := cfg.ResourceLimits
	if len(limits) == 0 {
		limits = map[string]string{"cpu": "500m", "memory": "512Mi"}
	}
	body := map[string]any{"resourceLimits": limits}
	if lease > 0 {
		w.lease = newWorkspaceLease(lease, interval)
		body["timeout"] = int64(lease / time.Second)
	}
	if cfg.Template != "" {
		body["templateId"] = cfg.Template
	} else {
		body["image"] = map[string]string{"uri": cfg.Image}
		entrypoint := cfg.Entrypoint
		if len(entrypoint) == 0 {
			entrypoint = []string{"tail", "-f", "/dev/null"}
		}
		body["entrypoint"] = entrypoint
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := w.lifecycle(context.Background(), http.MethodPost, "/sandboxes", body, &created); err != nil {
		return nil, fmt.Errorf("opensandbox: create sandbox: %w", err)
	}
	if created.ID == "" {
		return nil, fmt.Errorf("opensandbox: no sandbox ID in create response")
	}
	w.sandboxID = created.ID
	return w, nil
}

// BasePath returns the configured working directory inside the sandbox.
func (w *OpenSandboxWorkspace) BasePath() string {
	if w.workDir == "" {
		return "/home/user"
	}
	return w.workDir
}
func (w *OpenSandboxWorkspace) filePath(p string) string {
	if path.IsAbs(p) {
		return p
	}
	// Preserve dot segments: cleaning link/../file would change symlink traversal.
	return strings.TrimRight(w.BasePath(), "/") + "/" + p
}

// Execute runs a foreground command and drains the execd SSE response.
func (w *OpenSandboxWorkspace) Execute(caller context.Context, command string) (*ExecResult, error) {
	ctx, cancel := context.WithTimeout(caller, w.commandTimeout)
	defer cancel()
	endpoint, access, err := w.execEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	headers := maps.Clone(access)
	headers["Content-Type"] = "application/json"
	headers["Accept"] = "text/event-stream"
	// execd labels bare JSON frames as text/event-stream. Other providers send SSE data fields.
	events, err := httpx.DoSSERequest(ctx, w.client, http.MethodPost, endpoint+"/command", map[string]any{
		"command": command, "cwd": w.BasePath(), "background": false, "timeout": w.commandTimeout.Milliseconds(),
	}, headers, httpx.AcceptBareJSON)
	if err != nil {
		return nil, fmt.Errorf("opensandbox: execute: %w", err)
	}
	result := &ExecResult{}
	var commandID string
	var stdout, stderr strings.Builder
	complete := false
	failed := false
	for event := range events {
		if event.Err != nil {
			return nil, fmt.Errorf("opensandbox: command stream: %w", event.Err)
		}
		var node struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ExitCode *int   `json:"exit_code"`
			Error    *struct {
				Name     string `json:"ename"`
				Value    string `json:"evalue"`
				ExitCode *int   `json:"exit_code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(event.Data), &node); err != nil {
			return nil, fmt.Errorf("opensandbox: decode command event: %w", err)
		}
		switch node.Type {
		case "stdout":
			stdout.WriteString(node.Text)
		case "stderr":
			stderr.WriteString(node.Text)
		case "execution_complete":
			complete = true
			if !failed && node.ExitCode != nil {
				result.ExitCode = *node.ExitCode
			}
		case "error":
			if node.Error == nil {
				return nil, fmt.Errorf("opensandbox: command error without details")
			}
			if node.Error.Name != "CommandExecError" && node.Error.Name != "CommandTimeout" {
				return nil, fmt.Errorf("opensandbox: command failed: %s: %s", node.Error.Name, node.Error.Value)
			}
			code := node.Error.ExitCode
			// Older execd releases encode process exit status only in evalue.
			if code == nil {
				value, e := strconv.Atoi(node.Error.Value)
				if e != nil {
					return nil, fmt.Errorf("opensandbox: command failed: %s", node.Error.Value)
				}
				code = &value
			}
			if *code == 0 {
				return nil, fmt.Errorf("opensandbox: command failure reported a zero exit status")
			}
			result.ExitCode = *code
			failed = true
			complete = true
		case "init":
			if commandID == "" {
				commandID = node.Text
			}
		case "status", "ping", "execution_count", "result":
		default:
			return nil, fmt.Errorf("opensandbox: unknown command event type %q", node.Type)
		}
		if stdout.Len()+stderr.Len() > 32*1024*1024 {
			return nil, fmt.Errorf("opensandbox: command output exceeds 32 MiB")
		}
	}
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	if err := ctx.Err(); err != nil {
		// Closing the stream leaves execd running. Its own command timeout
		// still applies when only the workspace deadline has elapsed.
		if caller.Err() != nil && commandID != "" && !complete {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(caller), 2*time.Second)
			defer stop()
			_, _ = w.request(cleanup, http.MethodDelete, endpoint+"/command?id="+url.QueryEscape(commandID), nil, "", access)
		}
		return nil, err
	}
	if !complete {
		return nil, fmt.Errorf("opensandbox: command stream ended without a terminal event")
	}
	return result, nil
}

// WriteFile uploads binary content using execd's metadata/file multipart format.
func (w *OpenSandboxWorkspace) WriteFile(ctx context.Context, p string, data []byte) error {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	metadata, _ := json.Marshal(map[string]any{"path": w.filePath(p), "mode": 644})
	// execd reads metadata from MultipartForm.File alongside the content file.
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", `form-data; name="metadata"; filename="metadata"`)
	header.Set("Content-Type", "application/json")
	part, err := form.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err = part.Write(metadata); err != nil {
		return err
	}
	file, err := form.CreateFormFile("file", path.Base(p))
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	_, err = w.execRequest(ctx, http.MethodPost, "/files/upload", &buf, form.FormDataContentType())
	return err
}

// ReadFile downloads bytes without interpreting them as JSON or base64.
func (w *OpenSandboxWorkspace) ReadFile(ctx context.Context, p string) ([]byte, error) {
	return w.execRequest(ctx, http.MethodGet, "/files/download?"+url.Values{"path": {w.filePath(p)}}.Encode(), nil, "")
}

// ListFiles lists the immediate children of a sandbox directory.
func (w *OpenSandboxWorkspace) ListFiles(ctx context.Context, dir string) ([]FileInfo, error) {
	data, err := w.execRequest(ctx, http.MethodGet, "/directories/list?"+url.Values{"path": {w.filePath(dir)}, "depth": {"1"}}.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	var entries []struct {
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("opensandbox: decode directory entries: %w", err)
	}
	if entries == nil {
		return nil, fmt.Errorf("opensandbox: directory response must be an array")
	}
	files := make([]FileInfo, 0, len(entries))
	for _, e := range entries {
		if e.Path == "" || e.Type == "" {
			return nil, fmt.Errorf("opensandbox: directory entry missing path or type")
		}
		files = append(files, FileInfo{Name: path.Base(e.Path), Path: e.Path, IsDir: e.Type == "directory", Size: e.Size})
	}
	return files, nil
}

// RemoveFile deletes a file (not a directory).
func (w *OpenSandboxWorkspace) RemoveFile(ctx context.Context, p string) error {
	_, err := w.execRequest(ctx, http.MethodDelete, "/files?"+url.Values{"path": {w.filePath(p)}}.Encode(), nil, "")
	return err
}

// Close destroys the sandbox, including a sandbox attached by SandboxID.
func (w *OpenSandboxWorkspace) Close() error {
	return w.lifecycle(context.Background(), http.MethodDelete, "/sandboxes/"+url.PathEscape(w.sandboxID), nil, nil)
}

func (w *OpenSandboxWorkspace) prepareLease(ctx context.Context) error {
	return w.lease.prepare(ctx, func(ctx context.Context) error {
		expiresAt := w.lease.now().Add(w.lease.duration).UTC().Format(time.RFC3339)
		return w.lifecycle(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(w.sandboxID)+"/renew-expiration", map[string]any{"expiresAt": expiresAt}, nil)
	})
}

func (w *OpenSandboxWorkspace) lifecycle(ctx context.Context, method, route string, body any, result any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	data, err := w.request(ctx, method, w.baseURL+route, reader, "application/json", map[string]string{"OPEN-SANDBOX-API-KEY": w.apiKey})
	if err != nil {
		return err
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			return fmt.Errorf("opensandbox: decode lifecycle response: %w", err)
		}
	}
	return nil
}

func (w *OpenSandboxWorkspace) execEndpoint(ctx context.Context) (string, map[string]string, error) {
	if err := w.prepareLease(ctx); err != nil {
		return "", nil, err
	}
	var ep struct {
		Endpoint string            `json:"endpoint"`
		Headers  map[string]string `json:"headers"`
	}
	if err := w.lifecycle(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(w.sandboxID)+"/endpoints/44772", nil, &ep); err != nil {
		return "", nil, fmt.Errorf("opensandbox: discover execd: %w", err)
	}
	if ep.Endpoint == "" {
		return "", nil, fmt.Errorf("opensandbox: missing execd endpoint")
	}
	if !strings.Contains(ep.Endpoint, "://") {
		base, _ := url.Parse(w.baseURL)
		ep.Endpoint = base.Scheme + "://" + ep.Endpoint
	}
	parsed, err := url.Parse(ep.Endpoint)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", nil, fmt.Errorf("opensandbox: invalid execd endpoint")
	}
	if ep.Headers == nil {
		ep.Headers = make(map[string]string)
	}
	return strings.TrimRight(ep.Endpoint, "/"), ep.Headers, nil
}

func (w *OpenSandboxWorkspace) execRequest(ctx context.Context, method, route string, body io.Reader, contentType string) ([]byte, error) {
	endpoint, headers, err := w.execEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	return w.request(ctx, method, endpoint+route, body, contentType, headers)
}

func (w *OpenSandboxWorkspace) request(ctx context.Context, method, target string, body io.Reader, contentType string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("opensandbox: create request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opensandbox: request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024+1))
	if err != nil {
		return nil, fmt.Errorf("opensandbox: read response: %w", err)
	}
	if len(data) > 32*1024*1024 {
		return nil, fmt.Errorf("opensandbox: response exceeds 32 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpx.StatusError{StatusCode: resp.StatusCode, Body: data}
	}
	return data, nil
}
