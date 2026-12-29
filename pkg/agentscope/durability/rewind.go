// Package durability binds agent conversation checkpoints to workspace
// file-state snapshots so a single checkpoint can rewind both (B3).
//
// The conversation half is an ordinary agent checkpoint persisted through an
// agent.StateSaver; the file half is a labeled shadow snapshot in a
// workspace.FileHistory. A RewindCoordinator keeps the binding between them and
// restores both on demand. It also implements tool.Rewinder so the rewind can
// be exposed to a model as a tool.
package durability

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/workspace"
)

// RewindCoordinator binds checkpoint IDs to a conversation session and a
// workspace shadow-snapshot label, and rewinds both to a checkpoint.
//
// It is safe for concurrent use. Bindings are bounded; capturing or binding a
// new checkpoint at capacity evicts the oldest binding (the underlying shadow
// snapshot is left to the FileHistory's own eviction). Restoring conversation
// state returns the persisted agent.AgentState for the host to apply via
// agent.NewUnifiedAgent(..., agent.WithState(state)); the file half is restored
// in place.
type RewindCoordinator struct {
	saver       agent.StateSaver
	history     *workspace.FileHistory
	maxBindings int

	mu       sync.Mutex
	order    []string
	bindings map[string]binding
}

type binding struct {
	sessionID string
	label     string
}

// RewindOption configures a RewindCoordinator.
type RewindOption func(*RewindCoordinator)

// WithMaxBindings bounds the number of retained checkpoint bindings. n must be
// positive; non-positive values are ignored. The default is 64.
func WithMaxBindings(n int) RewindOption {
	return func(c *RewindCoordinator) {
		if n > 0 {
			c.maxBindings = n
		}
	}
}

// NewRewindCoordinator creates a coordinator over a conversation checkpoint
// store and a workspace file history. Both must be non-nil.
func NewRewindCoordinator(saver agent.StateSaver, history *workspace.FileHistory, opts ...RewindOption) (*RewindCoordinator, error) {
	if saver == nil {
		return nil, fmt.Errorf("durability: nil StateSaver")
	}
	if history == nil {
		return nil, fmt.Errorf("durability: nil FileHistory")
	}
	c := &RewindCoordinator{
		saver:       saver,
		history:     history,
		maxBindings: 64,
		bindings:    make(map[string]binding),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

var _ tool.Rewinder = (*RewindCoordinator)(nil)

// Capture records a pre-edit shadow snapshot of paths under checkpointID and
// binds checkpointID to the conversation sessionID. The host should save the
// agent checkpoint for sessionID at the same boundary. Capturing a new
// checkpoint at capacity evicts the oldest binding.
func (c *RewindCoordinator) Capture(ctx context.Context, checkpointID, sessionID string, paths []string) error {
	if checkpointID == "" || sessionID == "" {
		return fmt.Errorf("durability: checkpoint id and session id are required")
	}
	if err := c.history.Capture(ctx, checkpointID, paths); err != nil {
		return err
	}
	c.bind(ctx, checkpointID, binding{sessionID: sessionID, label: checkpointID})
	return nil
}

// Bind associates checkpointID with a conversation sessionID and an existing
// shadow-snapshot label without capturing a new snapshot. The label must already
// exist in the FileHistory.
func (c *RewindCoordinator) Bind(checkpointID, sessionID, label string) error {
	if checkpointID == "" || sessionID == "" || label == "" {
		return fmt.Errorf("durability: checkpoint id, session id and label are required")
	}
	if !c.history.Has(label) {
		return fmt.Errorf("%w: %q", workspace.ErrSnapshotNotFound, label)
	}
	c.bind(context.Background(), checkpointID, binding{sessionID: sessionID, label: label})
	return nil
}

func (c *RewindCoordinator) bind(_ context.Context, checkpointID string, b binding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.bindings[checkpointID]; !exists {
		if len(c.order) >= c.maxBindings {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.bindings, oldest)
		}
		c.order = append(c.order, checkpointID)
	}
	c.bindings[checkpointID] = b
}

// RewindState restores the workspace files bound to checkpointID and returns the
// persisted conversation state for the host to apply. The returned state is the
// checkpoint's agent.AgentState; apply it with agent.WithState on a rebuilt
// agent. On a file-restore error it returns the state, the files restored so far
// and the error.
func (c *RewindCoordinator) RewindState(ctx context.Context, checkpointID string) (*agent.AgentState, []string, error) {
	c.mu.Lock()
	b, ok := c.bindings[checkpointID]
	c.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("durability: no binding for checkpoint %q", checkpointID)
	}
	state, err := agent.LoadCheckpoint(ctx, c.saver, b.sessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("durability: load conversation checkpoint: %w", err)
	}
	changed, err := c.history.Restore(ctx, b.label)
	if err != nil {
		return state, changed, err
	}
	return state, changed, nil
}

// Rewind implements tool.Rewinder. It restores both conversation and file state
// to checkpointID and reports the outcome.
func (c *RewindCoordinator) Rewind(ctx context.Context, checkpointID string) (*tool.RewindReport, error) {
	state, changed, err := c.RewindState(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	return &tool.RewindReport{
		CheckpointID:         checkpointID,
		RestoredFiles:        changed,
		ConversationRestored: state != nil,
	}, nil
}

// Drop removes a checkpoint binding. It does not drop the underlying shadow
// snapshot. It is a no-op for an unknown checkpoint.
func (c *RewindCoordinator) Drop(checkpointID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.bindings[checkpointID]; !ok {
		return
	}
	delete(c.bindings, checkpointID)
	c.order = slices.DeleteFunc(c.order, func(candidate string) bool { return candidate == checkpointID })
}

// Len returns the number of retained checkpoint bindings.
func (c *RewindCoordinator) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.order)
}
