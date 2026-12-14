//go:build !windows

package workspace

import "os"

func renameSnapshotFile(parent *os.Root, oldName, newName string) error {
	return parent.Rename(oldName, newName)
}
