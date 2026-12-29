package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// docTracker records the server-side view of opened documents from didOpen and
// didChange notifications. Notifications arrive on the mock's read goroutine;
// tests read the recorded state after a request completes, so guard with mu.
type docTracker struct {
	mu      sync.Mutex
	docs    map[string]string
	opens   []DidOpenTextDocumentParams
	changes []DidChangeTextDocumentParams
}

func newDocTracker() *docTracker {
	return &docTracker{docs: make(map[string]string)}
}

func (d *docTracker) notify(method string, params json.RawMessage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch method {
	case "textDocument/didOpen":
		var p DidOpenTextDocumentParams
		if err := json.Unmarshal(params, &p); err == nil {
			d.docs[p.TextDocument.URI] = p.TextDocument.Text
			d.opens = append(d.opens, p)
		}
	case "textDocument/didChange":
		var p DidChangeTextDocumentParams
		if err := json.Unmarshal(params, &p); err == nil && len(p.ContentChanges) > 0 {
			d.docs[p.TextDocument.URI] = p.ContentChanges[0].Text
			d.changes = append(d.changes, p)
		}
	}
}

func (d *docTracker) text(uri string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.docs[uri]
}

func (d *docTracker) textEndingIn(suffix string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for uri, text := range d.docs {
		if strings.HasSuffix(uri, suffix) {
			return text
		}
	}
	return ""
}

// flushMock waits until the mock has processed every notification written so
// far: any response (even method-not-found) proves the prior pipe messages
// were handled, since the mock reads them in order.
func flushMock(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := srv.conn.Call(ctx, "mock/flush", nil, nil)
	var rpcErr *ResponseError
	if err != nil && !errors.As(err, &rpcErr) {
		t.Fatalf("flush: %v", err)
	}
}

// TestDiagnosticsReflectOnDiskEdit is the regression for stale diagnostics:
// the mock server computes diagnostics from the document text it last received
// via didOpen/didChange, so a second Diagnostics call after an on-disk fix must
// observe the new content (didChange), not the version sent at didOpen.
func TestDiagnosticsReflectOnDiskEdit(t *testing.T) {
	tracker := newDocTracker()
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/diagnostic": func(_ int, params json.RawMessage) any {
			var p struct {
				TextDocument TextDocumentIdentifier `json:"textDocument"`
			}
			_ = json.Unmarshal(params, &p)
			report := DocumentDiagnosticReport{Kind: "full"}
			if strings.Contains(tracker.text(p.TextDocument.URI), "BROKEN") {
				report.Items = []Diagnostic{{
					Range:    Range{Start: Position{Line: 1, Character: 8}},
					Severity: SeverityError,
					Message:  "undefined: BROKEN",
				}}
			}
			return report
		},
	}
	srv := startMockServerNotify(t, handlers, tracker.notify)
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("package main\nvar x = BROKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	diags, err := srv.Diagnostics(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].Message != "undefined: BROKEN" {
		t.Fatalf("expected broken-content diagnostic, got %+v", diags)
	}

	fixed := "package main\nvar x = 1\n"
	if err := os.WriteFile(f, []byte(fixed), 0o644); err != nil {
		t.Fatal(err)
	}
	diags, err = srv.Diagnostics(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("diagnostics stale after on-disk fix: %+v", diags)
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.changes) != 1 {
		t.Fatalf("expected 1 didChange after the fix, got %d", len(tracker.changes))
	}
	change := tracker.changes[0]
	if change.TextDocument.Version != 2 {
		t.Fatalf("didChange version = %d, want 2", change.TextDocument.Version)
	}
	if change.ContentChanges[0].Text != fixed {
		t.Fatalf("didChange text = %q, want %q", change.ContentChanges[0].Text, fixed)
	}
	if change.ContentChanges[0].Range != nil {
		t.Fatalf("didChange must be full-text sync, got range %+v", change.ContentChanges[0].Range)
	}
}

