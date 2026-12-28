package runtime

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/logging"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// AgentRecordStore is the persistence surface used by a managed-agent manager
// (B12). It is the agent-record subset of storage.FullStorage, so any full
// storage implementation satisfies it.
type AgentRecordStore interface {
	SaveAgent(ctx context.Context, record *storage.AgentRecord) error
	LoadAgent(ctx context.Context, userID, id string) (*storage.AgentRecord, error)
	ListAgents(ctx context.Context, userID string) ([]*storage.AgentRecord, error)
	DeleteAgent(ctx context.Context, userID, id string) error
}

// AgentResolver resolves a live model and tools from a persisted record during
// restart recovery. Live model and tool objects are not serializable, so the
// host supplies this to reconstruct them from ModelName/ToolGroups. Returning
// an error fails recovery of that agent.
type AgentResolver func(ctx context.Context, rec *storage.AgentRecord) (model.ChatModel, []tool.Tool, error)

// NewPersistentAgentManager creates an AgentManager that persists managed
// agents to store under userID. Persistence failures are logged, never fatal.
// store may be nil, in which case the manager behaves like NewAgentManager.
func NewPersistentAgentManager(budget *BudgetTracker, hooks *SessionHookManager, store AgentRecordStore, userID string) *AgentManager {
	am := NewAgentManager(budget, hooks)
	am.store = store
	am.userID = userID
	return am
}

// persist writes the current state of ma to the store as an AgentRecord. It is
// a no-op when persistence is disabled. Errors are logged so a persistence
// failure cannot kill an in-flight agent.
func (am *AgentManager) persist(ma *ManagedAgent) {
	if am.store == nil {
		return
	}
	ma.mu.Lock()
	rec := &storage.AgentRecord{
		ID:           ma.ID,
		UserID:       ma.userID,
		Name:         ma.Name,
		SystemPrompt: ma.Config.SystemPrompt,
		ModelName:    ma.Config.ModelName,
		ToolGroups:   slices.Clone(ma.Config.ToolGroups),
		CreatedAt:    ma.StartedAt,
		Runtime: &storage.AgentRuntimeRecord{
			Task:           ma.task,
			Background:     ma.Config.Background,
			Steerable:      ma.Config.Steerable,
			Status:         ma.Status.String(),
			MaxIters:       ma.Config.MaxIters,
			TimeoutSeconds: int(ma.Config.Timeout / time.Second),
		},
	}
	if ma.Result != nil {
		rec.Runtime.Output = ma.Result.Output
	}
	ma.mu.Unlock()
	if err := am.store.SaveAgent(context.Background(), rec); err != nil {
		logging.Warn("agent manager persist failed", "agent_id", rec.ID, "err", err)
	}
}

// Recover restores managed agents persisted under the manager's user scope.
// Terminal agents (done/failed/stopped) are reconstructed as finished handles.
// A background agent still marked running was interrupted by a restart: with a
// resolver it is re-run from its task (not exactly-once), and without one it is
// reconstructed as stopped. Records without runtime state are plain
// configuration and are skipped. Agents already tracked are left untouched.
func (am *AgentManager) Recover(ctx context.Context, resolver AgentResolver) ([]*ManagedAgent, error) {
	if am.store == nil {
		return nil, fmt.Errorf("runtime: agent manager has no persistence store")
	}
	records, err := am.store.ListAgents(ctx, am.userID)
	if err != nil {
		return nil, fmt.Errorf("runtime: list agents for recovery: %w", err)
	}
	var recovered []*ManagedAgent
	for _, rec := range records {
		if rec == nil || rec.Runtime == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return recovered, err
		}
		am.mu.RLock()
		_, exists := am.agents[rec.ID]
		am.mu.RUnlock()
		if exists {
			continue
		}
		ma, err := am.recoverOne(ctx, rec, resolver)
		if err != nil {
			return recovered, err
		}
		recovered = append(recovered, ma)
	}
	return recovered, nil
}

