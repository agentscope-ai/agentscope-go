package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLandlockPolicySupported pins the A8-3a fail-closed ABI semantics without
// needing a Landlock kernel: explicit network confinement below ABI 4 errors,
// while a zero-value policy (NetUnspecified) sets up on any ABI.
func TestLandlockPolicySupported(t *testing.T) {
	cases := []struct {
		name    string
		abi     int
		policy  Policy
		wantErr bool
	}{
		{"zero policy on abi1", 1, Policy{}, false},
		{"read-only fs on abi1", 1, Policy{FileSystem: FileSystemPolicy{Mode: FSReadOnly}}, false},
		{"netdisabled below abi4", 3, Policy{Network: NetworkPolicy{Mode: NetDisabled}}, true},
		{"netdisabled on abi4", 4, Policy{Network: NetworkPolicy{Mode: NetDisabled}}, false},
		{"allowlist ports below abi4", 3, Policy{Network: NetworkPolicy{Mode: NetAllowList, AllowedPorts: []int{80}}}, true},
		{"allowlist ports on abi4", 4, Policy{Network: NetworkPolicy{Mode: NetAllowList, AllowedPorts: []int{80}}}, false},
		{"allowlist hosts only below abi4", 3, Policy{Network: NetworkPolicy{Mode: NetAllowList, AllowedHosts: []string{"example.com"}}}, false},
		{"full access on abi1", 1, Policy{FileSystem: FileSystemPolicy{Mode: FSFullAccess}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := landlockPolicySupported(tc.abi, tc.policy)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "ABI") {
				t.Fatalf("error must explain the ABI requirement, got: %v", err)
			}
		})
	}
}

// TestNetUnspecifiedIsZeroValue pins the A8-3a zero-value fix: a policy that
// never sets Network.Mode must not request network confinement.
func TestNetUnspecifiedIsZeroValue(t *testing.T) {
	if NetUnspecified != 0 {
		t.Fatalf("NetUnspecified = %d, want 0 (the zero value)", NetUnspecified)
	}
	var p Policy
	if p.Network.Mode != NetUnspecified {
		t.Fatalf("zero Policy network mode = %d, want NetUnspecified", p.Network.Mode)
	}
	if NetDisabled == 0 {
		t.Fatal("NetDisabled must be an explicit opt-in, not the zero value")
	}
}

// TestLandlockSetupFailsClosedBelowABI4 exercises Setup's policy validation
// with a stubbed ABI probe and a fake helper, so the fail-closed behavior is
// regression-tested even on kernels without Landlock (live coverage is in
// a8_landlock_live_test.go).
func TestLandlockSetupFailsClosedBelowABI4(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("landlock Setup is Linux-only")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "fake-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := landlockABIFunc
	defer func() { landlockABIFunc = orig }()

	landlockABIFunc = func() (int, bool) { return 3, true }
	sb := NewLandlockSandbox(helper)
	err := sb.Setup(context.Background(), Policy{
		FileSystem: FileSystemPolicy{Mode: FSReadOnly},
		Network:    NetworkPolicy{Mode: NetDisabled},
	})
	if err == nil || !strings.Contains(err.Error(), "ABI") {
		t.Fatalf("ABI3 + NetDisabled must fail closed with an ABI error, got %v", err)
	}

	// The zero-value policy must still set up on the same kernel.
	if err := sb.Setup(context.Background(), Policy{}); err != nil {
		t.Fatalf("zero-value policy must set up on ABI3: %v", err)
	}

	landlockABIFunc = func() (int, bool) { return 4, true }
	if err := sb.Setup(context.Background(), Policy{Network: NetworkPolicy{Mode: NetDisabled}}); err != nil {
		t.Fatalf("ABI4 + NetDisabled must set up: %v", err)
	}
	if sb.abi != 4 {
		t.Fatalf("Setup must record the discovered ABI, got %d", sb.abi)
	}
}
