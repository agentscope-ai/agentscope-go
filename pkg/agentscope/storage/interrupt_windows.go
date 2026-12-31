package storage

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
)

func lockInterrupt(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return agent.ErrInterruptConflict
	}
	return err
}

func unlockInterrupt(f *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &windows.Overlapped{})
}
