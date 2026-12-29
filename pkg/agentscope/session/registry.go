package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Registry is a bounded metadata and index layer over a Session key/value
// store (A10). It adds rename, archive, search-by-metadata and export/import
// on top of the plain Get/Set/Delete/List store without changing the store
// itself. Metadata records and optional session payloads live under a private
// key namespace, so a Registry can share a store with unrelated keys.
//
// The Registry keeps an in-memory index hydrated once from the store and kept
// in sync on every write. It is the sole writer of its namespaced keys;
// concurrent callers are serialized by a single mutex so read-modify-write
// updates (rename, archive, labels) are atomic. The number of registered
// sessions is bounded by a capacity: Register fails with ErrRegistryFull when
// full, and hydration fails if the store already holds more records than the
// capacity, so memory never grows without bound.
//
// A Registry is safe for concurrent use. It must not be copied after first use.
type Registry struct {
	store      Session
	namespace  string
	maxEntries int

	mu       sync.Mutex
	hydrated bool
	index    map[string]Metadata
}

// Metadata describes a registered session. It is stored as JSON so it survives
// a restart on a persistent store such as JSONSession.
type Metadata struct {
	ID        string            `json:"id"`
	Name      string            `json:"name,omitempty"`
	Tags      []string          `json:"tags,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	Archived  bool              `json:"archived,omitempty"`
}

// Query filters a metadata search. Empty fields match everything. Tags and
// Labels use AND semantics (every listed tag/label must be present). Limit
// bounds the number of results; a non-positive Limit means no bound.
type Query struct {
	NameContains    string
	Tags            []string
	Labels          map[string]string
	IncludeArchived bool
	Limit           int
}

// Export is a portable bundle of a session's metadata and its stored payload.
// Payload is the JSON encoding of the value saved through Save, or nil when the
// session carries metadata only.
type Export struct {
	Version  int             `json:"version"`
	Metadata Metadata        `json:"metadata"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// exportVersion is the current Export wire format.
const exportVersion = 1

// Registry sentinel errors.
var (
	ErrRegistryFull = errors.New("session: registry capacity exceeded")
	ErrNotFound     = errors.New("session: session not found in registry")
	ErrExists       = errors.New("session: session already registered")
	ErrInvalidID    = errors.New("session: invalid session id")
)

// RegistryOption configures a Registry.
type RegistryOption func(*Registry)

// WithRegistryCapacity bounds the number of registered sessions. n must be
// positive; non-positive values are ignored. The default is 4096.
func WithRegistryCapacity(n int) RegistryOption {
	return func(r *Registry) {
		if n > 0 {
			r.maxEntries = n
		}
	}
}

// WithRegistryNamespace sets the private key prefix used for registry records.
// An empty prefix is ignored. The default is "session-registry".
func WithRegistryNamespace(prefix string) RegistryOption {
	return func(r *Registry) {
		if prefix != "" {
			r.namespace = prefix
		}
	}
}

// NewRegistry creates a Registry over store. The store must not be nil.
func NewRegistry(store Session, opts ...RegistryOption) *Registry {
	r := &Registry{
		store:      store,
		namespace:  "session-registry",
		maxEntries: 4096,
		index:      make(map[string]Metadata),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *Registry) metaKey(id string) string { return r.namespace + "/meta/" + id }
func (r *Registry) dataKey(id string) string { return r.namespace + "/data/" + id }
func (r *Registry) metaPrefix() string       { return r.namespace + "/meta/" }

// hydrate loads existing metadata from the store into the index. Caller holds
// r.mu. It fails if the store holds more records than the capacity.
func (r *Registry) hydrate(ctx context.Context) error {
	if r.hydrated {
		return nil
	}
	keys, err := r.store.List(ctx, r.metaPrefix())
	if err != nil {
		return fmt.Errorf("session: registry hydrate list: %w", err)
	}
	if len(keys) > r.maxEntries {
		return fmt.Errorf("%w: store holds %d sessions, capacity %d", ErrRegistryFull, len(keys), r.maxEntries)
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := r.store.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("session: registry hydrate get: %w", err)
		}
		if raw == nil {
			continue
		}
		meta, err := decodeMetadata(raw)
		if err != nil {
			return err
		}
		r.index[meta.ID] = meta
	}
	r.hydrated = true
	return nil
}

// decodeMetadata normalizes a stored value (a Metadata struct on MemorySession
// or a decoded map on JSONSession) into a Metadata via a JSON round-trip.
func decodeMetadata(raw any) (Metadata, error) {
	if meta, ok := raw.(Metadata); ok {
		return meta, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return Metadata{}, fmt.Errorf("session: registry decode metadata: %w", err)
	}
	var meta Metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return Metadata{}, fmt.Errorf("session: registry decode metadata: %w", err)
	}
	if meta.ID == "" {
		return Metadata{}, fmt.Errorf("%w: stored metadata has empty id", ErrInvalidID)
	}
	return meta, nil
}

