package runtime

import (
	"context"
	"fmt"
	"sync"
	"time"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// AgentStatus represents the lifecycle state of a managed agent.
type AgentStatus int

const (
	AgentStatusRunning AgentStatus = iota
	AgentStatusDone
	AgentStatusFailed
	AgentStatusStopped
	// AgentStatusQueued marks a background agent waiting for a concurrency
	// slot in a priority-enabled AgentManager. It holds no budget slot and
	// has not started executing.
	AgentStatusQueued
)

var agentStatusNames = [...]string{"running", "done", "failed", "stopped", "queued"}

func (s AgentStatus) String() string {
	if int(s) < len(agentStatusNames) {
		return agentStatusNames[s]
	}
	return "unknown"
}

// AgentConfig configures a spawned managed agent.
type AgentConfig struct {
	Name         string
	SystemPrompt string
	Model        model.ChatModel
	Tools        []tool.Tool
	MaxIters     int
	Timeout      time.Duration
	Background   bool
	// Priority orders background spawns waiting for a concurrency slot in a
	// priority-enabled AgentManager (NewPriorityAgentManager): higher values
	// are admitted first, ties in spawn order. Ignored by managers without a
	// priority queue and by synchronous spawns. The zero value is the lowest
	// priority used in practice; negative values are allowed and order below
	// zero.
	Priority int
	// Steerable opts a background agent into a persistent conversation so it
	// can be steered (Submit) and interrupted while running (B12). It is
	// ignored for synchronous agents. A steerable agent runs until stopped or
	// its timeout elapses.
	Steerable bool
	// ModelName and ToolGroups are optional persistence metadata used to
	// resolve a model and tools on restart recovery. They do not affect
	// execution, which uses the live Model and Tools.
	ModelName  string
	ToolGroups []string
	// UserID optionally overrides the manager's user scope for persistence.
	UserID string
}

// ManagedAgent tracks the full lifecycle of a spawned subagent.
type ManagedAgent struct {
	ID         string
	Name       string
	Config     AgentConfig
	Status     AgentStatus
	StartedAt  time.Time
	FinishedAt time.Time
	Result     *agent.SpawnResult
	Err        error

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}

	// Persistence and steering state (B12). conv is non-nil only for a
	// steerable background agent; task and userID support recovery.
	conv   *agent.Conversation
	task   string
	userID string
}

