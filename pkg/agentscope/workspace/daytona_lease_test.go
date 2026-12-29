package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func newDaytonaLeaseLookupServer(t *testing.T, sandbox map[string]any, lifecycle func(http.ResponseWriter, *http.Request)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testDaytonaAPIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandbox/ws-1":
			body := maps.Clone(sandbox)
			if body == nil {
				body = make(map[string]any)
			}
			body["id"] = "sbx_123"
			if _, ok := body["toolboxProxyUrl"]; !ok {
				body["toolboxProxyUrl"] = srv.URL + "/toolbox"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(body)
		case r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/sandbox/sbx_123/autostop/") ||
			strings.HasPrefix(r.URL.Path, "/sandbox/sbx_123/ttl/")):
			if lifecycle != nil {
				lifecycle(w, r)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func managedDaytona(t *testing.T, renewStatus int, toolbox http.HandlerFunc) (*DaytonaWorkspace, *atomic.Int32) {
	t.Helper()
	var renewals atomic.Int32
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandbox/sb/ttl/2":
			renewals.Add(1)
			if r.Header.Get("Authorization") != "Bearer key" {
				t.Errorf("renewal Authorization = %q", r.Header.Get("Authorization"))
			}
			if renewStatus < 200 || renewStatus >= 300 {
				http.Error(w, "renewal failure", renewStatus)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/toolbox/sb/"):
			if toolbox == nil {
				http.NotFound(w, r)
				return
			}
			toolbox(w, r)
		default:
			t.Errorf("unexpected lifecycle request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	ws := &DaytonaWorkspace{
		baseURL:        srv.URL,
		apiKey:         "key",
		sandboxID:      "sb",
		toolboxURL:     srv.URL + "/toolbox/sb",
		commandTimeout: time.Minute,
		httpClient:     srv.Client(),
		lease:          newWorkspaceLease(2*time.Minute, time.Minute),
		ttlDeadline:    now.Add(time.Minute),
	}
	ws.lease.now = func() time.Time { return now }
	ws.lease.next = time.Time{}
	ws.lease.deadline = now.Add(2 * time.Minute)
	return ws, &renewals
}

func daytonaToolbox(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/toolbox/sb/process/execute":
		_, _ = io.WriteString(w, `{"result":"ok","exitCode":0}`)
	case r.Method == http.MethodPost && r.URL.Path == "/toolbox/sb/files/upload-v2":
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodGet && r.URL.Path == "/toolbox/sb/files/download":
		_, _ = io.WriteString(w, "file")
	case r.Method == http.MethodGet && r.URL.Path == "/toolbox/sb/files":
		_, _ = io.WriteString(w, `[]`)
	case r.Method == http.MethodDelete && r.URL.Path == "/toolbox/sb/files":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func TestDaytonaLeaseConfigValidation(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer srv.Close()

	tests := []struct {
		name     string
		lease    time.Duration
		interval time.Duration
	}{
		{name: "below -1", lease: -2 * time.Minute},
		{name: "interval without active lease", lease: 0, interval: time.Minute},
		{name: "interval with disabled lease", lease: -1, interval: time.Minute},
		{name: "lease too short", lease: time.Minute},
		{name: "lease not whole minutes", lease: 90 * time.Second},
		{name: "interval below provider unit", lease: 2 * time.Minute, interval: 30 * time.Second},
		{name: "interval equals lease", lease: 2 * time.Minute, interval: 2 * time.Minute},
		{name: "interval above lease", lease: 2 * time.Minute, interval: 3 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := requests.Load()
			_, err := NewDaytonaWorkspace(DaytonaConfig{
				BaseURL:       srv.URL,
				APIKey:        testDaytonaAPIKey,
				WorkspaceID:   "ws-1",
				Lease:         tc.lease,
				RenewInterval: tc.interval,
			})
			if err == nil {
				t.Fatal("expected lease configuration error")
			}
			if requests.Load() != before {
				t.Fatal("lease validation made a network request")
			}
		})
	}
}

func TestDaytonaLeaseIntervals(t *testing.T) {
	srv := newDaytonaLeaseLookupServer(t, nil, nil)
	tests := []struct {
		name         string
		lease        time.Duration
		interval     time.Duration
		wantInterval time.Duration
	}{
		{name: "default", lease: 4 * time.Minute, wantInterval: 2 * time.Minute},
		{name: "explicit", lease: 4 * time.Minute, interval: 90 * time.Second, wantInterval: 90 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, err := NewDaytonaWorkspace(DaytonaConfig{
				BaseURL:       srv.URL,
				APIKey:        testDaytonaAPIKey,
				WorkspaceID:   "ws-1",
				Lease:         tc.lease,
				RenewInterval: tc.interval,
			})
			if err != nil {
				t.Fatal(err)
			}
			if ws.lease.duration != tc.lease || ws.lease.interval != tc.wantInterval {
				t.Fatalf("lease = %+v", ws.lease)
			}
		})
	}
}

func TestDaytonaLeaseAutoStop(t *testing.T) {
	tests := []struct {
		name        string
		sandbox     map[string]any
		lease       time.Duration
		wantCalls   []string
		wantManaged bool
	}{
		{
			name:        "raise finite interval below lease",
			sandbox:     map[string]any{"autoStopInterval": 15},
			lease:       30 * time.Minute,
			wantCalls:   []string{"POST /sandbox/sbx_123/autostop/30"},
			wantManaged: true,
		},
		{
			name:        "fractional finite interval below lease",
			sandbox:     map[string]any{"autoStopInterval": 29.5},
			lease:       30 * time.Minute,
			wantCalls:   []string{"POST /sandbox/sbx_123/autostop/30"},
			wantManaged: true,
		},
		{
			name:        "disabled auto-stop is infinite",
			sandbox:     map[string]any{"autoStopInterval": 0},
			lease:       30 * time.Minute,
			wantManaged: true,
		},
		{
			name:        "auto-pause workspace is left alone",
			sandbox:     map[string]any{"autoStopInterval": 15, "autoPauseInterval": 60},
			lease:       30 * time.Minute,
			wantManaged: true,
		},
		{
			name:        "interval above lease is not lowered",
			sandbox:     map[string]any{"autoStopInterval": 45},
			lease:       30 * time.Minute,
			wantManaged: true,
		},
		{
			name:        "interval equal to lease is left alone",
			sandbox:     map[string]any{"autoStopInterval": 30},
			lease:       30 * time.Minute,
			wantManaged: true,
		},
		{
			name:        "lease zero is unmanaged",
			sandbox:     map[string]any{"autoStopInterval": 15},
			lease:       0,
			wantManaged: false,
		},
		{
			name:        "lease -1 is unmanaged",
			sandbox:     map[string]any{"autoStopInterval": 15},
			lease:       -1,
			wantManaged: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := newDaytonaLeaseLookupServer(t, tc.sandbox, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				_, _ = w.Write([]byte(`{}`))
			})
			ws, err := NewDaytonaWorkspace(DaytonaConfig{
				BaseURL:     srv.URL,
				APIKey:      testDaytonaAPIKey,
				WorkspaceID: "ws-1",
				Lease:       tc.lease,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("lifecycle calls = %v, want %v", calls, tc.wantCalls)
			}
			if (ws.lease != nil) != tc.wantManaged {
				t.Fatalf("lease = %+v, want managed=%v", ws.lease, tc.wantManaged)
			}
		})
	}
}

func TestDaytonaLeaseAutoStopFailure(t *testing.T) {
	srv := newDaytonaLeaseLookupServer(t, map[string]any{"autoStopInterval": 15}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rejected", http.StatusInternalServerError)
	})
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      testDaytonaAPIKey,
		WorkspaceID: "ws-1",
		Lease:       30 * time.Minute,
	})
	if err == nil || !strings.Contains(err.Error(), "auto-stop") {
		t.Fatalf("auto-stop failure = %v", err)
	}
}

