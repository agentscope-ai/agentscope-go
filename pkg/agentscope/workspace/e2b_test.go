package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type e2bRoundTripFunc func(*http.Request) (*http.Response, error)

func (f e2bRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestE2BCurrentCreateProtocol(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = e2bRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.e2b.app" || r.URL.Path != "/v2/sandboxes" || r.Header.Get("X-API-Key") != "key" {
			return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("no matching operation"))}, nil
		}
		return &http.Response{StatusCode: 201, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.4.0"}`))}, nil
	})
	if _, err := NewE2BWorkspace(context.Background(), E2BConfig{APIKey: "key"}); err != nil {
		t.Fatal(err)
	}
}

// Fixtures implement the official HTTP/Connect JSON contract, not the old
// lifecycle /sandboxes/{id}/files and /commands paths.
func e2bFixture(t *testing.T, handler http.HandlerFunc) *E2BWorkspace {
	t.Helper()
	envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" || r.Header.Get("X-E2B-Api-Key") != "" {
			t.Error("lifecycle credential leaked to envd")
		}
		if r.Header.Get("X-Access-Token") != "token" || r.Header.Get("E2b-Sandbox-Id") != "sb" || r.Header.Get("E2b-Sandbox-Port") != "49983" {
			t.Error("missing envd routing or token")
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "user" || password != "" {
			t.Error("missing sandbox user")
		}
		handler(w, r)
	}))
	t.Cleanup(envd.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "key" || r.Header.Get("X-Access-Token") != "" {
			t.Error("incorrect lifecycle authentication")
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v2/sandboxes":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["templateID"] != "base" || body["timeout"] != float64(1800) {
				t.Errorf("wrong create body: %#v", body)
			}
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.4.0"}`)
		case r.Method == "DELETE" && r.URL.Path == "/sandboxes/sb":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected lifecycle route: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	ws, err := NewE2BWorkspace(context.Background(), E2BConfig{APIKey: "key", APIBaseURL: api.URL, EnvdBaseURL: envd.URL})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestE2BFiles(t *testing.T) {
	content := []byte{0, 255, 'Y', 'Q', '=', '='}
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files" {
			if r.URL.Query().Get("path") != "a &?#.bin" || r.URL.Query().Get("username") != "user" {
				t.Errorf("bad file query: %s", r.URL)
			}
			if r.Method == "GET" {
				if r.URL.Query().Get("signature") != "v1_lXIJgBs1Iys4VlshN5/0C1VceuLTLF7C2rgZwppkE7U" {
					t.Error("read signature does not match independent SHA256 vector")
				}
				_, _ = w.Write(content)
				return
			}
			if r.Method != "POST" {
				t.Errorf("wrong file method: %s", r.Method)
			}
			expected := sha256.Sum256([]byte("a &?#.bin:write:user:token"))
			if r.URL.Query().Get("signature") != "v1_"+base64.RawStdEncoding.EncodeToString(expected[:]) {
				t.Error("wrong write signature")
			}
			form, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			part, err := form.NextPart()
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
			_, _ = io.WriteString(w, `[{"name":"a &?#.bin","path":"/home/user/a &?#.bin"}]`)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Connect-Protocol-Version") != "1" {
			t.Error("missing Connect unary headers")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/filesystem.Filesystem/ListDir":
			if body["path"] != "dir &?#" || body["depth"] != float64(1) {
				t.Errorf("bad list request: %#v", body)
			}
			_, _ = io.WriteString(w, `{"entries":[{"name":"file","path":"/home/user/dir/file","type":"FILE_TYPE_FILE","size":"9007199254740993"},{"name":"sub","path":"/home/user/dir/sub","type":2},{"name":"link","path":"/home/user/dir/link","type":"FILE_TYPE_SYMLINK","size":5}]}`)
		case "/filesystem.Filesystem/Remove":
			if body["path"] != "dir &?#/file" {
				t.Errorf("bad remove request: %#v", body)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected envd route: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	if ws.BasePath() != "/home/user" {
		t.Fatal("unexpected base path")
	}
	if err := ws.WriteFile(ctx, "a &?#.bin", content); err != nil {
		t.Fatal(err)
	}
	got, err := ws.ReadFile(ctx, "a &?#.bin")
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("read: %v, %v", got, err)
	}
	files, err := ws.ListFiles(ctx, "dir &?#")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || files[0].Size != 9007199254740993 || !files[1].IsDir || files[2].IsDir {
		t.Fatalf("bad listing: %+v", files)
	}
	if err := ws.RemoveFile(ctx, "dir &?#/file"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// The Connect framing is intentionally encoded independently of the client.
func e2bTestFrame(flag byte, data string) []byte {
	header := []byte{flag, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(header[1:], uint32(len(data)))
	return append(header, []byte(data)...)
}
func e2bTestStream(messages ...string) []byte {
	var data []byte
	for _, message := range messages {
		data = append(data, e2bTestFrame(0, message)...)
	}
	return append(data, e2bTestFrame(2, `{}`)...)
}

const e2bStartEvent = `{"event":{"start":{"pid":42}}}`
const e2bEndEvent = `{"event":{"end":{"exited":true}}}`

func TestE2BExecute(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stream  []byte
		code    int
		wantErr bool
		kill    bool
	}{
		{"success", e2bTestStream(e2bStartEvent, `{"event":{"data":{"stdout":"aGVsbG8K"}}}`, `{"event":{"data":{"stderr":"d2Fybgo="}}}`, `{"event":{"keepalive":{}}}`, e2bEndEvent), 0, false, false},
		{"nonzero", e2bTestStream(e2bStartEvent, `{"event":{"end":{"exitCode":7,"exited":true,"error":"exit status 7"}}}`), 7, false, false},
		{"signal", e2bTestStream(e2bStartEvent, `{"event":{"end":{"exitCode":-1,"status":"signal: killed"}}}`), -1, false, false},
		{"empty", nil, 0, true, false},
		{"bad json", e2bTestStream("bad"), 0, true, false},
		{"missing event", e2bTestStream(`{}`), 0, true, false},
		{"before start", e2bTestStream(`{"event":{"data":{"stdout":"eA=="}}}`), 0, true, false},
		{"end before start", e2bTestStream(e2bEndEvent), 0, true, false},
		{"duplicate start", e2bTestStream(e2bStartEvent, e2bStartEvent), 0, true, true},
		{"bad base64", e2bTestStream(e2bStartEvent, `{"event":{"data":{"stdout":"not base64"}}}`), 0, true, true},
		{"ambiguous output", e2bTestStream(e2bStartEvent, `{"event":{"data":{"stdout":"eA==","stderr":"eA=="}}}`), 0, true, true},
		{"missing end", e2bTestStream(e2bStartEvent), 0, true, true},
		{"keepalive before start", e2bTestStream(`{"event":{"keepalive":{}}}`), 0, true, false},
		{"process error", e2bTestStream(e2bStartEvent, `{"event":{"end":{"error":"could not execute"}}}`), 0, true, false},
		{"malformed trailer", e2bTestFrame(2, "invalid"), 0, true, false},
		{"missing trailer", e2bTestFrame(0, e2bStartEvent), 0, true, true},
		{"trailer error", append(e2bTestFrame(0, e2bStartEvent), e2bTestFrame(2, `{"error":{"code":"internal","message":"failed"}}`)...), 0, true, true},
		{"truncated header", []byte{0, 0}, 0, true, false},
		{"truncated payload", []byte{0, 0, 0, 0, 9, '{'}, 0, true, false},
		{"compression", e2bTestFrame(1, `{}`), 0, true, false},
		{"bad trailer", e2bTestFrame(2, `null`), 0, true, false},
		{"zero pid", e2bTestStream(`{"event":{"start":{}}}`), 0, true, false},
		{"multiple events", e2bTestStream(`{"event":{"start":{"pid":42},"end":{}}}`), 0, true, false},
		{"data after end", e2bTestStream(e2bStartEvent, e2bEndEvent, `{"event":{"data":{"stdout":"eA=="}}}`), 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kills := 0
			ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/process.Process/SendSignal" {
					kills++
					var request map[string]any
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					if request["signal"] != "SIGNAL_SIGKILL" || request["process"].(map[string]any)["pid"] != float64(42) {
						t.Errorf("bad kill: %#v", request)
					}
					_, _ = io.WriteString(w, `{}`)
					return
				}
				if r.URL.Path != "/process.Process/Start" || r.Header.Get("Content-Type") != "application/connect+json" {
					t.Errorf("bad command request: %s", r.URL)
				}
				header := make([]byte, 5)
				if _, err := io.ReadFull(r.Body, header); err != nil {
					t.Error(err)
					return
				}
				payload := make([]byte, binary.BigEndian.Uint32(header[1:]))
				if _, err := io.ReadFull(r.Body, payload); err != nil {
					t.Error(err)
					return
				}
				var request struct {
					Process struct {
						Cmd  string
						Args []string
						Cwd  string
					}
					Stdin *bool
				}
				if err := json.Unmarshal(payload, &request); err != nil {
					t.Error(err)
				}
				if header[0] != 0 || request.Process.Cmd != "/bin/bash" || len(request.Process.Args) != 3 || request.Process.Args[2] != "echo hello" || request.Process.Cwd != "/home/user" || request.Stdin == nil || *request.Stdin {
					t.Errorf("bad process config: %+v", request)
				}
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(tc.stream)
			})
			result, err := ws.Execute(context.Background(), "echo hello")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error: %+v", result)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if result.ExitCode != tc.code {
					t.Fatalf("exit = %d, want %d", result.ExitCode, tc.code)
				}
				if tc.name == "success" && (result.Stdout != "hello\n" || result.Stderr != "warn\n") {
					t.Fatalf("bad output: %+v", result)
				}
			}
			if (kills == 1) != tc.kill {
				t.Fatalf("kills = %d, expected cleanup %v", kills, tc.kill)
			}
		})
	}
}

