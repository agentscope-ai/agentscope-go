package workspace

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NTFS permits case sensitivity to differ by directory. Compare missing-path
// aliases using the actual parent rather than the operating system default.
func snapshotFoldMissingNames(root *os.Root, parent string) (bool, error) {
	dir, err := root.Open(parent)
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	var flags uint32
	err = windows.GetFileInformationByHandleEx(windows.Handle(dir.Fd()), windows.FileCaseSensitiveInfo,
		(*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	switch {
	case err == nil:
		return flags&windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR == 0, nil
	case errors.Is(err, windows.ERROR_INVALID_PARAMETER), errors.Is(err, windows.ERROR_NOT_SUPPORTED),
		errors.Is(err, windows.ERROR_INVALID_FUNCTION), errors.Is(err, windows.ERROR_INVALID_LEVEL):
		// Older Windows versions and file systems without per-directory flags
		// use conservative Win32 case-insensitive matching for missing names.
		return true, nil
	default:
		return false, fmt.Errorf("query snapshot parent %q case sensitivity: %w", parent, err)
	}
}

func renameSnapshotFile(parent *os.Root, oldName, newName string) error {
	err := parent.Rename(oldName, newName)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	info, statErr := parent.Lstat(newName)
	if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0200 != 0 {
		return err
	}
	// Replace the read-only directory entry without changing the attributes
	// shared by its remaining hard links.
	if err := renameOverReadOnly(parent, oldName, newName); err != nil {
		return &os.LinkError{Op: "renameat", Old: oldName, New: newName, Err: err}
	}
	return nil
}

func renameOverReadOnly(parent *os.Root, oldName, newName string) error {
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	oldPath, err := windows.NewNTUnicodeString(oldName)
	if err != nil {
		return err
	}
	newPath, err := windows.UTF16FromString(newName)
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    oldPath,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var file windows.Handle
	var status windows.IO_STATUS_BLOCK
	if err := windows.NtCreateFile(&file, windows.SYNCHRONIZE|windows.DELETE, &attrs, &status,
		nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE,
		0, 0); err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(file) }()

	// FileRenameInformationEx takes a FILE_RENAME_INFORMATION with a UTF-16 name.
	target := struct {
		flags         uint32
		rootDirectory windows.Handle
		nameLength    uint32
		name          [windows.MAX_PATH]uint16
	}{
		flags: windows.FILE_RENAME_REPLACE_IF_EXISTS |
			windows.FILE_RENAME_POSIX_SEMANTICS |
			windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE,
		rootDirectory: windows.Handle(dir.Fd()),
		nameLength:    uint32((len(newPath) - 1) * 2),
	}
	if len(newPath) > len(target.name) {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	copy(target.name[:], newPath)
	const fileRenameInformationEx = 65
	err = windows.NtSetInformationFile(file, &status, (*byte)(unsafe.Pointer(&target)),
		uint32(unsafe.Sizeof(target)), fileRenameInformationEx)
	if ntStatus, ok := err.(windows.NTStatus); ok {
		return ntStatus.Errno()
	}
	return err
}
