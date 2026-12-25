package genome

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Provenance event kinds. They name the lifecycle operation an entry records
// over the genome lineage DAG.
const (
	EntryCapture  = "capture"
	EntryDerive   = "derive"
	EntryExpress  = "express"
	EntryRollback = "rollback"
	EntryDiff     = "diff"
)

// ProvenanceSchemaVersion is the on-disk entry schema. A log line carrying a
// different version is refused on replay, so a later format change (for example
// an entry-level parent link) is detectable rather than silently misread.
const ProvenanceSchemaVersion = 1

var (
	// ErrProvenanceClosed is returned by every call after Close.
	ErrProvenanceClosed = errors.New("genome: provenance store is closed")
	// ErrInvalidProvenance indicates a structurally invalid entry.
	ErrInvalidProvenance = errors.New("genome: invalid provenance entry")
	// ErrProvenanceConflict indicates a DedupKey reused for a different event.
	ErrProvenanceConflict = errors.New("genome: provenance dedup key conflict")
	// ErrProvenanceStale indicates the log changed under another writer since
	// this handle last wrote, so an append would overwrite acknowledged data.
	ErrProvenanceStale = errors.New("genome: provenance log changed under another writer")
	// ErrProvenanceNotFound indicates a Lineage/Blame start seq with no entry.
	ErrProvenanceNotFound = errors.New("genome: provenance entry not found")
	// ErrProvenanceLocked indicates another handle holds the writer lock.
	ErrProvenanceLocked = errors.New("genome: provenance log is locked by another writer")
	// ErrProvenanceReadOnly indicates an append on a read-only store.
	ErrProvenanceReadOnly = errors.New("genome: provenance store is read-only")
)

// ProvenanceEntry is one append-only event over the genome lineage. Seq is
// assigned by Append; Time is stamped from the store clock when zero. EnvEpoch
// is the genome's environment epoch (a model/provider fingerprint), owned by the
// genome lineage and unrelated to any thread owner-epoch. Sig is an optional
// actor signature over the canonical entry; slice 1 stores but does not verify
// it (verification arrives with federation, #306 item 3).
//
// ChangedKeys lists the fragment keys a derive/rollback changed. It is what
// makes Blame possible: a DiffHash alone cannot attribute a single fragment.
//
// ParentSeq is the seq of the parent entry this event derives from (0 for a
// root). It is the exact history link: because a content ID is a behavior
// address that several history points can share (a revert reproduces an
// ancestor ID), Lineage and Blame walk ParentSeq, not the content ID. Parent
// (the parent's content ID) remains as an advisory behavior reference.
type ProvenanceEntry struct {
	Seq         uint64    `json:"seq"`
	Schema      int       `json:"v"`
	Kind        string    `json:"kind"`
	GenomeID    string    `json:"genome_id"`
	Parent      string    `json:"parent,omitempty"`
	ParentSeq   uint64    `json:"parent_seq,omitempty"`
	DiffHash    string    `json:"diff_hash,omitempty"`
	ChangedKeys []string  `json:"changed_keys,omitempty"`
	Actor       string    `json:"actor,omitempty"`
	EnvEpoch    uint64    `json:"env_epoch,omitempty"`
	Time        time.Time `json:"time"`
	DedupKey    string    `json:"dedup_key,omitempty"`
	Sig         []byte    `json:"sig,omitempty"`
}

// ProvenanceStore is a dedicated append-only log of genome lifecycle events.
// It is independent of thread.Store: that log's fixed entry kinds and
// owner-epoch machinery do not fit a single-owner genome lineage. Implementations
// are safe for concurrent use; Read and Get return detached copies.
type ProvenanceStore interface {
	// Append records one event atomically and returns its seq. A non-empty
	// DedupKey already present is an idempotent retry: Append writes nothing
	// and returns the existing seq.
	Append(ctx context.Context, e *ProvenanceEntry) (uint64, error)
	// Read returns up to limit entries with Seq > after, in order. A limit
	// <= 0 means no limit.
	Read(ctx context.Context, after uint64, limit int) ([]ProvenanceEntry, error)
	// Get returns the entry with this seq, and false when there is none.
	Get(ctx context.Context, seq uint64) (ProvenanceEntry, bool, error)
	// Head returns the newest seq, 0 for an empty log.
	Head(ctx context.Context) (uint64, error)
	// Close releases the store. Every later call returns ErrProvenanceClosed.
	Close() error
}

// ProvenanceOption configures a memory or file provenance store.
type ProvenanceOption func(*provenanceConfig)

type provenanceConfig struct {
	clock  func() time.Time
	noSync bool
}

func newProvenanceConfig(opts []ProvenanceOption) provenanceConfig {
	cfg := provenanceConfig{clock: time.Now}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	if cfg.clock == nil {
		cfg.clock = time.Now
	}
	return cfg
}

// WithProvenanceClock sets the clock that stamps entries appended with a zero
// Time. A nil clock keeps time.Now.
func WithProvenanceClock(clock func() time.Time) ProvenanceOption {
	return func(c *provenanceConfig) { c.clock = clock }
}

