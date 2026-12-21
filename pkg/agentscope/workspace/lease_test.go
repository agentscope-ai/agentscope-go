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
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func TestLeaseScheduling(t *testing.T) {
	now := time.Now()
	l := newWorkspaceLease(time.Minute, 30*time.Second)
	l.now = func() time.Time { return now }
	l.next = now.Add(30 * time.Second)
	calls := 0
	renew := func(context.Context) error { calls++; return nil }
	if err := l.prepare(context.Background(), renew); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("renewed early")
	}
	now = now.Add(30 * time.Second)
	if err := l.prepare(context.Background(), renew); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("did not renew at boundary")
	}
}
func TestLeaseLoss(t *testing.T) {
	l := newWorkspaceLease(time.Minute, 30*time.Second)
	l.next = time.Time{}
	err := l.prepare(context.Background(), func(context.Context) error { return &httpx.StatusError{StatusCode: 404} })
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("lost lease: %v", err)
	}
	if err := l.prepare(context.Background(), func(context.Context) error { t.Fatal("retried lost lease"); return nil }); !errors.Is(err, ErrLeaseLost) {
		t.Fatal(err)
	}
}

func TestLeaseFailurePolicy(t *testing.T) {
	for _, code := range []int{400, 401, 403, 410, 408, 409, 429, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			now := time.Now()
			l := newWorkspaceLease(time.Minute, 30*time.Second)
			l.now = func() time.Time { return now }
			l.next = now
			calls := 0
			renew := func(context.Context) error { calls++; return &httpx.StatusError{StatusCode: code} }
			err := l.prepare(context.Background(), renew)
			terminal := code == 400 || code == 401 || code == 403 || code == 410
			if (err != nil) != terminal {
				t.Fatalf("status %d: %v", code, err)
			}
			if err := l.prepare(context.Background(), renew); (err != nil) != terminal {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatal("renewal storm")
			}
			if !terminal {
				now = now.Add(5 * time.Second)
				_ = l.prepare(context.Background(), renew)
				if calls != 2 {
					t.Fatal("retry not scheduled")
				}
			}
		})
	}
}
func TestLeaseCancellationAndConcurrency(t *testing.T) {
	l := newWorkspaceLease(time.Minute, 30*time.Second)
	l.next = time.Time{}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- l.prepare(context.Background(), func(context.Context) error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.prepare(ctx, func(context.Context) error { t.Error("canceled waiter renewed"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := l.prepare(context.Background(), func(context.Context) error { t.Error("duplicate renewal"); return nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	l.next = time.Time{}
	before := l.next
	if err := l.prepare(context.Background(), func(context.Context) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if l.next != before {
		t.Fatal("cancellation changed schedule")
	}
}
func TestLeaseConfigValidation(t *testing.T) {
	for _, tc := range []struct{ lease, interval time.Duration }{{-2, 0}, {-1, time.Second}, {time.Second, 0}, {2500 * time.Millisecond, 0}, {time.Minute, time.Minute}, {time.Minute, -1}} {
		if _, _, err := leaseConfig("test", tc.lease, tc.interval); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
	if lease, interval, err := leaseConfig("test", 0, 0); err != nil || lease != 30*time.Minute || interval != 15*time.Minute {
		t.Fatal(lease, interval, err)
	}
	if lease, _, err := leaseConfig("test", -1, 0); err != nil || lease != 0 {
		t.Fatal(lease, err)
	}
}
func TestE2BLeaseOperations(t *testing.T) {
	for _, status := range []int{204, 404, 410, 401, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			renewals, operations := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/timeout") {
					renewals++
					if r.Method != "POST" || r.Header.Get("X-API-Key") != "key" {
						t.Error("wrong renewal request")
					}
					var body struct{ Timeout int }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Timeout != 60 {
						t.Error("wrong duration")
					}
					w.WriteHeader(status)
					return
				}
				operations++
				_, _ = io.WriteString(w, "file")
			}))
			defer srv.Close()
			ws := &E2BWorkspace{apiKey: "key", apiURL: srv.URL, envdURL: srv.URL, sandboxID: "sb", client: srv.Client(), lease: newWorkspaceLease(time.Minute, 30*time.Second)}
			ws.lease.next = time.Time{}
			_, err := ws.ReadFile(context.Background(), "a")
			lost := status == 404 || status == 410
			if lost && !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			if status == 401 && err == nil {
				t.Fatal("auth failure swallowed")
			}
			expectedOps := 1
			if lost || status == 401 {
				expectedOps = 0
			}
			if operations != expectedOps || renewals != 1 {
				t.Fatal(operations, renewals)
			}
			if lost {
				if _, err := NewToolBackend(ws).FileExists(context.Background(), "a"); !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("FileExists swallowed lease loss: %v", err)
				}
			}
		})
	}
}