func (am *AgentManager) recoverOne(ctx context.Context, rec *storage.AgentRecord, resolver AgentResolver) (*ManagedAgent, error) {
	cfg := AgentConfig{
		Name:         rec.Name,
		SystemPrompt: rec.SystemPrompt,
		ModelName:    rec.ModelName,
		ToolGroups:   slices.Clone(rec.ToolGroups),
		MaxIters:     rec.Runtime.MaxIters,
		Timeout:      time.Duration(rec.Runtime.TimeoutSeconds) * time.Second,
		Background:   rec.Runtime.Background,
		Steerable:    rec.Runtime.Steerable,
		UserID:       rec.UserID,
	}
	status := parseAgentStatus(rec.Runtime.Status)

	// A running background agent can be re-driven when a resolver is available.
	if status == AgentStatusRunning && cfg.Background && resolver != nil {
		return am.rerunRecovered(ctx, rec, &cfg, resolver)
	}

	// Otherwise reconstruct a terminal handle. A running agent without a
	// resolver was interrupted by the restart and is reported as stopped.
	if status == AgentStatusRunning {
		status = AgentStatusStopped
	}
	ma := &ManagedAgent{
		ID:         rec.ID,
		Name:       rec.Name,
		Config:     cfg,
		Status:     status,
		StartedAt:  rec.CreatedAt,
		FinishedAt: rec.UpdatedAt,
		task:       rec.Runtime.Task,
		userID:     rec.UserID,
		done:       closedDone(),
	}
	if rec.Runtime.Output != "" {
		ma.Result = &agent.SpawnResult{Output: rec.Runtime.Output}
	}
	if status == AgentStatusStopped && rec.Runtime.Status == AgentStatusRunning.String() {
		ma.Err = fmt.Errorf("runtime: agent interrupted by restart")
	}
	am.mu.Lock()
	am.agents[rec.ID] = ma
	am.mu.Unlock()
	return ma, nil
}

func (am *AgentManager) rerunRecovered(ctx context.Context, rec *storage.AgentRecord, cfg *AgentConfig, resolver AgentResolver) (*ManagedAgent, error) {
	m, tools, err := resolver(ctx, rec)
	if err != nil {
		return nil, fmt.Errorf("runtime: resolve recovered agent %q: %w", rec.ID, err)
	}
	cfg.Model = m
	cfg.Tools = tools
	if am.budget != nil {
		if err := am.budget.AcquireAgent(); err != nil {
			return nil, fmt.Errorf("runtime: recover agent budget: %w", err)
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	ma := &ManagedAgent{
		ID:        rec.ID,
		Name:      rec.Name,
		Config:    *cfg,
		Status:    AgentStatusRunning,
		StartedAt: time.Now(),
		task:      rec.Runtime.Task,
		userID:    rec.UserID,
		done:      make(chan struct{}),
		cancel:    cancel,
	}
	am.mu.Lock()
	am.agents[rec.ID] = ma
	am.mu.Unlock()
	if am.hooks != nil {
		_ = am.hooks.Fire(HookSubagentStart, map[string]any{
			"agent_id":   ma.ID,
			"agent_name": ma.Name,
			"task":       ma.task,
			"recovered":  true,
		})
	}
	if cfg.Steerable {
		go am.executeSteerableAgent(subCtx, cancel, ma, m, cfg, ma.task)
	} else {
		go am.executeAgent(subCtx, cancel, ma, m, cfg, ma.task)
	}
	am.persist(ma)
	return ma, nil
}

func parseAgentStatus(name string) AgentStatus {
	switch name {
	case AgentStatusDone.String():
		return AgentStatusDone
	case AgentStatusFailed.String():
		return AgentStatusFailed
	case AgentStatusStopped.String():
		return AgentStatusStopped
	default:
		return AgentStatusRunning
	}
}

func closedDone() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