func TestE2BConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  E2BConfig
	}{
		{"missing key", E2BConfig{}},
		{"bad API URL", E2BConfig{APIKey: "key", APIBaseURL: "file://host"}},
		{"API query", E2BConfig{APIKey: "key", APIBaseURL: "https://host?token=secret"}},
		{"API credentials", E2BConfig{APIKey: "key", APIBaseURL: "https://user:pass@host"}},
		{"bad envd URL", E2BConfig{APIKey: "key", EnvdBaseURL: "file://host"}},
		{"timeout", E2BConfig{APIKey: "key", Timeout: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewE2BWorkspace(context.Background(), tc.cfg); err == nil {
				t.Fatal("accepted invalid configuration")
			}
		})
	}
}

func TestE2BCreateResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		wantErr, cleanup bool
		domain           string
	}{
		{"current", `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.3.0"}`, false, false, "https://sandbox.e2b.app"},
		{"custom domain", `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"1.0.0","domain":"example.test"}`, false, false, "https://49983-sb.example.test"},
		{"missing token", `{"sandboxID":"sb","envdVersion":"0.4.0"}`, true, true, ""},
		{"old envd", `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.2.9"}`, true, true, ""},
		{"missing version", `{"sandboxID":"sb","envdAccessToken":"token"}`, true, true, ""},
		{"malformed version", `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.3.0extra"}`, true, true, ""},
		{"bad domain", `{"sandboxID":"sb","envdAccessToken":"token","envdVersion":"0.3.0","domain":"evil.test/path"}`, true, true, ""},
		{"missing ID", `{"envdAccessToken":"token","envdVersion":"0.4.0"}`, true, false, ""},
		{"bad JSON", "invalid", true, false, ""},
		{"null", "null", true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "DELETE" {
					deleted = true
					w.WriteHeader(204)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body["templateID"] != "custom" {
					t.Error("custom template lost")
				}
				w.WriteHeader(201)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			ws, err := NewE2BWorkspace(context.Background(), E2BConfig{APIKey: "key", APIBaseURL: srv.URL, Template: "custom", Timeout: time.Second})
			if (err != nil) != tc.wantErr {
				t.Fatalf("create err: %v", err)
			}
			if deleted != tc.cleanup {
				t.Fatalf("cleanup = %v, want %v", deleted, tc.cleanup)
			}
			if !tc.wantErr && ws.envdURL != tc.domain {
				t.Fatalf("envd route = %q", ws.envdURL)
			}
		})
	}
}

