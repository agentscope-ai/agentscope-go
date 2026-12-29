package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func TestOpenSandboxConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  OpenSandboxConfig
	}{
		{"missing URL", OpenSandboxConfig{APIKey: "key"}},
		{"bad scheme", OpenSandboxConfig{BaseURL: "file://host", APIKey: "key"}},
		{"query", OpenSandboxConfig{BaseURL: "http://host?key=x", APIKey: "key"}},
		{"credentials", OpenSandboxConfig{BaseURL: "http://user:password@host", APIKey: "key"}},
		{"missing key", OpenSandboxConfig{BaseURL: "http://host"}},
		{"missing image", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key"}},
		{"ambiguous source", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", Image: "ubuntu", Template: "tpl"}},
		{"negative timeout", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", CommandTimeout: -time.Second}},
		{"tiny timeout", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", CommandTimeout: time.Nanosecond}},
		{"relative directory", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", WorkDir: "relative"}},
		{"attached positive lease", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", Lease: time.Minute}},
		{"attached interval", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", RenewInterval: time.Second}},
		{"attached lease below -1", OpenSandboxConfig{BaseURL: "http://host", APIKey: "key", SandboxID: "sb", Lease: -2 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewOpenSandboxWorkspace(tc.cfg); err == nil {
				t.Fatal("expected config error")
			}
		})
	}
}

func TestOpenSandboxCreate(t *testing.T) {
	for _, template := range []bool{false, true} {
		t.Run(fmt.Sprint(template), func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/v1/sandboxes" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				if r.Header.Get("OPEN-SANDBOX-API-KEY") != "key" {
					t.Error("missing lifecycle key")
				}
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				w.WriteHeader(202)
				_, _ = io.WriteString(w, `{"id":"created"}`)
			}))
			defer srv.Close()
			cfg := OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", Image: "ubuntu:22.04"}
			if template {
				cfg.Image = ""
				cfg.Template = "native-tpl"
			}
			ws, err := NewOpenSandboxWorkspace(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if ws.sandboxID != "created" || ws.BasePath() != "/home/user" {
				t.Fatalf("unexpected workspace: %+v", ws)
			}
			if got["timeout"] != float64(1800) || got["template"] != nil {
				t.Fatalf("wrong payload: %#v", got)
			}
			if ws.lease == nil || ws.lease.duration != 30*time.Minute || ws.lease.interval != 15*time.Minute {
				t.Fatalf("missing default lease: %+v", ws.lease)
			}
			if template {
				if got["templateId"] != "native-tpl" || got["image"] != nil {
					t.Fatalf("wrong template payload: %#v", got)
				}
			} else {
				if got["image"].(map[string]any)["uri"] != "ubuntu:22.04" || len(got["entrypoint"].([]any)) != 3 {
					t.Fatalf("wrong image payload: %#v", got)
				}
			}
			if got["resourceLimits"].(map[string]any)["memory"] != "512Mi" {
				t.Fatal("missing resource defaults")
			}
		})
	}
}

func TestOpenSandboxCreateCustomOptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got struct {
			Entrypoint     []string
			ResourceLimits map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		if len(got.Entrypoint) != 1 || got.Entrypoint[0] != "custom-init" || got.ResourceLimits["cpu"] != "2" {
			t.Errorf("options lost: %+v", got)
		}
		_, _ = io.WriteString(w, `{"id":"sb"}`)
	}))
	defer srv.Close()
	_, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", Image: "custom", Entrypoint: []string{"custom-init"}, ResourceLimits: map[string]string{"cpu": "2", "memory": "1Gi"}})
	if err != nil {
		t.Fatal(err)
	}
}

