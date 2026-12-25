//go:build !windows

package genome

import (
	"fmt"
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

// fileIdentity returns a stable identity for the open file (device + inode), so
// hard links and symlinks to the same file share one lock.
func fileIdentity(f *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d", st.Dev, st.Ino), nil
}