func TestE2BCreateCleanupFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			http.Error(w, "cannot delete", 500)
			return
		}
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"sandboxID":"sb","envdVersion":"0.4.0"}`)
	}))
	defer srv.Close()
	_, err := NewE2BWorkspace(context.Background(), E2BConfig{APIKey: "key", APIBaseURL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "access token") || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("lost setup/cleanup failure: %v", err)
	}
}

func TestE2BMalformedFilesystemResponse(t *testing.T) {
	for _, body := range []string{"invalid", "null", `{"entries":false}`, `{"entries":[{}]}`, `{"entries":[{"name":"a","path":"a","type":"UNKNOWN"}]}`, `{"entries":[{"name":"a","path":"a","type":1,"size":"no"}]}`, `{"entries":[{"name":"a","path":"a","type":1,"size":-1}]}`} {
		t.Run(body, func(t *testing.T) {
			ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			if _, err := ws.ListFiles(context.Background(), "."); err == nil {
				t.Fatal("accepted malformed directory response")
			}
		})
	}
	for _, body := range []string{"invalid", `null`, `[]`, `[{}]`} {
		t.Run("upload "+body, func(t *testing.T) {
			ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			if err := ws.WriteFile(context.Background(), "a", []byte("x")); err == nil {
				t.Fatal("accepted invalid upload response")
			}
		})
	}
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) })
	entries, err := ws.ListFiles(context.Background(), ".")
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty directory: %v, %v", entries, err)
	}
}

func TestE2BStatusFailures(t *testing.T) {
	for _, status := range []int{302, 400, 401, 404, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"permission_denied","message":"denied"}`)
			})
			_, err := ws.ReadFile(context.Background(), "missing")
			var statusErr *httpx.StatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != status {
				t.Fatalf("wrong error: %v", err)
			}
			if _, err := ws.Execute(context.Background(), "x"); !errors.As(err, &statusErr) {
				t.Fatalf("wrong command error: %v", err)
			}
		})
	}
}