func openSandboxFixture(t *testing.T, handler http.HandlerFunc) *OpenSandboxWorkspace {
	t.Helper()
	execd := httptest.NewServer(handler)
	t.Cleanup(execd.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/sandboxes/sb/endpoints/44772" {
			t.Errorf("unexpected lifecycle request %s %s", r.Method, r.URL)
		}
		_, _ = fmt.Fprintf(w, `{"endpoint":%q,"headers":{"X-EXECD-ACCESS-TOKEN":"token"}}`, strings.TrimPrefix(execd.URL, "http://"))
	}))
	t.Cleanup(srv.Close)
	ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", SandboxID: "sb", WorkDir: "/workspace"})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestOpenSandboxFiles(t *testing.T) {
	var content = []byte{0, 255, 'a', '&', '?'}
	ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-EXECD-ACCESS-TOKEN") != "token" {
			t.Error("missing execd token")
		}
		switch r.URL.Path {
		case "/files/upload":
			if r.Method != "POST" {
				t.Error("upload must POST")
			}
			reader, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			part, err := reader.NextPart()
			if err != nil {
				t.Error(err)
				return
			}
			if part.FormName() != "metadata" {
				t.Error("metadata must precede file")
			}
			var metadata map[string]any
			if err := json.NewDecoder(part).Decode(&metadata); err != nil {
				t.Error(err)
			}
			if metadata["path"] != "/workspace/a &?#.bin" || metadata["mode"] != float64(644) {
				t.Errorf("bad metadata: %#v", metadata)
			}
			part, err = reader.NextPart()
			if err != nil {
				t.Error(err)
				return
			}
			got, err := io.ReadAll(part)
			if err != nil {
				t.Error(err)
			}
			if part.FormName() != "file" || !bytes.Equal(got, content) {
				t.Error("binary upload corrupted")
			}
		case "/files/download":
			if r.Method != "GET" || r.URL.Query().Get("path") != "/workspace/a &?#.bin" {
				t.Errorf("wrong download: %s", r.URL)
			}
			_, _ = w.Write(content)
		case "/directories/list":
			if r.URL.Query().Get("path") != "/workspace/dir &?#" || r.URL.Query().Get("depth") != "1" {
				t.Errorf("wrong list query: %s", r.URL)
			}
			_, _ = io.WriteString(w, `[{"path":"/workspace/dir &?#/a","type":"file","size":5},{"path":"/workspace/dir &?#/sub","type":"directory","size":0}]`)
		case "/files":
			if r.Method != "DELETE" || r.URL.Query().Get("path") != "/workspace/a &?#.bin" {
				t.Errorf("wrong delete: %s %s", r.Method, r.URL)
			}
		default:
			t.Errorf("unexpected execd route: %s", r.URL)
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	if err := ws.WriteFile(ctx, "a &?#.bin", content); err != nil {
		t.Fatal(err)
	}
	got, err := ws.ReadFile(ctx, "a &?#.bin")
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("read: %q, %v", got, err)
	}
	files, err := ws.ListFiles(ctx, "dir &?#")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Name != "a" || files[0].Size != 5 || files[0].IsDir || !files[1].IsDir {
		t.Fatalf("wrong entries: %+v", files)
	}
	if err := ws.RemoveFile(ctx, "a &?#.bin"); err != nil {
		t.Fatal(err)
	}
}

func TestOpenSandboxUploadMetadataFile(t *testing.T) {
	ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		// execd pairs multipart files by field name. A plain form value is invisible to it.
		meta := r.MultipartForm.File["metadata"]
		if len(meta) != 1 || len(r.MultipartForm.File["file"]) != 1 {
			http.Error(w, "expected one metadata file and one content file", http.StatusBadRequest)
			return
		}
		if got := meta[0].Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("metadata content type = %q", got)
		}
	})
	if err := ws.WriteFile(t.Context(), "hello.bin", []byte{0, 255}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenSandboxExecute(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		code         int
		wantErr      bool
	}{
		{"success", "data: {\"type\":\"stdout\",\"text\":\"hello\\n\"}\n\ndata: {\"type\":\"stderr\",\"text\":\"warn\"}\n\ndata: {\"type\":\"execution_complete\",\"exit_code\":0}\n\n", 0, false},
		{"execd success", "{\"type\":\"init\"}\n\n{\"type\":\"stdout\",\"text\":\"hello\\n\"}\n\n{\"type\":\"stderr\",\"text\":\"warn\"}\n\n{\"type\":\"execution_complete\",\"exit_code\":0}\n\n", 0, false},
		{"execd nonzero", "{\"type\":\"stdout\",\"text\":\"ok\"}\r\n\r\n{\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"exit_code\":7}}", 7, false},
		{"execd incomplete", "{\"type\":\"stdout\",\"text\":\"partial\"}\n\n", 0, true},
		{"execd malformed", "{broken}\n\n{\"type\":\"execution_complete\"}\n\n", 0, true},
		{"multiline SSE", "data: {\"type\":\r\ndata: \"execution_complete\"}\r\n\r\n", 0, false},
		{"old server", "data: {\"type\":\"execution_complete\"}\n\n", 0, false},
		{"nonzero", "data: {\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"evalue\":\"exit\",\"exit_code\":7}}\n\ndata: {\"type\":\"execution_complete\"}\n\n", 7, false},
		{"old nonzero", "data: {\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"evalue\":\"3\"}}\n\n", 3, false},
		{"timeout", "data: {\"type\":\"error\",\"error\":{\"ename\":\"CommandTimeout\",\"evalue\":\"timeout\",\"exit_code\":-1}}\n\n", -1, false},
		{"startup failure", "data: {\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"evalue\":\"failed to start\"}}\n\n", 0, true},
		{"other error", "data: {\"type\":\"error\",\"error\":{\"ename\":\"InternalError\",\"evalue\":\"failure\"}}\n\n", 0, true},
		{"missing details", "data: {\"type\":\"error\"}\n\n", 0, true},
		{"bad json", "data: invalid\n\n", 0, true},
		{"incomplete", "data: {\"type\":\"stdout\",\"text\":\"partial\"}\n\n", 0, true},
		{"unknown", "data: {\"type\":\"mystery\"}\n\n", 0, true},
		{"empty", "", 0, true},
		{"zero failure", "data: {\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"exit_code\":0}}\n\n", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/command" {
					t.Errorf("wrong command route: %s %s", r.Method, r.URL)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body["timeout"] != float64(60000) || body["cwd"] != "/workspace" || body["command"] != "echo hello" || body["background"] != false {
					t.Errorf("wrong command payload: %#v", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.stream)
			})
			result, err := ws.Execute(context.Background(), "echo hello")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", result)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.ExitCode != tc.code {
				t.Fatalf("exit = %d, want %d", result.ExitCode, tc.code)
			}
			if (tc.name == "success" || tc.name == "execd success") && (result.Stdout != "hello\n" || result.Stderr != "warn") {
				t.Fatalf("wrong output: %+v", result)
			}
		})
	}
}

