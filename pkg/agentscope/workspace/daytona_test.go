package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

const testDaytonaAPIKey = "test-key"

// newDaytonaFixture serves the sandbox lookup and routes toolbox requests to
// handler. The lookup resolves the configured name to a separate sandbox ID so
// tests catch any request that keeps using the caller-supplied name.
func newDaytonaFixture(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testDaytonaAPIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandbox/ws-1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "sbx_123",
				"toolboxProxyUrl": srv.URL + "/toolbox",
			})
		case strings.HasPrefix(r.URL.Path, "/toolbox/sbx_123/"):
			handler(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newDaytonaTestWorkspace(t *testing.T, srv *httptest.Server) *DaytonaWorkspace {
	t.Helper()
	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      testDaytonaAPIKey,
		WorkspaceID: "ws-1",
	})
	if err != nil {
		t.Fatalf("NewDaytonaWorkspace: %v", err)
	}
	return ws
}

func TestDaytonaInterfaceCompliance(t *testing.T) {
	var _ Workspace = (*DaytonaWorkspace)(nil)
}

func TestNewDaytonaWorkspace_MissingBaseURL(t *testing.T) {
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for missing base URL")
	}
	if !strings.Contains(err.Error(), "base URL") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_InvalidBaseURL(t *testing.T) {
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     "localhost",
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for invalid base URL")
	}
	if !strings.Contains(err.Error(), "base URL") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_MissingAPIKey(t *testing.T) {
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     "http://localhost",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for missing API key")
	}
	if !strings.Contains(err.Error(), "API key") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_MissingWorkspaceID(t *testing.T) {
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL: "http://localhost",
		APIKey:  "key",
	})
	if err == nil {
		t.Fatal("expected error for missing workspace ID")
	}
	if !strings.Contains(err.Error(), "workspace ID") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_Success(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/toolbox/sbx_123/process/execute" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":"hello","exitCode":0}`))
			return
		}
		http.NotFound(w, r)
	})

	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      testDaytonaAPIKey,
		WorkspaceID: "ws-1",
	})
	if err != nil {
		t.Fatalf("NewDaytonaWorkspace: %v", err)
	}
	if ws.BasePath() != "/home/daytona" {
		t.Errorf("BasePath = %q, want /home/daytona", ws.BasePath())
	}
	if _, err := ws.Execute(context.Background(), "echo hello"); err != nil {
		t.Fatalf("Execute after lookup: %v", err)
	}
}

func TestNewDaytonaWorkspace_RejectsRedirect(t *testing.T) {
	var targetRequests int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetRequests++
		_, _ = w.Write([]byte(`{"id":"sbx_123","toolboxProxyUrl":"https://proxy.example.com/toolbox"}`))
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/sandbox/ws-1", http.StatusFound)
	}))
	defer srv.Close()

	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for redirected sandbox lookup")
	}
	if targetRequests != 0 {
		t.Errorf("redirect target received %d requests, want 0", targetRequests)
	}
}

func TestNewDaytonaWorkspace_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "sandbox not found", http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "nonexistent",
	})
	if err == nil {
		t.Fatal("expected error for non-existent sandbox")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_ResolvesNameToID(t *testing.T) {
	var executePath string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandbox/my-name":
			_, _ = w.Write([]byte(`{"id":"sbx_123","toolboxProxyUrl":"` + srv.URL + `/toolbox"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/toolbox/sbx_123/process/execute":
			executePath = r.URL.Path
			_, _ = w.Write([]byte(`{"result":"ok","exitCode":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "my-name",
	})
	if err != nil {
		t.Fatalf("NewDaytonaWorkspace: %v", err)
	}
	if _, err := ws.Execute(context.Background(), "true"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if executePath != "/toolbox/sbx_123/process/execute" {
		t.Errorf("execute path = %q, want /toolbox/sbx_123/process/execute", executePath)
	}
}

func TestNewDaytonaWorkspace_MissingSandboxID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"toolboxProxyUrl":"https://proxy.example.com/toolbox"}`))
	}))
	defer srv.Close()

	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for sandbox response without an ID")
	}
	if !strings.Contains(err.Error(), "sandbox ID") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_ToolboxProxyFallback(t *testing.T) {
	var proxyCalls int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sandbox/ws-1":
			_, _ = w.Write([]byte(`{"id":"sbx_123"}`))
		case "/sandbox/sbx_123/toolbox-proxy-url":
			proxyCalls++
			_, _ = w.Write([]byte(`{"url":"` + srv.URL + `/toolbox"}`))
		case "/toolbox/sbx_123/process/execute":
			_, _ = w.Write([]byte(`{"result":"ok","exitCode":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err != nil {
		t.Fatalf("NewDaytonaWorkspace: %v", err)
	}
	if proxyCalls != 1 {
		t.Errorf("proxy calls = %d, want 1", proxyCalls)
	}
	if _, err := ws.Execute(context.Background(), "true"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestNewDaytonaWorkspace_MissingToolboxProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sandbox/ws-1":
			_, _ = w.Write([]byte(`{"id":"sbx_123"}`))
		case "/sandbox/sbx_123/toolbox-proxy-url":
			_, _ = w.Write([]byte(`{"url":""}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for missing toolbox proxy URL")
	}
	if !strings.Contains(err.Error(), "toolbox proxy URL") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNewDaytonaWorkspace_InvalidToolboxProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sbx_123","toolboxProxyUrl":"ftp://proxy.example.com"}`))
	}))
	defer srv.Close()

	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      "key",
		WorkspaceID: "ws-1",
	})
	if err == nil {
		t.Fatal("expected error for invalid toolbox proxy URL")
	}
	if !strings.Contains(err.Error(), "toolbox proxy URL") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestDaytonaExecute(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/toolbox/sbx_123/process/execute" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		var req daytonaExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.Command != "echo hello" {
			t.Errorf("command = %q, want %q", req.Command, "echo hello")
		}
		if req.Timeout != 30 {
			t.Errorf("timeout = %d, want 30", req.Timeout)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"hello\n","exitCode":0}`))
	})

	ws := newDaytonaTestWorkspace(t, srv)
	result, err := ws.Execute(context.Background(), "echo hello")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Stdout != "hello\n" {
		t.Errorf("Stdout = %q, want %q", result.Stdout, "hello\n")
	}
	if result.Stderr != "" {
		t.Errorf("Stderr = %q, want empty", result.Stderr)
	}
	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", result.ExitCode)
	}
}

func TestDaytonaExecute_NonZeroExit(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"command not found","exitCode":127}`))
	})
	ws := newDaytonaTestWorkspace(t, srv)

	result, err := ws.Execute(context.Background(), "badcmd")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Stdout != "command not found" {
		t.Errorf("Stdout = %q, want %q", result.Stdout, "command not found")
	}
	if result.ExitCode != 127 {
		t.Errorf("ExitCode = %d, want 127", result.ExitCode)
	}
}

