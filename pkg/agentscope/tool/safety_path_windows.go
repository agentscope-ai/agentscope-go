//go:build windows

package tool

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"
)

var shortNamePattern = regexp.MustCompile(`(?i)~[0-9]+(?:\.|$)`)

func normalizeProtectedName(name string) string { return strings.ToLower(name) }

// normalizeDangerousPath resolves filesystem aliases where possible and asks
// for confirmation when a Windows namespace or short name is ambiguous.
func normalizeDangerousPath(path string) (string, bool) {
	path = strings.ReplaceAll(path, "/", `\`)
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) {
		return "", true
	}
	// Avoid blocking on network shares and conservatively require confirmation.
	if strings.HasPrefix(path, `\\`) {
		return "", true
	}
	volume := filepath.VolumeName(path)
	remainder := strings.TrimPrefix(path, volume)
	absolute := strings.HasPrefix(remainder, `\`)
	parts := strings.Split(remainder, `\`)
	prefix := volume
	if absolute {
		prefix += `\`
	}
	missing := false
	for _, part := range parts {
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, ':'); i >= 0 {
			part = part[:i]
		}
		if part != "." && part != ".." {
			part = strings.TrimRight(part, " .")
		}
		if part == "" {
			return "", true
		}
		if missing && part == ".." {
			return "", true
		}
		prefix = filepath.Join(prefix, part)
		if !missing {
			_, err := os.Lstat(prefix)
			switch {
			case err == nil:
				resolved, ok := longWindowsPath(prefix)
				if !ok {
					return "", true
				}
				prefix = resolved
			case errors.Is(err, fs.ErrNotExist):
				missing = true
			default:
				return "", true
			}
		}
		if missing && shortNamePattern.MatchString(part) {
			return "", true
		}
	}
	return strings.ToLower(filepath.Clean(prefix)), false
}

func longWindowsPath(path string) (string, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", false
	}
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 {
			return "", false
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), true
		}
		buf = make([]uint16, n+1)
	}
}