func TestDaytonaLeaseReadsTTL(t *testing.T) {
	expires := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	var calls []string
	srv := newDaytonaLeaseLookupServer(t, map[string]any{
		"autoDestroyAt": expires.Format(time.RFC3339),
	}, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	})
	ws, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      testDaytonaAPIKey,
		WorkspaceID: "ws-1",
		Lease:       30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ws.ttlDeadline.Equal(expires) {
		t.Fatalf("ttlDeadline = %v, want %v", ws.ttlDeadline, expires)
	}
	if len(calls) != 0 {
		t.Fatalf("constructor lifecycle calls = %v, want none", calls)
	}
}

func TestDaytonaLeaseInvalidTTL(t *testing.T) {
	var calls []string
	srv := newDaytonaLeaseLookupServer(t, map[string]any{"autoDestroyAt": "not-a-time"}, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	})
	_, err := NewDaytonaWorkspace(DaytonaConfig{
		BaseURL:     srv.URL,
		APIKey:      testDaytonaAPIKey,
		WorkspaceID: "ws-1",
		Lease:       30 * time.Minute,
	})
	if err == nil || !strings.Contains(err.Error(), "autoDestroyAt") {
		t.Fatalf("invalid TTL error = %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("invalid TTL made lifecycle calls: %v", calls)
	}
}