func TestDaytonaExecute_CustomTimeout(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req daytonaExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.Timeout != 2 {
			t.Errorf("timeout = %d, want 2", req.Timeout)
		}
		_, _ = w.Write([]byte(`{"result":"ok","exitCode":0}`))
	})
	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:        srv.URL,
		APIKey:         testDaytonaAPIKey,
		WorkspaceID:    "ws-1",
		CommandTimeout: 1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaytonaWorkspace: %v", err)
	}
	if _, err := ws.Execute(context.Background(), "true"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestDaytonaExecute_ServerError(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	})
	ws := newDaytonaTestWorkspace(t, srv)

	_, err := ws.Execute(context.Background(), "ls")
	if err == nil {
		t.Fatal("expected error for server error")
	}
	var status *httpx.StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusInternalServerError {
		t.Errorf("error = %v, want a 500 StatusError", err)
	}
}

func TestDaytonaExecute_MalformedResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "invalid json", body: `not json`},
		{name: "missing result", body: `{"exitCode":0}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			})
			ws := newDaytonaTestWorkspace(t, srv)
			if _, err := ws.Execute(context.Background(), "true"); err == nil {
				t.Fatal("expected error for malformed execute response")
			}
		})
	}
}

func TestDaytonaWriteFile(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		wantPath     string
		wantFilename string
	}{
		{name: "relative", path: "test.txt", wantPath: "/home/daytona/test.txt", wantFilename: "test.txt"},
		{name: "absolute", path: "/tmp/abs.txt", wantPath: "/tmp/abs.txt", wantFilename: "abs.txt"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/toolbox/sbx_123/files/upload-v2" {
					http.NotFound(w, r)
					return
				}
				if got := r.URL.Query().Get("path"); got != tc.wantPath {
					t.Errorf("path = %q, want %q", got, tc.wantPath)
				}
				if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
					t.Errorf("Content-Type = %q, want multipart/form-data", r.Header.Get("Content-Type"))
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					http.Error(w, "bad form", http.StatusBadRequest)
					return
				}
				file, header, err := r.FormFile("file")
				if err != nil {
					http.Error(w, "missing file", http.StatusBadRequest)
					return
				}
				defer file.Close()
				data, err := io.ReadAll(file)
				if err != nil {
					http.Error(w, "read error", http.StatusInternalServerError)
					return
				}
				if got := string(data); got != "file content" {
					t.Errorf("file = %q, want %q", got, "file content")
				}
				if header.Filename != tc.wantFilename {
					t.Errorf("filename = %q, want %s", header.Filename, tc.wantFilename)
				}
				w.WriteHeader(http.StatusOK)
			})

			ws := newDaytonaTestWorkspace(t, srv)
			if err := ws.WriteFile(context.Background(), tc.path, []byte("file content")); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		})
	}
}

func TestDaytonaReadFile(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/toolbox/sbx_123/files/download" {
			http.NotFound(w, r)
			return
		}
		if path := r.URL.Query().Get("path"); path != "/home/daytona/readme.md" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("# Hello World"))
	})
	ws := newDaytonaTestWorkspace(t, srv)

	data, err := ws.ReadFile(context.Background(), "readme.md")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "# Hello World" {
		t.Errorf("content = %q, want %q", string(data), "# Hello World")
	}
}

func TestDaytonaReadFile_NotFound(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	ws := newDaytonaTestWorkspace(t, srv)

	_, err := ws.ReadFile(context.Background(), "missing.txt")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	var status *httpx.StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusNotFound {
		t.Errorf("error = %v, want a 404 StatusError", err)
	}
}

func TestDaytonaListFiles(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/toolbox/sbx_123/files" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("path"); got != "/home/daytona/." {
			t.Errorf("path = %q, want /home/daytona/.", got)
		}
		files := []daytonaFileInfo{
			{Name: "main.go", Path: "/home/daytona/main.go", IsDir: false, Size: 1024},
			{Name: "pkg", Path: "/home/daytona/pkg", IsDir: true, Size: 0},
			{Name: "go.mod", Path: "/home/daytona/go.mod", IsDir: false, Size: 256},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(files)
	})
	ws := newDaytonaTestWorkspace(t, srv)

	files, err := ws.ListFiles(context.Background(), ".")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("got %d files, want 3", len(files))
	}
	found := make(map[string]FileInfo)
	for _, f := range files {
		found[f.Name] = f
	}
	if f, ok := found["main.go"]; !ok {
		t.Error("missing main.go")
	} else if f.IsDir || f.Size != 1024 || f.Path != "/home/daytona/main.go" {
		t.Errorf("main.go = %+v", f)
	}
	if f, ok := found["pkg"]; !ok {
		t.Error("missing pkg")
	} else if !f.IsDir {
		t.Error("pkg should be a directory")
	}
}

func TestDaytonaListFiles_MalformedResponse(t *testing.T) {
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	})
	ws := newDaytonaTestWorkspace(t, srv)

	if _, err := ws.ListFiles(context.Background(), "."); err == nil {
		t.Fatal("expected error for malformed file list")
	}
}

func TestDaytonaRemoveFile(t *testing.T) {
	var deletedPath string
	srv := newDaytonaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/toolbox/sbx_123/files" {
			http.NotFound(w, r)
			return
		}
		deletedPath = r.URL.Query().Get("path")
		w.WriteHeader(http.StatusNoContent)
	})
	ws := newDaytonaTestWorkspace(t, srv)

	if err := ws.RemoveFile(context.Background(), "trash.txt"); err != nil {
		t.Fatalf("RemoveFile: %v", err)
	}
	if deletedPath != "/home/daytona/trash.txt" {
		t.Errorf("deleted path = %q, want /home/daytona/trash.txt", deletedPath)
	}
}

func TestDaytonaResolvePath(t *testing.T) {
	ws := &DaytonaWorkspace{baseURL: "http://x"}

	tests := []struct {
		input string
		want  string
	}{
		{"file.txt", "/home/daytona/file.txt"},
		{"sub/dir/file.go", "/home/daytona/sub/dir/file.go"},
		{"/absolute/path", "/absolute/path"},
		{"/home/daytona/already", "/home/daytona/already"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := ws.resolvePath(tc.input)
			if got != tc.want {
				t.Errorf("resolvePath(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