// Wait blocks until the agent finishes or ctx is canceled.
func (ma *ManagedAgent) Wait(ctx context.Context) error {
	select {
	case <-ma.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ManagedAgentInfo is a read-only snapshot of a ManagedAgent's state.
type ManagedAgentInfo struct {
	ID         string
	Name       string
	Status     AgentStatus
	StartedAt  time.Time
	FinishedAt time.Time
	Result     *agent.SpawnResult
	Err        error
}

// Info returns a thread-safe snapshot of the agent's current state.
func (ma *ManagedAgent) Info() ManagedAgentInfo {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	return ManagedAgentInfo{
		ID:         ma.ID,
		Name:       ma.Name,
		Status:     ma.Status,
		StartedAt:  ma.StartedAt,
		FinishedAt: ma.FinishedAt,
		Result:     ma.Result,
		Err:        ma.Err,
	}
}

// defaultMaxQueuedAgents bounds the priority wait queue when the constructor
// is given a non-positive limit.
const defaultMaxQueuedAgents = 128

// AgentManager manages the lifecycle of spawned subagents, integrating with
// BudgetTracker for concurrency limits and SessionHookManager for lifecycle
// notifications.
type AgentManager struct {
	mu     sync.RWMutex
	agents map[string]*ManagedAgent
	budget *BudgetTracker
	hooks  *SessionHookManager

	// Priority wait queue (opt-in via NewPriorityAgentManager). All fields
	// are guarded by mu. queued is bounded by maxQueued; queueSeq breaks
	// priority ties in spawn order. shuttingDown counts active StopAll calls;
	// while positive, freed slots admit no queued executor.
	queueEnabled bool
	maxQueued    int
	queued       []*queuedAgent
	queueSeq     uint64
	shuttingDown int

	// Optional persistence (B12). store is nil unless persistence is enabled.
	store  AgentRecordStore
	userID string
}

// queuedAgent is a background spawn waiting for a concurrency slot. cfg is a
// private copy so caller mutation after Spawn cannot race the executor.
type queuedAgent struct {
	ma       *ManagedAgent
	model    model.ChatModel
	cfg      *AgentConfig
	task     string
	ctx      context.Context
	priority int
	seq      uint64
}

// NewAgentManager creates a new AgentManager. Both budget and hooks may be nil
// if those features are not needed. Spawns fail fast with ErrBudgetExceeded
// when the concurrency budget is saturated; use NewPriorityAgentManager to
// queue background spawns by priority instead.
func NewAgentManager(budget *BudgetTracker, hooks *SessionHookManager) *AgentManager {
	return &AgentManager{
		agents: make(map[string]*ManagedAgent),
		budget: budget,
		hooks:  hooks,
	}
}

// NewPriorityAgentManager creates an AgentManager whose background spawns wait
// in a bounded priority queue when the concurrency budget is saturated,
// instead of failing with ErrBudgetExceeded. Higher AgentConfig.Priority is
// admitted first; equal priorities are admitted in spawn order. A queued
// agent holds no budget slot, reports AgentStatusQueued, and starts (Status
// Running, StartedAt, timeout clock) only when admitted; its parent context
// canceling while queued is observed at admission or via Stop. The queue holds
// at most maxQueued waiters; a spawn that would exceed the bound fails with
// ErrBudgetExceeded. maxQueued <= 0 selects defaultMaxQueuedAgents (128).
//
// Synchronous spawns keep the fail-fast budget behavior and do not queue.
// HookSubagentStart/End fire only for agents that actually start executing;
// a queued agent stopped before admission fires neither.
func NewPriorityAgentManager(budget *BudgetTracker, hooks *SessionHookManager, maxQueued int) *AgentManager {
	am := NewAgentManager(budget, hooks)
	am.queueEnabled = true
	if maxQueued <= 0 {
		maxQueued = defaultMaxQueuedAgents
	}
	am.maxQueued = maxQueued
	return am
}

// Spawn creates and runs a subagent. If cfg.Background is true, the agent runs
// asynchronously and Spawn returns immediately. Otherwise, Spawn blocks until
// the agent completes.
//
// parentModel is used as the model when cfg.Model is nil.
func (am *AgentManager) Spawn(ctx context.Context, parentModel model.ChatModel, cfg *AgentConfig, task string) (*ManagedAgent, error) {
	if am.queueEnabled && cfg.Background {
		return am.spawnQueued(ctx, parentModel, cfg, task)
	}

	if am.budget != nil {
		if err := am.budget.AcquireAgent(); err != nil {
			return nil, fmt.Errorf("agent budget exceeded: %w", err)
		}
	}

	id := agentscope.GenerateID()
	name := cfg.Name
	if name == "" {
		name = "agent-" + id[:8]
	}

	userID := cfg.UserID
	if userID == "" {
		userID = am.userID
	}
	ma := &ManagedAgent{
		ID:        id,
		Name:      name,
		Config:    *cfg,
		Status:    AgentStatusRunning,
		StartedAt: time.Now(),
		done:      make(chan struct{}),
		task:      task,
		userID:    userID,
	}

	am.mu.Lock()
	am.agents[id] = ma
	am.mu.Unlock()
	am.persist(ma)

	if am.hooks != nil {
		_ = am.hooks.Fire(HookSubagentStart, map[string]any{
			"agent_id":   id,
			"agent_name": name,
			"task":       task,
		})
	}

	m := cfg.Model
	if m == nil {
		m = parentModel
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	ma.mu.Lock()
	ma.cancel = cancel
	ma.mu.Unlock()

	if cfg.Background {
		if cfg.Steerable {
			go am.executeSteerableAgent(subCtx, cancel, ma, m, cfg, task)
			return ma, nil
		}
		go am.executeAgent(subCtx, cancel, ma, m, cfg, task)
		return ma, nil
	}

	am.executeAgent(subCtx, cancel, ma, m, cfg, task)
	return ma, nil
}

// spawnQueued registers a background spawn in the priority wait queue and
// admits as many waiters as concurrency slots allow, in priority order. When a
// slot is free the new agent is admitted before Spawn returns, matching the
// plain manager's immediate-start behavior.
func (am *AgentManager) spawnQueued(ctx context.Context, parentModel model.ChatModel, cfg *AgentConfig, task string) (*ManagedAgent, error) {
	m := cfg.Model
	if m == nil {
		m = parentModel
	}

	id := agentscope.GenerateID()
	name := cfg.Name
	if name == "" {
		name = "agent-" + id[:8]
	}

	ma := &ManagedAgent{
		ID:     id,
		Name:   name,
		Config: *cfg,
		Status: AgentStatusQueued,
		done:   make(chan struct{}),
	}

	cfgCopy := *cfg
	waiter := &queuedAgent{
		ma:       ma,
		model:    m,
		cfg:      &cfgCopy,
		task:     task,
		ctx:      ctx,
		priority: cfg.Priority,
	}

	am.mu.Lock()
	am.admitQueuedLocked()
	if len(am.queued) >= am.maxQueued {
		am.mu.Unlock()
		return nil, fmt.Errorf("agent queue full (%d waiting): %w", am.maxQueued, agenterrors.ErrBudgetExceeded)
	}
	am.agents[id] = ma
	am.queueSeq++
	waiter.seq = am.queueSeq
	am.queued = append(am.queued, waiter)
	am.admitQueuedLocked()
	am.mu.Unlock()
	return ma, nil
}

// admitQueued admits queued agents after a concurrency slot was released.
func (am *AgentManager) admitQueued() {
	am.mu.Lock()
	defer am.mu.Unlock()
	am.admitQueuedLocked()
}

// admitQueuedLocked starts queued agents in priority order (highest priority
// first, ties in spawn order) while concurrency slots are available. am.mu
// must be held. A waiter whose parent context is already canceled is reaped as
// Stopped without consuming a slot. While StopAll is draining, nothing is
// admitted: a slot freed by a stopped agent must not start an executor
// StopAll is about to stop.
func (am *AgentManager) admitQueuedLocked() {
	if am.shuttingDown > 0 {
		return
	}
	for len(am.queued) > 0 {
		best := 0
		for idx, waiter := range am.queued {
			current := am.queued[best]
			if waiter.priority > current.priority ||
				(waiter.priority == current.priority && waiter.seq < current.seq) {
				best = idx
			}
		}
		waiter := am.queued[best]
		if am.budget != nil {
			if err := am.budget.AcquireAgent(); err != nil {
				return
			}
		}
		am.queued = append(am.queued[:best], am.queued[best+1:]...)
		if waiter.ctx.Err() != nil {
			if am.budget != nil {
				am.budget.ReleaseAgent()
			}
			waiter.ma.mu.Lock()
			waiter.ma.Status = AgentStatusStopped
			waiter.ma.FinishedAt = time.Now()
			waiter.ma.mu.Unlock()
			close(waiter.ma.done)
			continue
		}
		am.startQueuedLocked(waiter)
	}
}

// startQueuedLocked transitions a waiter to Running and launches its executor.
// The timeout clock starts here, at admission, not at enqueue. am.mu must be
// held.
func (am *AgentManager) startQueuedLocked(waiter *queuedAgent) {
	timeout := waiter.cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	subCtx, cancel := context.WithTimeout(waiter.ctx, timeout)
	waiter.ma.mu.Lock()
	waiter.ma.Status = AgentStatusRunning
	waiter.ma.StartedAt = time.Now()
	waiter.ma.cancel = cancel
	waiter.ma.mu.Unlock()
	go am.runQueued(waiter, subCtx, cancel)
}

// runQueued fires the start hook and executes an admitted waiter, honoring
// cfg.Steerable exactly like the immediate-start Spawn path. Running in its
// own goroutine keeps Start ahead of End without firing hooks under am.mu.
func (am *AgentManager) runQueued(waiter *queuedAgent, subCtx context.Context, cancel context.CancelFunc) {
	if am.hooks != nil {
		_ = am.hooks.Fire(HookSubagentStart, map[string]any{
			"agent_id":   waiter.ma.ID,
			"agent_name": waiter.ma.Name,
			"task":       waiter.task,
		})
	}
	if waiter.cfg.Steerable {
		am.executeSteerableAgent(subCtx, cancel, waiter.ma, waiter.model, waiter.cfg, waiter.task)
		return
	}
	am.executeAgent(subCtx, cancel, waiter.ma, waiter.model, waiter.cfg, waiter.task)
}

func (am *AgentManager) executeAgent(subCtx context.Context, cancel context.CancelFunc, ma *ManagedAgent, m model.ChatModel, cfg *AgentConfig, task string) {
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			ma.mu.Lock()
			ma.Status = AgentStatusFailed
			ma.Err = fmt.Errorf("panic: %v", r)
			ma.FinishedAt = time.Now()
			ma.mu.Unlock()
		}

		if am.budget != nil {
			am.budget.ReleaseAgent()
		}
		if am.hooks != nil {
			ma.mu.Lock()
			status := ma.Status
			ma.mu.Unlock()
			_ = am.hooks.Fire(HookSubagentEnd, map[string]any{
				"agent_id":   ma.ID,
				"agent_name": ma.Name,
				"status":     status.String(),
			})
		}
		am.persist(ma)
		close(ma.done)
		if am.queueEnabled {
			am.admitQueued()
		}
	}()

	maxIters := cfg.MaxIters
	if maxIters <= 0 {
		maxIters = 20
	}

	prompt := cfg.SystemPrompt
	if prompt == "" {
		prompt = fmt.Sprintf("You are %s, a subagent spawned to handle a specific task. "+
			"Return your final answer as plain text. Be concise.", ma.Name)
	}

	var opts []agent.AgentOption
	if len(cfg.Tools) > 0 {
		tk := tool.NewToolkit(cfg.Tools...)
		opts = append(opts, agent.WithToolkit(tk))
	}
	opts = append(opts, agent.WithReactConfig(agent.ReactConfig{MaxIters: maxIters}))

	sub := agent.NewUnifiedAgent(ma.Name, prompt, m, opts...)

	start := time.Now()
	ch, err := sub.ReplyStream(subCtx, task)
	if err != nil {
		ma.mu.Lock()
		ma.Status = AgentStatusFailed
		ma.Err = fmt.Errorf("spawn %s: %w", ma.Name, err)
		ma.FinishedAt = time.Now()
		ma.mu.Unlock()
		return
	}

	result := &agent.SpawnResult{}
	var lastText string
	var totalTokens int
	for ev := range ch {
		result.Events = append(result.Events, ev)
		if e, ok := ev.(event.TextBlockDeltaEvent); ok {
			lastText += e.Delta
		}
		if e, ok := ev.(event.ModelCallEndEvent); ok {
			result.TokensIn += e.InputTokens
			result.TokensOut += e.OutputTokens
			totalTokens += e.InputTokens + e.OutputTokens
		}
	}
	result.Duration = time.Since(start)
	result.Output = lastText

	if am.budget != nil && totalTokens > 0 {
		_ = am.budget.AddTokens(totalTokens)
	}

	ma.mu.Lock()
	if subCtx.Err() != nil {
		ma.Status = AgentStatusStopped
	} else {
		ma.Status = AgentStatusDone
	}
	ma.Result = result
	ma.FinishedAt = time.Now()
	ma.mu.Unlock()
}

// Stop cancels a running agent and waits up to 5 seconds for it to finish.
// A queued agent is removed from the wait queue and marked Stopped without
// ever executing.
func (am *AgentManager) Stop(id string) error {
	am.mu.RLock()
	ma, ok := am.agents[id]
	am.mu.RUnlock()
	if !ok {
		return fmt.Errorf("agent %s not found", id)
	}

	am.mu.Lock()
	for idx, waiter := range am.queued {
		if waiter.ma.ID != id {
			continue
		}
		am.queued = append(am.queued[:idx], am.queued[idx+1:]...)
		ma.mu.Lock()
		ma.Status = AgentStatusStopped
		ma.FinishedAt = time.Now()
		ma.mu.Unlock()
		am.mu.Unlock()
		close(ma.done)
		return nil
	}
	am.mu.Unlock()

	ma.mu.Lock()
	if ma.Status != AgentStatusRunning {
		ma.mu.Unlock()
		return nil
	}
	cancel := ma.cancel
	ma.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	ctx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	return ma.Wait(ctx)
}

// Get returns the live managed-agent handle with the given ID, for control
// operations (Wait, etc.). Do NOT read its mutable fields (Status/Result/Err/
// FinishedAt) directly — those are written by the background goroutine; use
// ManagedAgent.Info() for a race-free snapshot (as List does).
func (am *AgentManager) Get(id string) (*ManagedAgent, bool) {
	am.mu.RLock()
	defer am.mu.RUnlock()
	ma, ok := am.agents[id]
	return ma, ok
}

// List returns a snapshot of all managed agents.
func (am *AgentManager) List() []*ManagedAgentInfo {
	am.mu.RLock()
	defer am.mu.RUnlock()
	infos := make([]*ManagedAgentInfo, 0, len(am.agents))
	for _, ma := range am.agents {
		info := ma.Info()
		infos = append(infos, &info)
	}
	return infos
}

// ActiveCount returns the number of agents currently running. Queued agents
// hold no concurrency slot and are not counted.
func (am *AgentManager) ActiveCount() int {
	am.mu.RLock()
	defer am.mu.RUnlock()
	count := 0
	for _, ma := range am.agents {
		ma.mu.Lock()
		if ma.Status == AgentStatusRunning {
			count++
		}
		ma.mu.Unlock()
	}
	return count
}

// QueuedCount returns the number of background agents waiting for a
// concurrency slot. It is always zero for managers without a priority queue.
func (am *AgentManager) QueuedCount() int {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return len(am.queued)
}

// WaitAll blocks until all managed agents have finished or ctx is canceled.
func (am *AgentManager) WaitAll(ctx context.Context) {
	am.mu.RLock()
	agents := make([]*ManagedAgent, 0, len(am.agents))
	for _, ma := range am.agents {
		agents = append(agents, ma)
	}
	am.mu.RUnlock()

	for _, ma := range agents {
		select {
		case <-ma.done:
		case <-ctx.Done():
			return
		}
	}
}

// StopAll cancels all running agents and removes all queued agents. While it
// drains, freed concurrency slots admit no queued executor, so an agent
// queued when StopAll began is stopped without ever starting. Agents spawned
// after the shutdown batch was collected are not stopped by it: they are
// admitted once StopAll returns, and the manager stays usable.
func (am *AgentManager) StopAll() {
	am.mu.Lock()
	am.shuttingDown++
	am.mu.Unlock()

	am.mu.RLock()
	ids := make([]string, 0, len(am.agents))
	for id, ma := range am.agents {
		ma.mu.Lock()
		stoppable := ma.Status == AgentStatusRunning || ma.Status == AgentStatusQueued
		ma.mu.Unlock()
		if stoppable {
			ids = append(ids, id)
		}
	}
	am.mu.RUnlock()

	for _, id := range ids {
		_ = am.Stop(id)
	}

	am.mu.Lock()
	am.shuttingDown--
	am.admitQueuedLocked()
	am.mu.Unlock()
}
