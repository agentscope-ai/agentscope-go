package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
)

// InMemoryCheckpointHistoryStorage keeps an ordinary latest checkpoint and a
// bounded set of completed-reply revisions per session. It is an explicit,
// process-local opt-in, not a replacement for durable StateSaver backends.
type InMemoryCheckpointHistoryStorage struct {
	mu       sync.Mutex
	limit    int
	sequence uint64
	sessions map[string]*historySession
}

type historySession struct {
	lifetime   uint64
	generation uint64
	state      *agent.AgentState
	revisions  []storedCheckpointRevision
}

type storedCheckpointRevision struct {
	id   agent.CheckpointRevision
	data agent.CheckpointConversation
}

// NewInMemoryCheckpointHistoryStorage constructs a history saver. limit is a
// count per session (not a byte limit) and must be positive.
func NewInMemoryCheckpointHistoryStorage(limit int) (*InMemoryCheckpointHistoryStorage, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("storage: checkpoint history limit must be positive")
	}
	return &InMemoryCheckpointHistoryStorage{limit: limit, sessions: make(map[string]*historySession)}, nil
}

func cloneHistoryState(sessionID string, state *agent.AgentState) (*agent.AgentState, error) {
	if sessionID == "" || state == nil {
		return nil, fmt.Errorf("storage: checkpoint session ID and state are required")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	var clone agent.AgentState
	if err := json.Unmarshal(raw, &clone); err != nil {
		return nil, err
	}
	clone.SessionID = sessionID
	return &clone, nil
}

func cloneHistoryConversation(src *agent.CheckpointConversation) agent.CheckpointConversation {
	v := *src
	v.Messages = append([]agent.CheckpointTranscriptMessage(nil), v.Messages...)
	v.Tools = append([]agent.HistoricalToolCall(nil), v.Tools...)
	return v
}

// SaveState updates latest without appending to history.
func (s *InMemoryCheckpointHistoryStorage) SaveState(ctx context.Context, id string, state *agent.AgentState) error {
	_, err := s.write(ctx, id, 0, false, state, nil)
	return err
}

// SaveHistoryCheckpoint atomically checks the latest generation, updates the
// latest state, and optionally appends and prunes a completed revision.
func (s *InMemoryCheckpointHistoryStorage) SaveHistoryCheckpoint(ctx context.Context, id string, expected uint64, latest *agent.AgentState, revision *agent.CheckpointConversation) (uint64, error) {
	return s.write(ctx, id, expected, true, latest, revision)
}

func (s *InMemoryCheckpointHistoryStorage) write(ctx context.Context, id string, expected uint64, compare bool, latest *agent.AgentState, revision *agent.CheckpointConversation) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	owned, err := cloneHistoryState(id, latest)
	if err != nil {
		return 0, fmt.Errorf("storage: clone latest checkpoint: %w", err)
	}
	var detached agent.CheckpointConversation
	if revision != nil {
		detached = cloneHistoryConversation(revision)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.sessions[id]
	var generation uint64
	if current != nil {
		generation = current.generation
	}
	if compare && expected != generation {
		return 0, fmt.Errorf("storage: checkpoint for %q changed since reply started", id)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.sequence == math.MaxUint64 {
		return 0, fmt.Errorf("storage: checkpoint sequence exhausted")
	}
	s.sequence++
	if current == nil {
		current = &historySession{lifetime: s.sequence}
		s.sessions[id] = current
	}
	current.generation, current.state = s.sequence, owned
	if revision != nil {
		r := storedCheckpointRevision{id: agent.CheckpointRevision{ID: s.sequence}, data: detached}
		if len(current.revisions) == s.limit {
			copy(current.revisions, current.revisions[1:])
			current.revisions[len(current.revisions)-1] = r
		} else {
			current.revisions = append(current.revisions, r)
		}
	}
	return s.sequence, nil
}

// CheckpointGeneration returns the compare-and-write generation of latest.
func (s *InMemoryCheckpointHistoryStorage) CheckpointGeneration(ctx context.Context, id string) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if session := s.sessions[id]; session != nil {
		return session.generation, nil
	}
	return 0, nil
}

// LoadState returns a detached copy of latest.
func (s *InMemoryCheckpointHistoryStorage) LoadState(ctx context.Context, id string) (*agent.AgentState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session := s.sessions[id]; session != nil {
		return cloneHistoryState(id, session.state)
	}
	return nil, fmt.Errorf("storage: session %q not found", id)
}

// ListSessions returns actual sessions, never revision keys.
func (s *InMemoryCheckpointHistoryStorage) ListSessions(ctx context.Context) ([]agent.SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]agent.SessionInfo, 0, len(s.sessions))
	for id, session := range s.sessions {
		out = append(out, agent.SessionInfo{SessionID: id, Summary: session.state.Summary})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nil
}

// DeleteSession removes latest and all revisions together.
func (s *InMemoryCheckpointHistoryStorage) DeleteSession(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.sessions[id] == nil {
		return fmt.Errorf("storage: session %q not found", id)
	}
	delete(s.sessions, id)
	return nil
}

// ListCheckpointRevisions returns the retained revisions oldest first.
func (s *InMemoryCheckpointHistoryStorage) ListCheckpointRevisions(ctx context.Context, id string) ([]agent.CheckpointRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session := s.sessions[id]
	if session == nil {
		return nil, fmt.Errorf("storage: session %q not found", id)
	}
	out := make([]agent.CheckpointRevision, 0, len(session.revisions))
	for _, r := range session.revisions {
		out = append(out, r.id)
	}
	return out, nil
}

// ReadCheckpointRevision copies a selected revision while it is retained.
func (s *InMemoryCheckpointHistoryStorage) ReadCheckpointRevision(ctx context.Context, id string, revision agent.CheckpointRevision) (agent.CheckpointConversation, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return agent.CheckpointConversation{}, 0, err
	}
	if session := s.sessions[id]; session != nil {
		for _, r := range session.revisions {
			if r.id == revision {
				return cloneHistoryConversation(&r.data), session.lifetime, nil
			}
		}
	}
	return agent.CheckpointConversation{}, 0, fmt.Errorf("storage: checkpoint revision %d not found for %q", revision.ID, id)
}

// CreateCheckpointFork inserts a fresh destination without changing the
// source. Delete/recreate invalidates a lifetime; pruning alone does not.
func (s *InMemoryCheckpointHistoryStorage) CreateCheckpointFork(ctx context.Context, sourceID string, lifetime uint64, destination *agent.AgentState) error {
	if destination == nil || destination.SessionID == sourceID {
		return fmt.Errorf("storage: checkpoint fork needs a fresh destination")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	owned, err := cloneHistoryState(destination.SessionID, destination)
	if err != nil {
		return fmt.Errorf("storage: clone checkpoint fork: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if source := s.sessions[sourceID]; source == nil || source.lifetime != lifetime {
		return fmt.Errorf("storage: checkpoint fork source lifetime changed")
	}
	if s.sessions[owned.SessionID] != nil {
		return fmt.Errorf("storage: checkpoint fork destination %q already exists", owned.SessionID)
	}
	if s.sequence == math.MaxUint64 {
		return fmt.Errorf("storage: checkpoint sequence exhausted")
	}
	s.sequence++
	s.sessions[owned.SessionID] = &historySession{state: owned, lifetime: s.sequence, generation: s.sequence}
	return nil
}

var _ agent.CheckpointHistorySaver = (*InMemoryCheckpointHistoryStorage)(nil)
