//go:build !windows && !darwin

package workspace

import "os"

func snapshotFoldMissingNames(_ *os.Root, _ string) (bool, error) { return false, nil }