func validID(id string) error {
	if id == "" || strings.ContainsAny(id, "\x00\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

// Register adds a session with the given metadata. The ID is taken from meta.ID
// (or the id argument when meta.ID is empty). It fails with ErrExists when the
// session is already registered and ErrRegistryFull when at capacity. CreatedAt
// and UpdatedAt are stamped on creation.
func (r *Registry) Register(ctx context.Context, id string, meta *Metadata) (*Metadata, error) {
	var input Metadata
	if meta != nil {
		input = *meta
	}
	if input.ID == "" {
		input.ID = id
	}
	if err := validID(input.ID); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	if _, ok := r.index[input.ID]; ok {
		return nil, fmt.Errorf("%w: %q", ErrExists, input.ID)
	}
	if len(r.index) >= r.maxEntries {
		return nil, fmt.Errorf("%w: capacity %d", ErrRegistryFull, r.maxEntries)
	}
	now := time.Now()
	input.CreatedAt = now
	input.UpdatedAt = now
	input.Tags = slices.Clone(input.Tags)
	input.Labels = cloneLabels(input.Labels)
	if err := r.store.Set(ctx, r.metaKey(input.ID), input); err != nil {
		return nil, fmt.Errorf("session: registry register: %w", err)
	}
	r.index[input.ID] = input
	return cloneMetadata(&input), nil
}

// Get returns a copy of the metadata for id, or ErrNotFound.
func (r *Registry) Get(ctx context.Context, id string) (*Metadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	meta, ok := r.index[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return cloneMetadata(&meta), nil
}

// update applies fn to a copy of the metadata for id and persists it atomically.
func (r *Registry) update(ctx context.Context, id string, fn func(*Metadata)) (*Metadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	meta, ok := r.index[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	next := *cloneMetadata(&meta)
	fn(&next)
	next.UpdatedAt = time.Now()
	if err := r.store.Set(ctx, r.metaKey(id), next); err != nil {
		return nil, fmt.Errorf("session: registry update: %w", err)
	}
	r.index[id] = next
	return cloneMetadata(&next), nil
}

// Rename sets the display name of a session.
func (r *Registry) Rename(ctx context.Context, id, name string) (*Metadata, error) {
	return r.update(ctx, id, func(m *Metadata) { m.Name = name })
}

// Archive marks a session archived. Archived sessions are hidden from List and
// Search unless IncludeArchived is set.
func (r *Registry) Archive(ctx context.Context, id string) (*Metadata, error) {
	return r.update(ctx, id, func(m *Metadata) { m.Archived = true })
}

// Unarchive clears the archived flag.
func (r *Registry) Unarchive(ctx context.Context, id string) (*Metadata, error) {
	return r.update(ctx, id, func(m *Metadata) { m.Archived = false })
}

// SetTags replaces the session's tags.
func (r *Registry) SetTags(ctx context.Context, id string, tags []string) (*Metadata, error) {
	return r.update(ctx, id, func(m *Metadata) { m.Tags = slices.Clone(tags) })
}

// SetLabel sets a single label key to value. An empty value removes the key.
func (r *Registry) SetLabel(ctx context.Context, id, key, value string) (*Metadata, error) {
	return r.update(ctx, id, func(m *Metadata) {
		if value == "" {
			delete(m.Labels, key)
			return
		}
		if m.Labels == nil {
			m.Labels = make(map[string]string)
		}
		m.Labels[key] = value
	})
}

// List returns metadata for all sessions, sorted by ID. Archived sessions are
// included only when includeArchived is true.
func (r *Registry) List(ctx context.Context, includeArchived bool) ([]*Metadata, error) {
	return r.Search(ctx, Query{IncludeArchived: includeArchived})
}

// Search returns metadata matching q, sorted by ID and bounded by q.Limit.
func (r *Registry) Search(ctx context.Context, q Query) ([]*Metadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	var out []*Metadata
	for _, meta := range r.index {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !matches(&meta, q) {
			continue
		}
		out = append(out, cloneMetadata(&meta))
	}
	slices.SortFunc(out, func(a, b *Metadata) int { return strings.Compare(a.ID, b.ID) })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func matches(meta *Metadata, q Query) bool {
	if meta.Archived && !q.IncludeArchived {
		return false
	}
	if q.NameContains != "" && !strings.Contains(meta.Name, q.NameContains) {
		return false
	}
	for _, tag := range q.Tags {
		if !slices.Contains(meta.Tags, tag) {
			return false
		}
	}
	for key, value := range q.Labels {
		if meta.Labels[key] != value {
			return false
		}
	}
	return true
}

// Delete removes a session's metadata and any stored payload. It returns
// ErrNotFound when the session is not registered.
func (r *Registry) Delete(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return err
	}
	if _, ok := r.index[id]; !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if err := r.store.Delete(ctx, r.metaKey(id)); err != nil {
		return fmt.Errorf("session: registry delete metadata: %w", err)
	}
	if err := r.store.Delete(ctx, r.dataKey(id)); err != nil {
		return fmt.Errorf("session: registry delete payload: %w", err)
	}
	delete(r.index, id)
	return nil
}

// Save stores an opaque payload for a registered session under the registry's
// data namespace. The session must already be registered.
func (r *Registry) Save(ctx context.Context, id string, value any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return err
	}
	if _, ok := r.index[id]; !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if err := r.store.Set(ctx, r.dataKey(id), value); err != nil {
		return fmt.Errorf("session: registry save payload: %w", err)
	}
	return nil
}

// Load returns the stored payload for id, or nil when none was saved.
func (r *Registry) Load(ctx context.Context, id string) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	if _, ok := r.index[id]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	value, err := r.store.Get(ctx, r.dataKey(id))
	if err != nil {
		return nil, fmt.Errorf("session: registry load payload: %w", err)
	}
	return value, nil
}

// Export bundles a session's metadata and stored payload into a portable Export.
func (r *Registry) Export(ctx context.Context, id string) (*Export, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	meta, ok := r.index[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	out := &Export{Version: exportVersion, Metadata: *cloneMetadata(&meta)}
	value, err := r.store.Get(ctx, r.dataKey(id))
	if err != nil {
		return nil, fmt.Errorf("session: registry export payload: %w", err)
	}
	if value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("session: registry export marshal: %w", err)
		}
		out.Payload = data
	}
	return out, nil
}

// Import restores a session from an Export. When overwrite is false and the
// session already exists, it fails with ErrExists. Import respects the capacity
// and stamps a fresh UpdatedAt while preserving the exported CreatedAt.
func (r *Registry) Import(ctx context.Context, exp *Export, overwrite bool) (*Metadata, error) {
	if exp == nil {
		return nil, fmt.Errorf("session: nil export")
	}
	if exp.Version != exportVersion {
		return nil, fmt.Errorf("session: unsupported export version %d", exp.Version)
	}
	meta := exp.Metadata
	if err := validID(meta.ID); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.hydrate(ctx); err != nil {
		return nil, err
	}
	_, exists := r.index[meta.ID]
	if exists && !overwrite {
		return nil, fmt.Errorf("%w: %q", ErrExists, meta.ID)
	}
	if !exists && len(r.index) >= r.maxEntries {
		return nil, fmt.Errorf("%w: capacity %d", ErrRegistryFull, r.maxEntries)
	}
	now := time.Now()
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = now
	}
	meta.UpdatedAt = now
	meta.Tags = slices.Clone(meta.Tags)
	meta.Labels = cloneLabels(meta.Labels)
	if err := r.store.Set(ctx, r.metaKey(meta.ID), meta); err != nil {
		return nil, fmt.Errorf("session: registry import metadata: %w", err)
	}
	if len(exp.Payload) > 0 {
		var value any
		if err := json.Unmarshal(exp.Payload, &value); err != nil {
			return nil, fmt.Errorf("session: registry import payload: %w", err)
		}
		if err := r.store.Set(ctx, r.dataKey(meta.ID), value); err != nil {
			return nil, fmt.Errorf("session: registry import payload: %w", err)
		}
	}
	r.index[meta.ID] = meta
	return cloneMetadata(&meta), nil
}

func cloneMetadata(meta *Metadata) *Metadata {
	out := *meta
	out.Tags = slices.Clone(meta.Tags)
	out.Labels = cloneLabels(meta.Labels)
	return &out
}

func cloneLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[key] = value
	}
	return out
}