// WithoutProvenanceSync makes a file store skip the fsync after each Append. It
// is meant for tests; a crash can then lose acknowledged entries. The memory
// store ignores it.
func WithoutProvenanceSync() ProvenanceOption {
	return func(c *provenanceConfig) { c.noSync = true }
}

func validEntryKind(kind string) bool {
	switch kind {
	case EntryCapture, EntryDerive, EntryExpress, EntryRollback, EntryDiff:
		return true
	default:
		return false
	}
}

func validateProvenance(e *ProvenanceEntry) error {
	if !validEntryKind(e.Kind) {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidProvenance, e.Kind)
	}
	if strings.TrimSpace(e.GenomeID) == "" {
		return fmt.Errorf("%w: empty genome ID", ErrInvalidProvenance)
	}
	if len(e.ChangedKeys) != 0 && e.Kind != EntryDerive && e.Kind != EntryRollback {
		return fmt.Errorf("%w: changed keys are only valid on derive/rollback, not %q", ErrInvalidProvenance, e.Kind)
	}
	if (e.Kind == EntryDerive || e.Kind == EntryRollback) && e.ParentSeq == 0 {
		return fmt.Errorf("%w: %s requires a parent seq", ErrInvalidProvenance, e.Kind)
	}
	for _, field := range []struct{ name, val string }{
		{"genome ID", e.GenomeID}, {"parent", e.Parent}, {"actor", e.Actor}, {"diff hash", e.DiffHash}, {"dedup key", e.DedupKey},
	} {
		if !utf8.ValidString(field.val) {
			return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidProvenance, field.name)
		}
	}
	for _, k := range e.ChangedKeys {
		if !utf8.ValidString(k) {
			return fmt.Errorf("%w: changed key is not valid UTF-8", ErrInvalidProvenance)
		}
	}
	return nil
}

// normalizeProvenance returns a detached copy with ChangedKeys sorted and
// deduplicated and Sig cloned, so stored entries are canonical and readers
// cannot mutate the log.
func normalizeProvenance(e *ProvenanceEntry) ProvenanceEntry {
	c := *e
	keys := slices.Clone(e.ChangedKeys)
	slices.Sort(keys)
	c.ChangedKeys = slices.Compact(keys)
	c.Sig = slices.Clone(e.Sig)
	c.Schema = ProvenanceSchemaVersion
	return c
}

func cloneProvenance(e *ProvenanceEntry) ProvenanceEntry {
	c := *e
	c.ChangedKeys = slices.Clone(e.ChangedKeys)
	c.Sig = slices.Clone(e.Sig)
	return c
}

// provenanceState is the in-memory log shared by both stores. It is not locked;
// the owning store serializes access.
type provenanceState struct {
	clock   func() time.Time
	entries []ProvenanceEntry // entries[i].Seq == i+1
	dedup   map[string]uint64
}

func newProvenanceState(clock func() time.Time) *provenanceState {
	return &provenanceState{clock: clock, dedup: make(map[string]uint64)}
}

// plan validates and normalizes an entry, assigning Seq and Time. A retry of an
// already-recorded DedupKey returns seq with ok=false.
func (s *provenanceState) plan(e *ProvenanceEntry) (ProvenanceEntry, uint64, bool, error) {
	if err := validateProvenance(e); err != nil {
		return ProvenanceEntry{}, 0, false, err
	}
	if e.DedupKey != "" {
		if seq, ok := s.dedup[e.DedupKey]; ok {
			if !sameProvenanceEvent(&s.entries[seq-1], e) {
				return ProvenanceEntry{}, 0, false, fmt.Errorf("%w: key %q names a different event", ErrProvenanceConflict, e.DedupKey)
			}
			return ProvenanceEntry{}, seq, false, nil
		}
	}
	if e.ParentSeq != 0 && e.ParentSeq > uint64(len(s.entries)) {
		return ProvenanceEntry{}, 0, false, fmt.Errorf("%w: parent seq %d is not yet recorded", ErrInvalidProvenance, e.ParentSeq)
	}
	if e.ParentSeq != 0 && e.Parent != "" && s.entries[e.ParentSeq-1].GenomeID != e.Parent {
		return ProvenanceEntry{}, 0, false, fmt.Errorf("%w: parent %q does not match the genome of parent seq %d", ErrInvalidProvenance, e.Parent, e.ParentSeq)
	}
	c := normalizeProvenance(e)
	c.Seq = uint64(len(s.entries)) + 1
	if c.Time.IsZero() {
		c.Time = s.clock().Round(0)
	}
	return c, 0, true, nil
}

