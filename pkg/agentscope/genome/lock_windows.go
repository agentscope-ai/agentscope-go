//go:build windows

package genome

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// acquireProvenanceLock opens path and takes a non-blocking exclusive lock
// (LockFileEx). The OS releases it when the process dies, so a crash leaves no
// stale lock. The returned file must be held open until releaseProvenanceLock.
func acquireProvenanceLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseProvenanceLock(f *os.File) {
	var ol windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	_ = f.Close()
}

// fileIdentity returns a stable identity for the open file (volume + file index),
// so hard links and symlinks to the same file share one lock.
func fileIdentity(f *os.File) (string, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d-%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
