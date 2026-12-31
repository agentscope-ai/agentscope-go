package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/fsutil"
)

// InterruptFileSaver stores durable approvals on a local filesystem.
// Use a private directory. Never remove the stable lock files or tombstones.
type InterruptFileSaver struct{ dir string }

var _ agent.InterruptSaver = (*InterruptFileSaver)(nil)

// NewInterruptFileSaver creates an isolated namespace for durable sessions.
func NewInterruptFileSaver(dir string) (*InterruptFileSaver, error) {
	if dir == "" {
		return nil, errors.New("storage: missing interrupt directory")
	}
	root, err := filepath.Abs(filepath.Join(dir, "interrupts"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return &InterruptFileSaver{dir: root}, nil
}

var errLockedOnly = errors.New("storage: durable sessions require WithSessionLock")

// SaveState rejects unconditional writes.
func (*InterruptFileSaver) SaveState(context.Context, string, *agent.AgentState) error {
	return errLockedOnly
}

// LoadState rejects reads without the version and interrupt binding.
func (*InterruptFileSaver) LoadState(context.Context, string) (*agent.AgentState, error) {
	return nil, errLockedOnly
}

// DeleteSession rejects unconditional deletion.
func (*InterruptFileSaver) DeleteSession(context.Context, string) error { return errLockedOnly }

// ListSessions is unsupported. The host supplies its authorized session ID.
func (*InterruptFileSaver) ListSessions(context.Context) ([]agent.SessionInfo, error) {
	return nil, errLockedOnly
}

// WithSessionLock fails fast on contention, including same-process reentry.
func (s *InterruptFileSaver) WithSessionLock(ctx context.Context, id string, fn func(agent.LockedSession) error) error {
	if s == nil || s.dir == "" || id == "" || fn == nil {
		return errors.New("storage: invalid session lock request")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	base := filepath.Join(s.dir, fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
	file, err := os.OpenFile(base+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := lockInterrupt(file); err != nil {
		return err
	}
	defer unlockInterrupt(file)
	l := &fileSession{path: base + ".state"}
	defer func() { l.mu.Lock(); l.path = ""; l.mu.Unlock() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(l)
}

type fileSession struct {
	mu   sync.Mutex
	path string
}

type fileRecord struct {
	Version agent.StateVersion
	Payload []byte
	Deleted bool
}

func (l *fileSession) read() (fileRecord, error) {
	var r fileRecord
	if l.path == "" {
		return r, errLockedOnly
	}
	data, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return fileRecord{}, err
	}
	if uuid.Validate(r.Version.Lifetime) != nil || r.Version.Generation == 0 || r.Deleted != (r.Payload == nil) {
		return fileRecord{}, errors.New("storage: malformed interrupt record")
	}
	return r, nil
}

func (l *fileSession) Load() (agent.StateVersion, []byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, err := l.read()
	return r.Version, r.Payload, err
}

func (l *fileSession) Save(expected agent.StateVersion, payload []byte) (agent.StateVersion, error) {
	if payload == nil {
		return agent.StateVersion{}, errors.New("storage: nil interrupt record")
	}
	return l.write(expected, payload)
}

func (l *fileSession) Delete(expected agent.StateVersion) (agent.StateVersion, error) {
	return l.write(expected, nil)
}

func (l *fileSession) write(expected agent.StateVersion, payload []byte) (agent.StateVersion, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, err := l.read()
	if err != nil {
		return agent.StateVersion{}, err
	}
	if r.Version != expected || (r.Payload == nil && payload == nil) {
		return agent.StateVersion{}, agent.ErrInterruptConflict
	}
	if expected.Generation == math.MaxUint64 {
		return agent.StateVersion{}, errors.New("storage: interrupt generation exhausted")
	}
	if r.Payload == nil {
		r.Version.Lifetime = uuid.NewString()
	}
	r.Version.Generation++
	r.Payload = payload
	r.Deleted = payload == nil
	data, err := json.Marshal(r)
	if err != nil {
		return agent.StateVersion{}, err
	}
	if err := fsutil.WriteFileAtomic(l.path, data, 0600); err != nil {
		return agent.StateVersion{}, err
	}
	return r.Version, nil
}