// TestEnsureOpenResyncVersions checks the didOpen/didChange sequence: open at
// version 1, no notification when content is unchanged, then monotonically
// increasing versions for successive on-disk edits.
func TestEnsureOpenResyncVersions(t *testing.T) {
	tracker := newDocTracker()
	srv := startMockServerNotify(t, nil, tracker.notify)
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	for i, content := range []string{"v2\n", "v3\n"} {
		if err := os.WriteFile(f, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := srv.EnsureOpen(ctx, f); err != nil {
			t.Fatal(err)
		}
		flushMock(t, srv)
		wantVersion := i + 2
		tracker.mu.Lock()
		if len(tracker.changes) != i+1 {
			tracker.mu.Unlock()
			t.Fatalf("after edit %d: %d didChange notifications, want %d", i+1, len(tracker.changes), i+1)
		}
		got := tracker.changes[i]
		tracker.mu.Unlock()
		if got.TextDocument.Version != wantVersion || got.ContentChanges[0].Text != content {
			t.Fatalf("didChange %d = version %d text %q, want version %d text %q", i+1, got.TextDocument.Version, got.ContentChanges[0].Text, wantVersion, content)
		}
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.opens) != 1 {
		t.Fatalf("didOpen sent %d times, want 1", len(tracker.opens))
	}
	if tracker.opens[0].TextDocument.Version != 1 || tracker.opens[0].TextDocument.Text != "v1\n" {
		t.Fatalf("didOpen = %+v, want version 1 text v1", tracker.opens[0].TextDocument)
	}
	if tracker.opens[0].TextDocument.URI != fileURI(f) {
		t.Fatalf("didOpen URI = %q, want %q", tracker.opens[0].TextDocument.URI, fileURI(f))
	}
}

// TestEnsureOpenMissingFileThenCreate verifies a failed first open is retryable:
// the read error must not mark the document as opened without a didOpen.
func TestEnsureOpenMissingFileThenCreate(t *testing.T) {
	tracker := newDocTracker()
	srv := startMockServerNotify(t, nil, tracker.notify)
	f := filepath.Join(srv.cfg.RootDir, "late.go")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.EnsureOpen(ctx, f); err == nil {
		t.Fatal("expected error for missing file")
	}
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.opens) != 1 {
		t.Fatalf("didOpen sent %d times after retry, want 1", len(tracker.opens))
	}
}

// TestDiagnosticsCrossFileResync covers the reviewer's cross-file case:
// util.go was opened earlier, then fixed on disk; touching only main.go must
// still resync util.go so main.go's diagnostics stop reporting the old error.
func TestDiagnosticsCrossFileResync(t *testing.T) {
	tracker := newDocTracker()
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/diagnostic": func(_ int, params json.RawMessage) any {
			var p struct {
				TextDocument TextDocumentIdentifier `json:"textDocument"`
			}
			_ = json.Unmarshal(params, &p)
			report := DocumentDiagnosticReport{Kind: "full"}
			if strings.HasSuffix(p.TextDocument.URI, "main.go") && strings.Contains(tracker.textEndingIn("util.go"), "BROKEN") {
				report.Items = []Diagnostic{{Severity: SeverityError, Message: "undefined: BROKEN (from util.go)"}}
			}
			return report
		},
	}
	srv := startMockServerNotify(t, handlers, tracker.notify)
	util := filepath.Join(srv.cfg.RootDir, "util.go")
	main := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(util, []byte("package main\nvar U = BROKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main, []byte("package main\nvar M = U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := srv.Diagnostics(ctx, util); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Diagnostics(ctx, main); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(util, []byte("package main\nvar U = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags, err := srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("main.go diagnostics stale after util.go fix: %+v", diags)
	}
}

// TestEnsureOpenSyncNoneServer verifies a server advertising
// TextDocumentSyncKind.None receives no didChange; local bookkeeping still
// advances so unchanged content is not reprocessed.
func TestEnsureOpenSyncNoneServer(t *testing.T) {
	tracker := newDocTracker()
	srv := startMockServerNotify(t, nil, tracker.notify)
	srv.syncNone = true
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.changes) != 0 {
		t.Fatalf("syncNone server received %d didChange notifications", len(tracker.changes))
	}
	if len(tracker.opens) != 1 {
		t.Fatalf("didOpen count = %d, want 1", len(tracker.opens))
	}
}

func TestSyncKindNone(t *testing.T) {
	cases := []struct {
		value any
		want  bool
	}{
		{nil, false},
		{float64(0), true},
		{float64(1), false},
		{float64(2), false},
		{map[string]any{"openClose": true, "change": float64(0)}, true},
		{map[string]any{"openClose": true, "change": float64(2)}, false},
		{map[string]any{"openClose": true}, false},
		{"unknown", false},
	}
	for _, tc := range cases {
		if got := syncKindNone(tc.value); got != tc.want {
			t.Errorf("syncKindNone(%v) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// TestEnsureOpenConcurrentResync exercises concurrent operations on one file
// while it changes on disk: versions must strictly increase and the race
// detector must stay clean.
func TestEnsureOpenConcurrentResync(t *testing.T) {
	tracker := newDocTracker()
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/diagnostic": func(int, json.RawMessage) any {
			return DocumentDiagnosticReport{Kind: "full"}
		},
	}
	srv := startMockServerNotify(t, handlers, tracker.notify)
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("gen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := srv.Diagnostics(ctx, f); err != nil {
					t.Errorf("Diagnostics: %v", err)
					return
				}
			}
		}()
	}
	for gen := 1; gen <= 10; gen++ {
		if err := os.WriteFile(f, []byte(fmt.Sprintf("gen %d\n", gen)), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	wg.Wait()

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	prev := 1
	for _, change := range tracker.changes {
		if change.TextDocument.Version <= prev {
			t.Fatalf("didChange versions not strictly increasing: %d after %d", change.TextDocument.Version, prev)
		}
		prev = change.TextDocument.Version
	}
	if len(tracker.changes) == 0 {
		t.Fatal("expected at least one didChange across concurrent edits")
	}
}
