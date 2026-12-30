package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// RunStatus is the lifecycle state of a workflow run.
type RunStatus string

const (
	// RunRunning means the run was started but has not finished (it may have
	// been interrupted by a crash or cancellation and is resumable).
	RunRunning RunStatus = "running"
	// RunCompleted means the run finished and Result is final.
	RunCompleted RunStatus = "completed"
	// RunFailed means the run ended with an error; it can be resumed after the
	// cause is addressed.
	RunFailed RunStatus = "failed"
)

// StepCheckpoint memoizes one side-effecting host call (fanout/ask). Step is
// the zero-based call index within the execution; every such call consumes a
// step number, including calls that fail. Func ("ask" or "fanout") and Args
// (the JSON-encoded call arguments) identify the call so a resume can detect a
// script that took a different path. Result is the JSON value returned to the
// script, including agent error values. On resume the last saved checkpoint is
// re-invoked when it carries an agent error, so a transient failure can
// recover; earlier checkpoints replay unchanged. Host-level failures and
// cancellation are never checkpointed and run again on resume.
type StepCheckpoint struct {
	Step   int             `json:"step"`
	Func   string          `json:"func"`
	Args   json.RawMessage `json:"args,omitempty"`
	Result json.RawMessage `json:"result"`
}

// Run is the durable state of one workflow execution. Steps memoizes the
// results of side-effecting host calls (fanout/ask) keyed by step number, so a
// resume replays completed steps instead of re-invoking agents, re-invokes the
// last saved step when it carries an agent error, and never drops checkpoints
// it has not replayed yet.
type Run struct {
	ID        string           `json:"id"`
	Script    string           `json:"script"`
	Status    RunStatus        `json:"status"`
	Steps     []StepCheckpoint `json:"steps,omitempty"`
	Result    json.RawMessage  `json:"result,omitempty"`
	Error     string           `json:"error,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

// Store persists workflow runs so they survive process restarts.
type Store interface {
	Save(ctx context.Context, run *Run) error
	Load(ctx context.Context, id string) (*Run, error)
	List(ctx context.Context) ([]string, error)
	Delete(ctx context.Context, id string) error
}

func cloneRun(run *Run) *Run {
	if run == nil {
		return nil
	}
	cp := *run
	if run.Steps != nil {
		cp.Steps = make([]StepCheckpoint, len(run.Steps))
		for i, s := range run.Steps {
			cp.Steps[i] = s
			cp.Steps[i].Args = append(json.RawMessage(nil), s.Args...)
			cp.Steps[i].Result = append(json.RawMessage(nil), s.Result...)
		}
	}
	if run.Result != nil {
		cp.Result = append(json.RawMessage(nil), run.Result...)
	}
	return &cp
}

// MemoryStore is an in-memory Store for tests and short-lived processes.
type MemoryStore struct {
	mu   sync.RWMutex
	runs map[string]*Run
}

// NewMemoryStore creates an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{runs: make(map[string]*Run)}
}

// Save stores a copy of the run.
func (s *MemoryStore) Save(_ context.Context, run *Run) error {
	if run == nil || run.ID == "" {
		return fmt.Errorf("workflow: run with a non-empty ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[run.ID] = cloneRun(run)
	return nil
}

// Load returns a copy of the run, or an error if it does not exist.
func (s *MemoryStore) Load(_ context.Context, id string) (*Run, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	run, ok := s.runs[id]
	if !ok {
		return nil, fmt.Errorf("workflow: run %q not found", id)
	}
	return cloneRun(run), nil
}

// List returns the stored run IDs in sorted order.
func (s *MemoryStore) List(_ context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.runs))
	for id := range s.runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// Delete removes a run.
func (s *MemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, id)
	return nil
}

// FileStore persists each run as a JSON file in a directory, writing atomically
// via temp-file + rename so a crash never leaves a half-written run.
type FileStore struct {
	dir string
	mu  sync.Mutex
}

// NewFileStore creates a FileStore rooted at dir, creating it if needed.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("workflow: file store dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("workflow: create store dir: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

func (s *FileStore) path(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return "", fmt.Errorf("workflow: invalid run ID %q", id)
	}
	return filepath.Join(s.dir, id+".json"), nil
}

// Save writes the run atomically.
func (s *FileStore) Save(_ context.Context, run *Run) error {
	if run == nil || run.ID == "" {
		return fmt.Errorf("workflow: run with a non-empty ID is required")
	}
	path, err := s.path(run.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("workflow: marshal run: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(s.dir, ".run-*")
	if err != nil {
		return fmt.Errorf("workflow: create temp run file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("workflow: write run: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("workflow: close run file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("workflow: rename run file: %w", err)
	}
	return nil
}

// Load reads a run.
func (s *FileStore) Load(_ context.Context, id string) (*Run, error) {
	path, err := s.path(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("workflow: load run %q: %w", id, err)
	}
	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("workflow: decode run %q: %w", id, err)
	}
	return &run, nil
}

// List returns the stored run IDs in sorted order.
func (s *FileStore) List(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("workflow: list runs: %w", err)
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		ids = append(ids, strings.TrimSuffix(entry.Name(), ".json"))
	}
	sort.Strings(ids)
	return ids, nil
}

// Delete removes a run file.
func (s *FileStore) Delete(_ context.Context, id string) error {
	path, err := s.path(id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("workflow: delete run %q: %w", id, err)
	}
	return nil
}
