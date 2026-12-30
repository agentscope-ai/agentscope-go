package lsp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// watchedTracker records workspace/didChangeWatchedFiles batches and
// textDocument/didClose notifications seen by the mock server.
type watchedTracker struct {
	mu      sync.Mutex
	batches []DidChangeWatchedFilesParams
	closes  []DidCloseTextDocumentParams
}

func (w *watchedTracker) notify(method string, params json.RawMessage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch method {
	case "workspace/didChangeWatchedFiles":
		var p DidChangeWatchedFilesParams
		if err := json.Unmarshal(params, &p); err == nil {
			w.batches = append(w.batches, p)
		}
	case "textDocument/didClose":
		var p DidCloseTextDocumentParams
		if err := json.Unmarshal(params, &p); err == nil {
			w.closes = append(w.closes, p)
		}
	}
}

func TestNotifyFilesChangedEvents(t *testing.T) {
	tracker := &watchedTracker{}
	srv := startMockServerNotify(t, nil, tracker.notify)
	existing := filepath.Join(srv.cfg.RootDir, "util.go")
	if err := os.WriteFile(existing, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(srv.cfg.RootDir, "gone.go")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.NotifyFilesChanged(ctx, []string{existing, missing}); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.batches) != 1 {
		t.Fatalf("watched-files batches = %d, want 1", len(tracker.batches))
	}
	want := []FileEvent{
		{URI: fileURI(existing), Type: FileChanged},
		{URI: fileURI(missing), Type: FileDeleted},
	}
	changes := tracker.batches[0].Changes
	if len(changes) != len(want) {
		t.Fatalf("events = %+v, want %+v", changes, want)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Errorf("event[%d] = %+v, want %+v", i, changes[i], want[i])
		}
	}
	if len(tracker.closes) != 0 {
		t.Fatalf("didClose sent for never-opened files: %+v", tracker.closes)
	}
}

func TestNotifyFilesChangedEmpty(t *testing.T) {
	tracker := &watchedTracker{}
	srv := startMockServerNotify(t, nil, tracker.notify)
	if err := srv.NotifyFilesChanged(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.batches) != 0 {
		t.Fatalf("empty hint sent %d batches", len(tracker.batches))
	}
}

// TestNotifyFilesChangedClosesDeletedOpenDocument checks the deletion
// reconciliation: a deleted file that was opened through EnsureOpen is closed
// and forgotten, and recreating it re-opens at version 1 instead of sending
// didChange for a document the server may consider closed.
func TestNotifyFilesChangedClosesDeletedOpenDocument(t *testing.T) {
	docs := newDocTracker()
	watched := &watchedTracker{}
	sink := func(method string, params json.RawMessage) {
		docs.notify(method, params)
		watched.notify(method, params)
	}
	srv := startMockServerNotify(t, nil, sink)
	f := filepath.Join(srv.cfg.RootDir, "util.go")
	if err := os.WriteFile(f, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if err := srv.NotifyFilesChanged(ctx, []string{f}); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)

	watched.mu.Lock()
	if len(watched.closes) != 1 || watched.closes[0].TextDocument.URI != fileURI(f) {
		t.Fatalf("didClose = %+v, want one close for %s", watched.closes, fileURI(f))
	}
	if len(watched.batches) != 1 || len(watched.batches[0].Changes) != 1 ||
		watched.batches[0].Changes[0] != (FileEvent{URI: fileURI(f), Type: FileDeleted}) {
		t.Fatalf("watched batches = %+v, want one Deleted event for %s", watched.batches, fileURI(f))
	}
	watched.mu.Unlock()

	srv.mu.Lock()
	_, stillOpen := srv.opened[fileURI(f)]
	srv.mu.Unlock()
	if stillOpen {
		t.Fatal("deleted document still tracked as open")
	}

	if err := os.WriteFile(f, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureOpen(ctx, f); err != nil {
		t.Fatal(err)
	}
	flushMock(t, srv)

	docs.mu.Lock()
	defer docs.mu.Unlock()
	if len(docs.opens) != 2 {
		t.Fatalf("didOpen count = %d, want 2 (recreate re-opens)", len(docs.opens))
	}
	if docs.opens[1].TextDocument.Version != 1 || docs.opens[1].TextDocument.Text != "v2\n" {
		t.Fatalf("recreate didOpen = %+v, want version 1 with new content", docs.opens[1])
	}
	if len(docs.changes) != 0 {
		t.Fatalf("didChange sent for a recreated document: %+v", docs.changes)
	}
}

// watchedDiagnosticMock builds a mock that caches util.go content like gopls
// does for files the client never opened: the cache loads lazily on the first
// diagnostic request and refreshes only on workspace/didChangeWatchedFiles.
// All cache state lives on the mock's read goroutine.
func watchedDiagnosticMock(t *testing.T) *Server {
	t.Helper()
	utilCache := ""
	loaded := false
	refresh := func(path string) {
		content, err := os.ReadFile(path)
		if err != nil {
			utilCache = ""
			return
		}
		utilCache = string(content)
	}
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/diagnostic": func(_ int, params json.RawMessage) any {
			var p struct {
				TextDocument TextDocumentIdentifier `json:"textDocument"`
			}
			_ = json.Unmarshal(params, &p)
			if !loaded {
				refresh(filepath.Join(filepath.Dir(uriToFile(p.TextDocument.URI)), "util.go"))
				loaded = true
			}
			report := DocumentDiagnosticReport{Kind: "full"}
			if strings.Contains(utilCache, "BROKEN") {
				report.Items = []Diagnostic{{Severity: SeverityError, Message: "undefined: BROKEN (from util.go)"}}
			}
			return report
		},
	}
	notify := func(method string, params json.RawMessage) {
		if method != "workspace/didChangeWatchedFiles" {
			return
		}
		var p DidChangeWatchedFilesParams
		if json.Unmarshal(params, &p) != nil {
			return
		}
		for _, event := range p.Changes {
			refresh(uriToFile(event.URI))
		}
	}
	return startMockServerNotify(t, handlers, notify)
}

