//go:build !windows

package procgroup

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestConfigureSetsGroupCancelAndDelay(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "true")
	Configure(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatal("Configure must set Setpgid")
	}
	if cmd.Cancel == nil {
		t.Fatal("Configure must set Cancel")
	}
	if cmd.WaitDelay != 5*time.Second {
		t.Fatalf("WaitDelay = %v, want 5s", cmd.WaitDelay)
	}
}

func TestConfigureKillsWholeGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 5; echo done")
	Configure(cmd)
	var out strings.Builder
	cmd.Stdout = &out
	start := time.Now()
	_ = cmd.Run()
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("group kill must be prompt, took %v", elapsed)
	}
	if strings.Contains(out.String(), "done") {
		t.Fatalf("sleep survived the timeout: %q", out.String())
	}
}

func TestKillTerminatesGroup(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	SetGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	Kill(cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Kill must terminate the process group promptly")
	}
}
