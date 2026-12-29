package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// ErrSnapshotNotFound reports that no shadow snapshot is bound to a label.
var ErrSnapshotNotFound = errors.New("workspace: no shadow snapshot for label")

// FileHistory keeps bounded, labeled pre-edit shadow snapshots over a
// Snapshotter (B3). A caller captures the current state of the files it is
// about to edit under a checkpoint label, then later restores or diffs that
// label to rewind the working tree. It is the file-state half of a
// checkpoint<->file-state binding; the conversation half lives in the agent
// checkpoint store.
//
// FileHistory is safe for concurrent use. A single mutex serializes capture,
// restore and diff so the Snapshotter's requirement to serialize changes to
// recorded paths during an operation is honored for history-managed labels.
// The number of retained labels is bounded; capturing a new label at capacity
// evicts the oldest. Snapshots are in-memory and belong to one Snapshotter.
type FileHistory struct {
	snap    Snapshotter
	max     int
	mu      sync.Mutex
	order   []string
	entries map[string]*Snapshot
}

// FileHistoryOption configures a FileHistory.
type FileHistoryOption func(*FileHistory)

// WithMaxSnapshots bounds the number of retained labels. n must be positive;
// non-positive values are ignored. The default is 64.
func WithMaxSnapshots(n int) FileHistoryOption {
	return func(h *FileHistory) {
		if n > 0 {
			h.max = n
		}
	}
}

// NewFileHistory creates a FileHistory over snap. snap must not be nil.
func NewFileHistory(snap Snapshotter, opts ...FileHistoryOption) *FileHistory {
	h := &FileHistory{
		snap:    snap,
		max:     64,
		entries: make(map[string]*Snapshot),
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Capture records a shadow snapshot of paths under label, replacing any
// previous snapshot for that label. Capturing a new label at capacity evicts
// the oldest label. paths must satisfy Snapshotter.Snapshot's naming rules.
func (h *FileHistory) Capture(ctx context.Context, label string, paths []string) error {
	if label == "" {
		return fmt.Errorf("workspace: empty shadow snapshot label")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot, err := h.snap.Snapshot(ctx, paths)
	if err != nil {
		return fmt.Errorf("workspace: capture shadow snapshot %q: %w", label, err)
	}
	if _, exists := h.entries[label]; !exists {
		if len(h.order) >= h.max {
			h.evictOldestLocked()
		}
		h.order = append(h.order, label)
	}
	h.entries[label] = snapshot
	return nil
}

func (h *FileHistory) evictOldestLocked() {
	if len(h.order) == 0 {
		return
	}
	oldest := h.order[0]
	h.order = h.order[1:]
	delete(h.entries, oldest)
}

// Restore restores the working tree to the shadow snapshot bound to label and
// returns the changed paths. It returns ErrSnapshotNotFound for an unknown label.
func (h *FileHistory) Restore(ctx context.Context, label string) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot, ok := h.entries[label]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrSnapshotNotFound, label)
	}
	changed, err := h.snap.Restore(ctx, snapshot)
	if err != nil {
		return changed, fmt.Errorf("workspace: restore shadow snapshot %q: %w", label, err)
	}
	return changed, nil
}

// Diff reports working-tree changes relative to the shadow snapshot bound to
// label. It returns ErrSnapshotNotFound for an unknown label.
func (h *FileHistory) Diff(ctx context.Context, label string) ([]FileChange, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot, ok := h.entries[label]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrSnapshotNotFound, label)
	}
	changes, err := h.snap.Diff(ctx, snapshot)
	if err != nil {
		return nil, fmt.Errorf("workspace: diff shadow snapshot %q: %w", label, err)
	}
	return changes, nil
}

// Has reports whether a shadow snapshot is bound to label.
func (h *FileHistory) Has(label string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.entries[label]
	return ok
}

// Labels returns the retained labels in capture order (oldest first).
func (h *FileHistory) Labels() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.order)
}

// Len returns the number of retained labels.
func (h *FileHistory) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.order)
}

// Drop removes the shadow snapshot bound to label. It is a no-op for an unknown
// label.
func (h *FileHistory) Drop(label string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.entries[label]; !ok {
		return
	}
	delete(h.entries, label)
	h.order = slices.DeleteFunc(h.order, func(candidate string) bool { return candidate == label })
}