// TestDiagnosticsWatchedNeverOpenedFile is the lsp-level regression for the
// reviewer's stale-results case: util.go is never opened through the client,
// so an on-disk fix only reaches main.go's diagnostics after
// NotifyFilesChanged tells the server to re-read it.
func TestDiagnosticsWatchedNeverOpenedFile(t *testing.T) {
	srv := watchedDiagnosticMock(t)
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

	diags, err := srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 {
		t.Fatalf("initial diagnostics = %+v, want the BROKEN error", diags)
	}

	if err := os.WriteFile(util, []byte("package main\nvar U = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags, err = srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 {
		t.Fatalf("mock refreshed without a notification; diagnostics = %+v", diags)
	}

	if err := srv.NotifyFilesChanged(ctx, []string{util}); err != nil {
		t.Fatal(err)
	}
	diags, err = srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("diagnostics stale after NotifyFilesChanged: %+v", diags)
	}
}

// TestDiagnosticsWatchedCreatedFile covers a file created on disk after the
// server loaded its workspace: the Created/Changed notification is what makes
// the server see it.
func TestDiagnosticsWatchedCreatedFile(t *testing.T) {
	srv := watchedDiagnosticMock(t)
	util := filepath.Join(srv.cfg.RootDir, "util.go")
	main := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(main, []byte("package main\nvar M = U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	diags, err := srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("initial diagnostics = %+v, want clean", diags)
	}

	if err := os.WriteFile(util, []byte("package main\nvar U = BROKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags, err = srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("mock saw the created file without a notification: %+v", diags)
	}

	if err := srv.NotifyFilesChanged(ctx, []string{util}); err != nil {
		t.Fatal(err)
	}
	diags, err = srv.Diagnostics(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 {
		t.Fatalf("created file not picked up after NotifyFilesChanged: %+v", diags)
	}
}

// TestInitializeParamsDeclareWatchedFiles checks the client declares
// watched-file support so servers accept the notifications without dynamic
// registration.
func TestInitializeParamsDeclareWatchedFiles(t *testing.T) {
	data, err := json.Marshal(InitializeParams{})
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Capabilities struct {
			Workspace struct {
				DidChangeWatchedFiles *struct {
					DynamicRegistration bool `json:"dynamicRegistration"`
				} `json:"didChangeWatchedFiles"`
			} `json:"workspace"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	capability := parsed.Capabilities.Workspace.DidChangeWatchedFiles
	if capability == nil {
		t.Fatalf("initialize params lack workspace.didChangeWatchedFiles: %s", data)
	}
	if capability.DynamicRegistration {
		t.Fatal("dynamicRegistration must be false: the client cannot answer client/registerCapability")
	}
}
