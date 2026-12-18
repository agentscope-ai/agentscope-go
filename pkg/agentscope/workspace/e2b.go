package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

const (
	e2bBaseURL       = "https://api.e2b.app"
	e2bResponseLimit = 32 * 1024 * 1024
)

// E2BConfig configures an E2B cloud sandbox workspace.
type E2BConfig struct {
	Lease         time.Duration // Zero defaults to 30m; -1 disables lifetime management.
	RenewInterval time.Duration // Zero defaults to Lease/2.
	APIKey        string
	SecretAPIKey  model.SecretStr // Preferred over APIKey.
	Template      string          // Sandbox template ID; defaults to base.
	Timeout       time.Duration   // Whole HTTP request timeout, not sandbox lifetime; defaults to 5m.
	APIBaseURL    string          // Optional lifecycle URL override; defaults to https://api.e2b.app.
	EnvdBaseURL   string          // Optional envd URL override for a compatible gateway.
}

// E2BWorkspace uses the lifecycle API and sandbox-scoped envd transport.
// It supports templates with envd >= 0.3.0 and renews its managed lease before workspace operations.
type E2BWorkspace struct {
	apiKey      string
	sandboxID   string
	accessToken string
	apiURL      string
	envdURL     string
	lease       *workspaceLease
	client      *http.Client
}

var _ Workspace = (*E2BWorkspace)(nil)

// NewE2BWorkspace creates a sandbox and obtains its envd access token.
func NewE2BWorkspace(ctx context.Context, cfg E2BConfig) (*E2BWorkspace, error) { //nolint:gocritic // preserve value configuration API
	lease, interval, err := leaseConfig("e2b", cfg.Lease, cfg.RenewInterval)
	if err != nil {
		return nil, err
	}
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("e2b: api key is required")
	}
	apiURL := cfg.APIBaseURL
	if apiURL == "" {
		apiURL = e2bBaseURL
	}
	if err := validateE2BURL(apiURL); err != nil {
		return nil, err
	}
	if cfg.EnvdBaseURL != "" {
		if err := validateE2BURL(cfg.EnvdBaseURL); err != nil {
			return nil, err
		}
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	if timeout < 0 {
		return nil, fmt.Errorf("e2b: HTTP timeout must be positive")
	}
	template := cfg.Template
	if template == "" {
		template = "base"
	}
	w := &E2BWorkspace{
		apiKey: apiKey, apiURL: strings.TrimRight(apiURL, "/"),
		client: &http.Client{Timeout: timeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }},
	}
	var created struct {
		ID      string `json:"sandboxID"`
		Token   string `json:"envdAccessToken"`
		Version string `json:"envdVersion"`
		Domain  string `json:"domain"`
	}
	body := map[string]any{"templateID": template}
	started := time.Now()
	if lease > 0 {
		body["timeout"] = int64(lease / time.Second)
	}
	if err := w.api(ctx, http.MethodPost, "/v2/sandboxes", body, &created); err != nil {
		return nil, fmt.Errorf("e2b: create sandbox: %w", err)
	}
	if created.ID == "" {
		return nil, fmt.Errorf("e2b: no sandbox ID in create response")
	}
	w.sandboxID = created.ID
	var setupErr error
	switch {
	case created.Token == "":
		setupErr = fmt.Errorf("e2b: create response missing envd access token")
	case !e2bSupportedVersion(created.Version):
		setupErr = fmt.Errorf("e2b: template requires envd >= 0.3.0; rebuild the template")
	}
	w.accessToken = created.Token
	if cfg.EnvdBaseURL != "" {
		w.envdURL = strings.TrimRight(cfg.EnvdBaseURL, "/")
	} else {
		domain := created.Domain
		if domain == "" {
			domain = "e2b.app"
		}
		if !e2bHostPart(domain) || !e2bHostPart(created.ID) {
			setupErr = fmt.Errorf("e2b: invalid sandbox routing metadata")
		} else if domain == "e2b.app" {
			w.envdURL = "https://sandbox.e2b.app"
		} else {
			w.envdURL = "https://49983-" + created.ID + "." + domain
		}
	}
	if setupErr != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := w.Close(cleanup); err != nil {
			return nil, errors.Join(setupErr, fmt.Errorf("e2b: cleanup created sandbox: %w", err))
		}
		return nil, setupErr
	}
	if lease > 0 {
		w.lease = newWorkspaceLease(lease, interval)
		w.lease.next = started.Add(interval)
		w.lease.deadline = started.Add(lease)
	}
	return w, nil
}