func TestE2BRedirectDoesNotForwardCredentials(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed credential-bearing redirect") }))
	defer target.Close()
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) })
	if _, err := ws.ReadFile(context.Background(), "a"); err == nil {
		t.Fatal("expected redirect error")
	}
}

func TestE2BCommandCancellation(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			killed := make(chan struct{})
			ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/process.Process/SendSignal" {
					close(killed)
					_, _ = io.WriteString(w, `{}`)
					return
				}
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(e2bTestFrame(0, e2bStartEvent))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			transport := http.DefaultTransport
			ws.client.Transport = e2bRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(r)
				if err == nil && r.URL.Path == "/process.Process/Start" {
					response.Body = &e2bObservedBody{ReadCloser: response.Body, threshold: len(e2bTestFrame(0, e2bStartEvent)), ready: started}
				}
				return response, err
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "timeout" {
				ws.client.Timeout = 100 * time.Millisecond
			}
			done := make(chan error, 1)
			go func() { _, err := ws.Execute(ctx, "wait"); done <- err }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("command did not start")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				if mode == "cancel" && !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation lost: %v", err)
				}
				if mode == "timeout" {
					var timeoutErr net.Error
					if !errors.As(err, &timeoutErr) || !timeoutErr.Timeout() {
						t.Fatalf("timeout lost: %v", err)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("command did not return")
			}
			select {
			case <-killed:
			case <-time.After(5 * time.Second):
				t.Fatal("unfinished process not signaled")
			}
		})
	}
}

func TestE2BConcurrentFiles(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "content") })
	done := make(chan error, 12)
	for range 12 {
		go func() { _, err := ws.ReadFile(context.Background(), "a"); done <- err }()
	}
	for range 12 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestE2BSignedURLErrorRedaction(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {})
	ws.client.Transport = e2bRoundTripFunc(func(r *http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	_, err := ws.ReadFile(context.Background(), "a &?#.bin")
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "signature") || strings.Contains(err.Error(), "v1_") {
		t.Fatalf("signed URL leaked or error lost: %v", err)
	}
}

// Signal when the consumer has read the start payload and asks for more bytes.
// Waiting only for the server's Flush races with cancellation before PID delivery.
type e2bObservedBody struct {
	io.ReadCloser
	read      int
	threshold int
	ready     chan struct{}
	notified  bool
}

func (b *e2bObservedBody) Read(p []byte) (int, error) {
	if !b.notified && b.read >= b.threshold {
		close(b.ready)
		b.notified = true
	}
	n, err := b.ReadCloser.Read(p)
	b.read += n
	return n, err
}

func TestE2BCommandContentType(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"exitCode":0}`)
	})
	if _, err := ws.Execute(context.Background(), "x"); err == nil {
		t.Fatal("accepted JSON result in place of Connect stream")
	}
}

func TestE2BCommandCleanupFailure(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/process.Process/SendSignal" {
			http.Error(w, "cleanup failed", 500)
			return
		}
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(e2bTestFrame(0, e2bStartEvent))
	})
	_, err := ws.Execute(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "incomplete command stream") || !strings.Contains(err.Error(), "terminate unfinished command") {
		t.Fatalf("lost stream or cleanup failure: %v", err)
	}
}

func TestE2BResponseLimit(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.CopyN(w, e2bZeroReader{}, e2bResponseLimit+1) })
	if _, err := ws.ReadFile(context.Background(), "large"); err == nil || !strings.Contains(err.Error(), "exceeds 32 MiB") {
		t.Fatalf("download limit: %v", err)
	}
}

type e2bZeroReader struct{}

func (e2bZeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestE2BOversizedFrame(t *testing.T) {
	ws := e2bFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		header := []byte{0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(header[1:], e2bResponseLimit+1)
		_, _ = w.Write(header)
	})
	if _, err := ws.Execute(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "frame exceeds") {
		t.Fatalf("frame limit: %v", err)
	}
}