func TestDaytonaLeaseRenewedBeforeOperations(t *testing.T) {
	var operations atomic.Int32
	ws, renewals := managedDaytona(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		daytonaToolbox(w, r)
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
		ws.ttlDeadline = ws.lease.now().Add(time.Minute)
		if err := call(); err != nil {
			t.Fatalf("operation %d: %v", i, err)
		}
	}
	if renewals.Load() != int32(len(calls)) || operations.Load() != int32(len(calls)) {
		t.Fatalf("renewals=%d operations=%d", renewals.Load(), operations.Load())
	}
}

func TestDaytonaLeaseOperations(t *testing.T) {
	for _, status := range []int{
		http.StatusOK,
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusGone,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var operations atomic.Int32
			ws, renewals := managedDaytona(t, status, func(w http.ResponseWriter, r *http.Request) {
				operations.Add(1)
				_, _ = io.WriteString(w, "file")
			})
			_, err := ws.ReadFile(context.Background(), "a")
			lost := status == http.StatusNotFound || status == http.StatusGone
			terminal := status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden
			if lost && !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			if terminal && (err == nil || errors.Is(err, ErrLeaseLost)) {
				t.Fatalf("terminal error = %v", err)
			}
			expectedOps := int32(1)
			if lost || terminal {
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
				if renewals.Load() != 1 {
					t.Fatalf("FileExists renewed after loss: %d", renewals.Load())
				}
			}
		})
	}
}

func TestDaytonaLeaseFile404(t *testing.T) {
	ws, renewals := managedDaytona(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{}`)
	})
	for range 2 {
		ws.lease.next = time.Time{}
		ws.ttlDeadline = ws.lease.now().Add(time.Minute)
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

func TestDaytonaLeaseOnlyExtendsTTL(t *testing.T) {
	var operations atomic.Int32
	ws, renewals := managedDaytona(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "file")
	})
	now := ws.lease.now()

	ws.ttlDeadline = now.Add(time.Hour)
	ws.lease.next = time.Time{}
	if _, err := ws.ReadFile(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if renewals.Load() != 0 {
		t.Fatalf("short renewal count = %d, want 0", renewals.Load())
	}

	ws.ttlDeadline = now.Add(time.Minute)
	ws.lease.next = time.Time{}
	if _, err := ws.ReadFile(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if renewals.Load() != 1 {
		t.Fatalf("renewal count = %d, want 1", renewals.Load())
	}
	if !ws.ttlDeadline.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("ttlDeadline = %v, want %v", ws.ttlDeadline, now.Add(2*time.Minute))
	}
	if operations.Load() != 2 {
		t.Fatalf("operations = %d, want 2", operations.Load())
	}
}

func TestDaytonaLeaseWithoutTTL(t *testing.T) {
	var operations atomic.Int32
	ws, renewals := managedDaytona(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "file")
	})
	ws.ttlDeadline = time.Time{}
	ws.lease.next = time.Time{}
	if _, err := ws.ReadFile(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if renewals.Load() != 0 || operations.Load() != 1 {
		t.Fatalf("renewals=%d operations=%d", renewals.Load(), operations.Load())
	}
}

func TestDaytonaLeaseConcurrentOperationsRenewOnce(t *testing.T) {
	var operations atomic.Int32
	ws, renewals := managedDaytona(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "file")
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := ws.ReadFile(context.Background(), "a"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if renewals.Load() != 1 || operations.Load() != 8 {
		t.Fatalf("renewals=%d operations=%d", renewals.Load(), operations.Load())
	}
}
