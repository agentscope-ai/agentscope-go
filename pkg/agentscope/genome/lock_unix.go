//go:build !windows

package genome

import (
	"os"

	"golang.org/x/sys/unix"
)

// acquireProvenanceLock opens path and takes a non-blocking exclusive advisory
// lock (flock). The OS releases it when the process dies, so a crash leaves no
// stale lock. The returned file must be held open until releaseProvenanceLock.
func acquireProvenanceLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseProvenanceLock(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}