func validateE2BURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("e2b: endpoint must be an HTTP(S) URL without credentials, query or fragment")
	}
	return nil
}

func e2bSupportedVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	numbers := [3]int{}
	for i, part := range parts {
		if part == "" {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		numbers[i] = n
	}
	return numbers[0] > 0 || numbers[1] >= 3
}

func e2bHostPart(value string) bool {
	if value == "" || strings.HasPrefix(value, ".") || strings.HasSuffix(value, ".") {
		return false
	}
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// BasePath returns the default user's home directory.
func (w *E2BWorkspace) BasePath() string { return "/home/user" }

// WriteFile uploads binary content through a signed envd file URL.
func (w *E2BWorkspace) WriteFile(ctx context.Context, p string, data []byte) error {
	if err := w.prepareLease(ctx); err != nil {
		return err
	}
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	file, err := form.CreateFormFile("file", p)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	response, err := w.request(ctx, http.MethodPost, w.fileURL(p, "write"), &buf, form.FormDataContentType(), true)
	if err != nil {
		return err
	}
	// The response is an array of file entries, not the file content.
	var entries []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(response, &entries); err != nil {
		return fmt.Errorf("e2b: decode upload response: %w", err)
	}
	if len(entries) != 1 || entries[0].Path == "" {
		return fmt.Errorf("e2b: expected one uploaded file entry")
	}
	return nil
}

// ReadFile downloads raw bytes without JSON or base64 interpretation.
func (w *E2BWorkspace) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	return w.request(ctx, http.MethodGet, w.fileURL(p, "read"), nil, "", true)
}

func (w *E2BWorkspace) fileURL(p, operation string) string {
	raw := p + ":" + operation + ":user:" + w.accessToken
	digest := sha256.Sum256([]byte(raw))
	signature := "v1_" + base64.RawStdEncoding.EncodeToString(digest[:])
	return w.envdURL + "/files?" + url.Values{"path": {p}, "username": {"user"}, "signature": {signature}}.Encode()
}

// ListFiles lists immediate children via envd's Connect JSON filesystem API.
func (w *E2BWorkspace) ListFiles(ctx context.Context, dir string) ([]FileInfo, error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	var response struct {
		Entries []struct {
			Name string          `json:"name"`
			Path string          `json:"path"`
			Type json.RawMessage `json:"type"`
			Size json.RawMessage `json:"size"`
		} `json:"entries"`
	}
	if err := w.rpc(ctx, "filesystem.Filesystem/ListDir", map[string]any{"path": dir, "depth": 1}, &response); err != nil {
		return nil, err
	}
	files := make([]FileInfo, 0, len(response.Entries))
	for _, entry := range response.Entries {
		if entry.Name == "" || entry.Path == "" {
			return nil, fmt.Errorf("e2b: directory entry missing name or path")
		}
		// ProtoJSON accepts enum names or numbers and encodes int64 as strings.
		var kind string
		switch string(entry.Type) {
		case `"FILE_TYPE_FILE"`, "1":
			kind = "file"
		case `"FILE_TYPE_DIRECTORY"`, "2":
			kind = "directory"
		case `"FILE_TYPE_SYMLINK"`, "3":
			kind = "symlink"
		default:
			return nil, fmt.Errorf("e2b: unsupported directory entry type")
		}
		var size int64
		if len(entry.Size) > 0 {
			raw := entry.Size
			if raw[0] == '"' {
				var text string
				if err := json.Unmarshal(raw, &text); err != nil {
					return nil, err
				}
				raw = []byte(text)
			}
			if err := json.Unmarshal(raw, &size); err != nil || size < 0 {
				return nil, fmt.Errorf("e2b: invalid file size")
			}
		}
		files = append(files, FileInfo{Name: entry.Name, Path: entry.Path, IsDir: kind == "directory", Size: size})
	}
	return files, nil
}