func TestOpenSandboxMalformedResponses(t *testing.T) {
	for _, tc := range []struct{ name, body string }{{"invalid", "bad json"}, {"null", "null"}, {"missing ID", `{}`}, {"empty ID", `{"id":""}`}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer srv.Close()
			if _, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", Image: "ubuntu"}); err == nil {
				t.Fatal("accepted malformed create response")
			}
		})
	}
	for _, body := range []string{"bad json", "null", `{}`, `[{"path":"x"}]`} {
		t.Run("list "+body, func(t *testing.T) {
			ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			if _, err := ws.ListFiles(context.Background(), "."); err == nil {
				t.Fatal("accepted malformed list")
			}
		})
	}
}

func TestOpenSandboxEndpointErrors(t *testing.T) {
	for _, body := range []string{"bad json", `{}`, `{"endpoint":"file://host"}`, `{"endpoint":"http://user:pass@host"}`, `{"endpoint":"http://host?token=x"}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
			defer srv.Close()
			ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", SandboxID: "sb"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ws.ReadFile(context.Background(), "x"); err == nil {
				t.Fatal("accepted invalid endpoint")
			}
		})
	}
}

func TestOpenSandboxHTTPFailure(t *testing.T) {
	for _, status := range []int{302, 400, 401, 404, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"failure"}`)
			})
			_, err := ws.ReadFile(context.Background(), "missing")
			var statusErr *httpx.StatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != status {
				t.Fatalf("wrong error: %v", err)
			}
		})
	}
}

