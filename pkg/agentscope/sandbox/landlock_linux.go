//go:build linux

package sandbox

import "golang.org/x/sys/unix"

// LandlockABI returns the kernel's Landlock ABI version, or ok=false when
// Landlock is unavailable (syscall missing or the LSM is not enabled). Asking
// for the version with a nil attribute is the documented discovery call.
func LandlockABI() (abi int, ok bool) {
	version, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0, 0,
		uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION),
	)
	if errno != 0 {
		return 0, false
	}
	return int(version), true
}
