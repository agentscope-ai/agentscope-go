package lsp

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestServerRunningAfterExternalKill checks Running reflects an externally
// killed process and Shutdown then returns promptly: the waiter goroutine
// reaps the process, so Shutdown does not block on a dead server.
func TestServerRunningAfterExternalKill(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "server.pid")
	t.Setenv("GO_LSP_HELPER_PID_FILE", pidFile)
	srv := startProcessServer(t)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !srv.Running() {
		t.Fatal("Running = false after Start")
	}

	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = proc.Kill()

	deadline := time.Now().Add(10 * time.Second)
	for srv.Running() {
		if time.Now().After(deadline) {
			t.Fatal("Running stayed true after the process was killed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	done := make(chan struct{})
	go func() {
		_ = srv.Shutdown(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return promptly for a dead server")
	}
	if srv.Running() {
		t.Fatal("Running = true after Shutdown")
	}
}

// TestServerRunningPipeMock covers servers built without Start (the pipe
// mocks): Running must tolerate a nil exited channel and track the
// connection's read loop instead.
func TestServerRunningPipeMock(t *testing.T) {
	srv := startMockServer(t, nil)
	if !srv.Running() {
		t.Fatal("Running = false for a live pipe mock")
	}
	_ = srv.conn.Close()
	if srv.Running() {
		t.Fatal("Running = true after the connection closed")
	}
	var zero Server
	if zero.Running() {
		t.Fatal("Running = true for a server that never started")
	}
}