func TestOpenSandboxClose(t *testing.T) {
	for _, status := range []int{204, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "DELETE" || r.URL.Path != "/v1/sandboxes/sb" || r.Header.Get("OPEN-SANDBOX-API-KEY") != "key" {
					t.Errorf("wrong close request: %s %s", r.Method, r.URL)
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", SandboxID: "sb"})
			if err != nil {
				t.Fatal(err)
			}
			if err := ws.Close(); (err != nil) != (status == 500) {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

func TestOpenSandboxCancellation(t *testing.T) {
	ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ws.ReadFile(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("read cancellation: %v", err)
	}
	if _, err := ws.Execute(ctx, "sleep 100"); !errors.Is(err, context.Canceled) {
		t.Fatalf("execute cancellation: %v", err)
	}
}

func TestOpenSandboxRedirectDoesNotForwardCredentials(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed credential-bearing redirect") }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", SandboxID: "sb"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.ReadFile(context.Background(), "x"); err == nil {
		t.Fatal("redirect should fail")
	}
}

func TestOpenSandboxCommandInFlightCancellation(t *testing.T) {
	started := make(chan struct{})
	ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"init\"}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ws.Execute(ctx, "wait"); done <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("command did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command did not cancel")
	}
}

func TestOpenSandboxConcurrentOperations(t *testing.T) {
	ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "bytes") })
	done := make(chan error, 12)
	for range 12 {
		go func() { _, err := ws.ReadFile(context.Background(), "file"); done <- err }()
	}
	for range 12 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenSandboxPreservesFilePathTraversal(t *testing.T) {
	for _, p := range []string{"link/../file", "/other/link/../file"} {
		t.Run(p, func(t *testing.T) {
			want := p
			if !strings.HasPrefix(p, "/") {
				want = "/workspace/" + p
			}
			ws := openSandboxFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("path") != want {
					t.Errorf("changed symlink traversal semantics: %q, want %q", r.URL.Query().Get("path"), want)
				}
				_, _ = io.WriteString(w, "content")
			})
			if _, err := ws.ReadFile(context.Background(), p); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type commandTransport func(*http.Request) (*http.Response, error)

func (f commandTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOpenSandboxInterruptOnCancellation(t *testing.T) {
	first := `{"type":"init","text":"a +&/b"}` + "\n\n"
	for _, tc := range []struct {
		name      string
		stream    string
		interrupt bool
	}{
		{"cancel", first, true},
		{"deadline", "data: " + first, true},
		{"repeated init", first + "{\"type\":\"init\",\"text\":\"other\"}\n\n", true},
		{"interrupt failed", first, true},
		{"interrupt stalled", first, true},
		{"no id", "{\"type\":\"init\"}\n\n", false},
		{"completed", first + "{\"type\":\"execution_complete\",\"exit_code\":0}\n\n", false},
		{"exited", first + "{\"type\":\"error\",\"error\":{\"ename\":\"CommandExecError\",\"exit_code\":7}}\n\n", false},
		{"command timeout", first, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: "https://api.test", SandboxID: "sb", APIKey: "key"})
				if err != nil {
					t.Fatal(err)
				}
				var requests []string
				ws.client.Transport = commandTransport(func(r *http.Request) (*http.Response, error) {
					requests = append(requests, r.Method)
					reply := func(code int, body io.ReadCloser) (*http.Response, error) {
						return &http.Response{StatusCode: code, Header: make(http.Header), Body: body}, nil
					}
					if r.Method == "GET" {
						return reply(200, io.NopCloser(strings.NewReader(`{"endpoint":"https://exec.test/runtime","headers":{"X-Execd-Access-Token":"access"}}`)))
					}
					if r.URL.Host != "exec.test" || r.URL.Path != "/runtime/command" || r.Header.Get("X-Execd-Access-Token") != "access" || r.Header.Get("Open-Sandbox-API-Key") != "" {
						t.Errorf("unexpected data plane request: %s", r.URL)
					}
					if r.Method == "POST" {
						_ = r.Body.Close()
						reader, writer := io.Pipe()
						go func() {
							defer writer.Close()
							_, _ = io.WriteString(writer, tc.stream)
							<-r.Context().Done()
						}()
						return reply(200, reader)
					}
					if r.Method != "DELETE" || len(r.URL.Query()) != 1 || r.URL.Query().Get("id") != "a +&/b" || r.Header.Get("Accept") != "" || r.Header.Get("Content-Type") != "" || r.Context().Err() != nil {
						t.Errorf("invalid interrupt: %s %s", r.Method, r.URL)
					}
					switch tc.name {
					case "interrupt failed":
						return reply(500, io.NopCloser(strings.NewReader("server error")))
					case "interrupt stalled":
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return reply(200, http.NoBody)
				})
				ctx, cancel := context.WithCancel(context.Background())
				if tc.name == "deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Second)
					defer stop()
				}
				defer cancel()
				done := make(chan error, 1)
				go func() { _, err := ws.Execute(ctx, "wait"); done <- err }()
				synctest.Wait()
				want := context.Canceled
				if tc.name == "deadline" || tc.name == "command timeout" {
					want = context.DeadlineExceeded
				} else {
					cancel()
				}
				start := time.Now()
				err = <-done
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if tc.name == "interrupt stalled" && time.Since(start) != 2*time.Second {
					t.Fatalf("interrupt wait = %v, want 2s", time.Since(start))
				}
				methods := "GET POST"
				if tc.interrupt {
					methods += " DELETE"
				}
				if strings.Join(requests, " ") != methods {
					t.Fatalf("requests %v, want %s", requests, methods)
				}
			})
		})
	}
}