// RemoveFile removes the requested envd filesystem entry. The provider may also
// remove directories recursively, so callers should pass only intended paths.
func (w *E2BWorkspace) RemoveFile(ctx context.Context, p string) error {
	if err := w.prepareLease(ctx); err != nil {
		return err
	}
	return w.rpc(ctx, "filesystem.Filesystem/Remove", map[string]any{"path": p}, nil)
}

// Close destroys the sandbox through the lifecycle API.
func (w *E2BWorkspace) Close(ctx context.Context) error {
	return w.api(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(w.sandboxID), nil, nil)
}

func (w *E2BWorkspace) api(ctx context.Context, method, route string, body any, result any) error {
	return w.jsonRequest(ctx, method, w.apiURL+route, body, result, false)
}
func (w *E2BWorkspace) rpc(ctx context.Context, route string, body any, result any) error {
	return w.jsonRequest(ctx, http.MethodPost, w.envdURL+"/"+route, body, result, true)
}
func (w *E2BWorkspace) jsonRequest(ctx context.Context, method, target string, body, result any, envd bool) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	data, err := w.request(ctx, method, target, reader, "application/json", envd)
	if err != nil {
		return err
	}
	// Empty JSON objects are valid for void RPC responses; malformed bodies are not.
	if envd && result == nil {
		var object map[string]any
		if err := json.Unmarshal(data, &object); err != nil || object == nil {
			return fmt.Errorf("e2b: invalid RPC response")
		}
		return nil
	}
	if result != nil {
		if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			return fmt.Errorf("e2b: missing JSON response")
		}
		if err := json.Unmarshal(data, result); err != nil {
			return fmt.Errorf("e2b: decode response: %w", err)
		}
	}
	return nil
}

func (w *E2BWorkspace) newRequest(ctx context.Context, method, target string, body io.Reader, contentType string, envd bool) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("e2b: create request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if envd {
		req.Header.Set("E2b-Sandbox-Id", w.sandboxID)
		req.Header.Set("E2b-Sandbox-Port", "49983")
		req.Header.Set("X-Access-Token", w.accessToken)
		req.SetBasicAuth("user", "")
		req.Header.Set("Connect-Protocol-Version", "1")
	} else {
		req.Header.Set("X-API-Key", w.apiKey)
	}
	return req, nil
}
func (w *E2BWorkspace) send(req *http.Request) (*http.Response, error) {
	resp, err := w.client.Do(req)
	if err != nil {
		// Signed URLs carry a bearer capability; do not include them in errors.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("e2b: request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		body, err := e2bReadResponse(resp.Body)
		if err != nil {
			return nil, err
		}
		return nil, &httpx.StatusError{StatusCode: resp.StatusCode, Body: body}
	}
	return resp, nil
}
func (w *E2BWorkspace) request(ctx context.Context, method, target string, body io.Reader, contentType string, envd bool) ([]byte, error) {
	req, err := w.newRequest(ctx, method, target, body, contentType, envd)
	if err != nil {
		return nil, err
	}
	resp, err := w.send(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return e2bReadResponse(resp.Body)
}
func e2bReadResponse(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, e2bResponseLimit+1))
	if err != nil {
		return nil, fmt.Errorf("e2b: read response: %w", err)
	}
	if len(data) > e2bResponseLimit {
		return nil, fmt.Errorf("e2b: response exceeds 32 MiB")
	}
	return data, nil
}

func (w *E2BWorkspace) prepareLease(ctx context.Context) error {
	return w.lease.prepare(ctx, func(ctx context.Context) error {
		return w.api(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(w.sandboxID)+"/timeout", map[string]any{"timeout": int64(w.lease.duration / time.Second)}, nil)
	})
}
