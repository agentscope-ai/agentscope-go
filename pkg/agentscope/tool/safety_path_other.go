//go:build !windows

package tool

import "path/filepath"

func normalizeDangerousPath(path string) (string, bool) {
	return filepath.Clean(path), false
}

func normalizeProtectedName(name string) string { return name }
