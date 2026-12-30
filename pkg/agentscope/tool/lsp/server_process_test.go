package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHelperLSPProcessServer is a minimal fake LSP server subprocess for
// process-lifecycle tests. It is a no-op unless GO_WANT_HELPER_LSP_PROCESS=1.
// When GO_LSP_HELPER_PID_FILE is set it writes its PID there so tests can
// kill it.
func TestHelperLSPProcessServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_PROCESS") != "1" {
		return
	}
	if pidFile := os.Getenv("GO_LSP_HELPER_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		body, err := readRawMessage(reader)
		if err != nil {
			os.Exit(0)
		}
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &req) != nil {
			continue
		}
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/diagnostic":
			result = map[string]any{"kind": "full"}
		default:
			result = map[string]any{}
		}
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
		_ = writeMessage(os.Stdout, data)
	}
}

func startProcessServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("GO_WANT_HELPER_LSP_PROCESS", "1")
	srv := NewServer(ServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperLSPProcessServer"},
		RootDir: t.TempDir(),
	})
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv
}

// TestServerSurvivesStartContextCancellation is the regression for the server
// dying with its starting call's context (e.g. a per-reply HTTP context):
// canceling that context after Start must not kill the process.
func TestServerSurvivesStartContextCancellation(t *testing.T) {
	srv := startProcessServer(t)
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	if err := srv.Start(startCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancelStart()
	// Give any context-linked kill time to land (the pre-fix behavior).
	time.Sleep(250 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := srv.Diagnostics(ctx, f); err != nil {
		t.Fatalf("server died with its starting context: %v", err)
	}
}

// TestHelperLSPWedgedServer fails the initialize handshake and then ignores
// stdin EOF (it never exits on its own), simulating a wedged or non-compliant
// server. No-op unless GO_WANT_HELPER_LSP_WEDGED=1.
func TestHelperLSPWedgedServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LSP_WEDGED") != "1" {
		return
	}
	if pidFile := os.Getenv("GO_LSP_HELPER_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		body, err := readRawMessage(reader)
		if err != nil {
			for {
				time.Sleep(time.Hour)
			}
		}
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &req) != nil || req.ID == nil {
			continue
		}
		if req.Method == "initialize" {
			data, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"error":   map[string]any{"code": -32002, "message": "not ready"},
			})
			_ = writeMessage(os.Stdout, data)
		}
	}
}

// TestStartHandshakeFailureKillsWedgedServer checks the handshake-failure
// cleanup kills a server that does not exit on stdin EOF: Start must return
// an error promptly and the process must be reaped, instead of hanging in the
// connection close while holding the server lock.
func TestStartHandshakeFailureKillsWedgedServer(t *testing.T) {
	t.Setenv("GO_WANT_HELPER_LSP_WEDGED", "1")
	pidFile := filepath.Join(t.TempDir(), "server.pid")
	t.Setenv("GO_LSP_HELPER_PID_FILE", pidFile)
	srv := NewServer(ServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperLSPWedgedServer"},
		RootDir: t.TempDir(),
	})
	t.Cleanup(func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			return
		}
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Kill()
		}
	})

	done := make(chan error, 1)
	go func() { done <- srv.Start(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Start must fail when initialize fails")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start hung on handshake failure with a server that ignores stdin EOF")
	}

	select {
	case <-srv.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("wedged server process was not killed and reaped")
	}
}
