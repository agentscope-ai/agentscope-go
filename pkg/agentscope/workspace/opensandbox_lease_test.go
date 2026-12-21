package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func TestOpenSandboxLeaseOptions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lease       time.Duration
		interval    time.Duration
		wantTimeout any
	}{
		{"custom", 2 * time.Minute, 30 * time.Second, float64(120)},
		{"unmanaged", -1, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes" {
					t.Errorf("unexpected create request %s %s", r.Method, r.URL)
				}
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, `{"id":"created"}`)
			}))
			defer srv.Close()
			ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", Image: "ubuntu", Lease: tc.lease, RenewInterval: tc.interval})
			if err != nil {
				t.Fatal(err)
			}
			if _, present := got["timeout"]; present != (tc.wantTimeout != nil) || got["timeout"] != tc.wantTimeout || (ws.lease != nil) != (tc.wantTimeout != nil) {
				t.Fatalf("timeout=%#v lease=%+v", got["timeout"], ws.lease)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("attached workspace made request %s %s", r.Method, r.URL)
	}))
	defer srv.Close()
	for _, lease := range []time.Duration{0, -1} {
		ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: srv.URL, APIKey: "key", SandboxID: "sb", Lease: lease})
		if err != nil || ws.lease != nil {
			t.Fatalf("attached lease %v: %+v, %v", lease, ws, err)
		}
	}
}

func managedOpenSandbox(t *testing.T, renewStatus int, execd http.HandlerFunc) (*OpenSandboxWorkspace, *atomic.Int32) {
	t.Helper()
	execdSrv := httptest.NewServer(execd)
	t.Cleanup(execdSrv.Close)
	var renewals atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/renew-expiration"):
			renewals.Add(1)
			var body struct {
				ExpiresAt string `json:"expiresAt"`
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes/sb/renew-expiration" ||
				r.Header.Get("OPEN-SANDBOX-API-KEY") != "key" ||
				json.NewDecoder(r.Body).Decode(&body) != nil || body.ExpiresAt != "2026-12-18T12:01:00Z" {
				t.Errorf("wrong renewal request %s %s %q", r.Method, r.URL, body.ExpiresAt)
			}
			w.WriteHeader(renewStatus)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb/endpoints/44772":
			_, _ = fmt.Fprintf(w, `{"endpoint":%q}`, strings.TrimPrefix(execdSrv.URL, "http://"))
		default:
			t.Errorf("unexpected lifecycle request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ws := &OpenSandboxWorkspace{
		baseURL: srv.URL + "/v1", apiKey: "key", sandboxID: "sb", workDir: "/workspace",
		commandTimeout: time.Minute, client: srv.Client(),
		lease: newWorkspaceLease(time.Minute, 30*time.Second),
	}
	ws.lease.now = func() time.Time { return now }
	ws.lease.next = time.Time{}
	ws.lease.deadline = now.Add(time.Minute)
	return ws, &renewals
}

func TestOpenSandboxLeaseRenewedBeforeOperations(t *testing.T) {
	var operations atomic.Int32
	ws, renewals := managedOpenSandbox(t, http.StatusNoContent, func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		switch {
		case r.URL.Path == "/command":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"execution_complete\",\"exit_code\":0}\n\n")
		case r.URL.Path == "/files/upload":
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/files/download":
			_, _ = io.WriteString(w, "file")
		case r.URL.Path == "/directories/list":
			_, _ = io.WriteString(w, `[]`)
		case r.URL.Path == "/files" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected execd request %s %s", r.Method, r.URL)
		}
	})
	ctx := context.Background()
	calls := []func() error{
		func() error { _, err := ws.Execute(ctx, "echo hi"); return err },
		func() error { return ws.WriteFile(ctx, "a", []byte("data")) },
		func() error { _, err := ws.ReadFile(ctx, "a"); return err },
		func() error { _, err := ws.ListFiles(ctx, "."); return err },
		func() error { return ws.RemoveFile(ctx, "a") },
	}
	for i, call := range calls {
		ws.lease.next = time.Time{}
		if err := call(); err != nil {
			t.Fatalf("operation %d: %v", i, err)
		}
	}
	if renewals.Load() != int32(len(calls)) || operations.Load() != int32(len(calls)) {
		t.Fatalf("renewals=%d operations=%d", renewals.Load(), operations.Load())
	}
}

func TestOpenSandboxLeaseOperations(t *testing.T) {
	for _, status := range []int{204, 404, 410, 401, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var operations atomic.Int32
			ws, renewals := managedOpenSandbox(t, status, func(w http.ResponseWriter, r *http.Request) {
				operations.Add(1)
				_, _ = io.WriteString(w, "file")
			})
			_, err := ws.ReadFile(context.Background(), "a")
			lost := status == 404 || status == 410
			if lost && !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			if status == 401 && err == nil {
				t.Fatal("auth failure swallowed")
			}
			expectedOps := int32(1)
			if lost || status == 401 {
				expectedOps = 0
			}
			if expectedOps == 1 && err != nil {
				t.Fatal(err)
			}
			if operations.Load() != expectedOps || renewals.Load() != 1 {
				t.Fatal(operations.Load(), renewals.Load())
			}
			if lost {
				if _, err := NewToolBackend(ws).FileExists(context.Background(), "a"); !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("FileExists swallowed lease loss: %v", err)
				}
			}
		})
	}
}

func TestOpenSandboxLeaseFile404(t *testing.T) {
	ws, renewals := managedOpenSandbox(t, http.StatusNoContent, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"NOT_FOUND"}`)
	})
	for range 2 {
		ws.lease.next = time.Time{}
		_, err := ws.ReadFile(context.Background(), "missing")
		var statusErr *httpx.StatusError
		if errors.Is(err, ErrLeaseLost) || !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
			t.Fatalf("file 404 = %v", err)
		}
	}
	if renewals.Load() != 2 || ws.lease.terminal != nil {
		t.Fatalf("renewals=%d terminal=%v", renewals.Load(), ws.lease.terminal)
	}
}
