//go:build !linux

package sandbox

// LandlockABI reports Landlock as unavailable on non-Linux platforms.
func LandlockABI() (abi int, ok bool) { return 0, false }
