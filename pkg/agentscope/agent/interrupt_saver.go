package agent

import (
	"context"
	"errors"
)

// ErrInterruptConflict means another owner holds the session, the version
// changed, or the requested interrupt no longer matches the open ask.
var ErrInterruptConflict = errors.New("agent: interrupt conflict")

// StateVersion identifies a durable session snapshot. Only an unseen key
// has the zero version. Recreating a deleted session changes its lifetime.
type StateVersion struct {
	Lifetime   string
	Generation uint64
}

// InterruptSaver provides per-session exclusion across processes. A callback
// may run a synchronous tool. Keep ownership until it returns, even on
// cancellation. Reject reentry and unfenced state reads/writes.
type InterruptSaver interface {
	StateSaver
	WithSessionLock(ctx context.Context, sessionID string, fn func(LockedSession) error) error
}

// LockedSession is valid only during its callback. Load returns detached
// bytes (nil for absent/deleted). Each mutation compares both version fields
// and commits immediately. A callback error cannot undo an earlier commit.
type LockedSession interface {
	Load() (StateVersion, []byte, error)
	Save(expected StateVersion, record []byte) (StateVersion, error)
	Delete(expected StateVersion) (StateVersion, error)
}