// sameProvenanceEvent reports whether two entries describe the same event,
// ignoring the store-assigned Seq, the stamp Time, and the schema version. It
// distinguishes an idempotent retry from a DedupKey reused for another event.
func sameProvenanceEvent(a, b *ProvenanceEntry) bool {
	ac, bc := *a, *b
	ac.Seq, bc.Seq = 0, 0
	ac.Time, bc.Time = time.Time{}, time.Time{}
	ac.Schema, bc.Schema = 0, 0
	ac = normalizeProvenance(&ac)
	bc = normalizeProvenance(&bc)
	return ac.Kind == bc.Kind && ac.GenomeID == bc.GenomeID && ac.Parent == bc.Parent &&
		ac.ParentSeq == bc.ParentSeq &&
		ac.DiffHash == bc.DiffHash && ac.Actor == bc.Actor && ac.EnvEpoch == bc.EnvEpoch &&
		ac.DedupKey == bc.DedupKey && slices.Equal(ac.ChangedKeys, bc.ChangedKeys) &&
		bytes.Equal(ac.Sig, bc.Sig)
}

func (s *provenanceState) apply(e *ProvenanceEntry) {
	s.entries = append(s.entries, *e)
	if e.DedupKey != "" {
		s.dedup[e.DedupKey] = e.Seq
	}
}

func (s *provenanceState) read(after uint64, limit int) []ProvenanceEntry {
	if after >= uint64(len(s.entries)) {
		return nil
	}
	var out []ProvenanceEntry
	for i := int(after); i < len(s.entries); i++ {
		out = append(out, cloneProvenance(&s.entries[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (s *provenanceState) get(seq uint64) (ProvenanceEntry, bool) {
	if seq == 0 || seq > uint64(len(s.entries)) {
		return ProvenanceEntry{}, false
	}
	return cloneProvenance(&s.entries[seq-1]), true
}

// MemoryProvenanceStore is a process-local ProvenanceStore.
type MemoryProvenanceStore struct {
	mu     sync.RWMutex
	state  *provenanceState
	closed bool
}

var _ ProvenanceStore = (*MemoryProvenanceStore)(nil)

// NewMemoryProvenanceStore constructs an empty in-memory provenance log.
func NewMemoryProvenanceStore(opts ...ProvenanceOption) *MemoryProvenanceStore {
	cfg := newProvenanceConfig(opts)
	return &MemoryProvenanceStore{state: newProvenanceState(cfg.clock)}
}

func (s *MemoryProvenanceStore) Append(ctx context.Context, e *ProvenanceEntry) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	planned, retry, ok, err := s.state.plan(e)
	if err != nil {
		return 0, err
	}
	if !ok {
		return retry, nil
	}
	s.state.apply(&planned)
	return planned.Seq, nil
}

func (s *MemoryProvenanceStore) Read(ctx context.Context, after uint64, limit int) ([]ProvenanceEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.state.read(after, limit), nil
}

func (s *MemoryProvenanceStore) Get(ctx context.Context, seq uint64) (ProvenanceEntry, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ProvenanceEntry{}, false, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return ProvenanceEntry{}, false, err
	}
	e, ok := s.state.get(seq)
	return e, ok, nil
}

func (s *MemoryProvenanceStore) Head(ctx context.Context) (uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(s.state.entries)), nil
}

func (s *MemoryProvenanceStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrProvenanceClosed
	}
	s.closed = true
	return nil
}

// Lineage returns the exact history chain from the entry at seq back toward the
// root, following ParentSeq. Because ParentSeq names a specific earlier entry
// (not a content ID that several history points can share), a revert to earlier
// content keeps its full chain instead of collapsing onto the ancestor's first
// capture. The walk stops at a root (ParentSeq 0); an unknown seq returns
// ErrProvenanceNotFound. A parent must be recorded before its child, so seq
// strictly decreases and the walk cannot cycle.
func Lineage(ctx context.Context, store ProvenanceStore, seq uint64) ([]ProvenanceEntry, error) {
	return walkChain(ctx, store, seq)
}

// Blame returns the most recent entry in the history chain of seq whose
// ChangedKeys contains fragmentKey, or false when none changed it. Scoping to
// one revision's chain means a sibling branch that also changed the key does
// not answer for this revision.
func Blame(ctx context.Context, store ProvenanceStore, seq uint64, fragmentKey string) (ProvenanceEntry, bool, error) {
	chain, err := walkChain(ctx, store, seq)
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	for i := range chain {
		if slices.Contains(chain[i].ChangedKeys, fragmentKey) {
			return chain[i], true, nil
		}
	}
	return ProvenanceEntry{}, false, nil
}

// walkChain follows ParentSeq from seq toward the root, returning detached
// entries newest first. A visited guard is defensive; the parent-before-child
// rule already makes the chain acyclic.
func walkChain(ctx context.Context, store ProvenanceStore, seq uint64) ([]ProvenanceEntry, error) {
	var chain []ProvenanceEntry
	visited := make(map[uint64]struct{})
	current := seq
	for current != 0 {
		if _, seen := visited[current]; seen {
			break
		}
		visited[current] = struct{}{}
		e, ok, err := store.Get(ctx, current)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: seq %d", ErrProvenanceNotFound, current)
		}
		chain = append(chain, e)
		current = e.ParentSeq
	}
	return chain, nil
}
