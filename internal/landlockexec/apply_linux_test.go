//go:build linux

package main

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"golang.org/x/sys/unix"
)

// TestLandlockPlanFailsClosedBelowABI4 is the A8-3a helper-side regression:
// requested TCP confinement must error below ABI 4, never silently drop.
func TestLandlockPlanFailsClosedBelowABI4(t *testing.T) {
	for abi := 1; abi <= 3; abi++ {
		if _, _, err := landlockPlan(&sandbox.LandlockConfig{BlockTCP: true}, abi); err == nil {
			t.Fatalf("abi %d: BlockTCP must fail closed", abi)
		}
		if _, _, err := landlockPlan(&sandbox.LandlockConfig{AllowedTCPPorts: []int{80}}, abi); err == nil {
			t.Fatalf("abi %d: AllowedTCPPorts must fail closed", abi)
		}
	}
	fs, net, err := landlockPlan(&sandbox.LandlockConfig{FullAccess: true, BlockTCP: true}, 4)
	if err != nil || fs != 0 || net == 0 {
		t.Fatalf("abi 4 full-access+block: fs=%d net=%d err=%v", fs, net, err)
	}
}

func TestLandlockPlanFSRights(t *testing.T) {
	fs, net, err := landlockPlan(&sandbox.LandlockConfig{ReadOnly: true}, 1)
	if err != nil || net != 0 || fs != writeRightsV1 {
		t.Fatalf("abi1: fs=%d net=%d err=%v", fs, net, err)
	}
	fs, _, err = landlockPlan(&sandbox.LandlockConfig{}, 2)
	if err != nil || fs&unix.LANDLOCK_ACCESS_FS_REFER == 0 {
		t.Fatalf("abi2 must handle REFER: fs=%d err=%v", fs, err)
	}
	fs, _, err = landlockPlan(&sandbox.LandlockConfig{}, 3)
	if err != nil || fs&unix.LANDLOCK_ACCESS_FS_TRUNCATE == 0 {
		t.Fatalf("abi3 must handle TRUNCATE: fs=%d err=%v", fs, err)
	}
	fs, net, err = landlockPlan(&sandbox.LandlockConfig{FullAccess: true}, 3)
	if err != nil || fs != 0 || net != 0 {
		t.Fatalf("full access without net must handle nothing: fs=%d net=%d err=%v", fs, net, err)
	}
}

// TestEssentialDevices is the A8-3b regression on the rule inputs: the device
// sinks must be listed with write(+truncate) rights, and file-aliasing device
// paths must never be granted.
func TestEssentialDevices(t *testing.T) {
	want := map[string]bool{"/dev/null": false, "/dev/zero": false, "/dev/full": false, "/dev/tty": false}
	for _, p := range essentialDevicePaths {
		if _, ok := want[p]; !ok {
			t.Fatalf("unexpected device in allow list: %s", p)
		}
		want[p] = true
	}
	for p, seen := range want {
		if !seen {
			t.Fatalf("essential device missing from allow list: %s", p)
		}
	}
	for _, p := range essentialDevicePaths {
		if p == "/dev/stdout" || p == "/dev/stderr" {
			t.Fatalf("%s can alias regular files and must not be granted", p)
		}
	}
	if r := deviceWriteRights(1); r != unix.LANDLOCK_ACCESS_FS_WRITE_FILE {
		t.Fatalf("abi1 device rights = %d, want WRITE_FILE only", r)
	}
	if r := deviceWriteRights(3); r&unix.LANDLOCK_ACCESS_FS_TRUNCATE == 0 || r&unix.LANDLOCK_ACCESS_FS_WRITE_FILE == 0 {
		t.Fatalf("abi3 device rights must include WRITE_FILE|TRUNCATE, got %d", r)
	}
	if r := deviceWriteRights(3); r&unix.LANDLOCK_ACCESS_FS_MAKE_REG != 0 {
		t.Fatalf("device rights must not include creation rights, got %d", r)
	}
}
