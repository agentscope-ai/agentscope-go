package workspace

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Query the actual parent volume; macOS supports both APFS case modes.
func snapshotFoldMissingNames(root *os.Root, parent string) (bool, error) {
	dir, err := root.Open(parent)
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	const pcCaseSensitive = 11 // Darwin's _PC_CASE_SENSITIVE (sys/unistd.h).
	sensitive, err := unix.Fpathconf(int(dir.Fd()), pcCaseSensitive)
	if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) {
		return false, fmt.Errorf("query snapshot parent %q case sensitivity: %w", parent, err)
	}
	// Conservatively reject case collisions if the volume reports no answer.
	return err != nil || sensitive <= 0, nil
}
