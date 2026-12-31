package managedloop

import (
	"context"
	"fmt"
	"sync"
)

// Store keeps one append-only log of lines for each session. Each line is one
// JSON object. Implementations are safe for concurrent use.
//
// The store is what allows only one loop to write: every Append carries the
// owner number that Claim returned, and the store refuses an older number.
type Store interface {
	// Claim makes the caller the owner of a session and returns its owner
	// number, which is higher than every number before it. The session does
	// not have to exist, and Claim does not create it.
	Claim(ctx context.Context, session string) (owner uint64, err error)
	// Append adds lines to the end of the session's log: all of them, or none
	// when it returns an error. It returns an error wrapping ErrNotOwner if
	// owner is not the number of the last Claim; without lines it only checks
	// that. After any other error the
	// caller does not know whether the lines were written: it claims and
	// reads the session again. ctx is never canceled, and the session waits
	// for the call, so a store on a network needs a time limit of its own.
	Append(ctx context.Context, session string, owner uint64, lines [][]byte) error
	// Read returns at most limit of the session's lines after the first after
	// ones; a limit of 0 means all of them. A session that does not exist has
	// no lines.
	Read(ctx context.Context, session string, after uint64, limit int) ([][]byte, error)
}

// MemoryStore is a Store in process memory. Its sessions outlive a Server, but
// not the process.
type MemoryStore struct {
	mu   sync.Mutex
	logs map[string]*memoryLog
}

type memoryLog struct {
	owner uint64
	lines [][]byte
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{logs: make(map[string]*memoryLog)}
}

func (m *MemoryStore) logLocked(session string) *memoryLog {
	l := m.logs[session]
	if l == nil {
		l = &memoryLog{}
		m.logs[session] = l
	}
	return l
}

// Claim implements Store.
func (m *MemoryStore) Claim(ctx context.Context, session string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.logLocked(session)
	l.owner++
	return l.owner, nil
}

// Append implements Store.
func (m *MemoryStore) Append(ctx context.Context, session string, owner uint64, lines [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.logLocked(session)
	if owner == 0 || owner != l.owner {
		return fmt.Errorf("session %q: owner %d, now %d: %w", session, owner, l.owner, ErrNotOwner)
	}
	for _, line := range lines {
		l.lines = append(l.lines, append([]byte(nil), line...))
	}
	return nil
}

// Read implements Store.
func (m *MemoryStore) Read(ctx context.Context, session string, after uint64, limit int) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.logs[session]
	if l == nil || after >= uint64(len(l.lines)) {
		return nil, nil
	}
	lines := l.lines[after:]
	if limit > 0 && limit < len(lines) {
		lines = lines[:limit]
	}
	out := make([][]byte, 0, len(lines))
	for _, line := range lines {
		out = append(out, append([]byte(nil), line...))
	}
	return out, nil
}
