//go:build !windows

package storage

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
)

func lockInterrupt(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return agent.ErrInterruptConflict
	}
	return err
}

func unlockInterrupt(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
