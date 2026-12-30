package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// executeSteerableAgent runs a background agent as a persistent conversation so
// it can be steered and interrupted while running (B12). Unlike the one-shot
// executeAgent path, a steerable agent stays alive after its task turn until it
// is stopped or its timeout elapses; steered input drives further turns.
func (am *AgentManager) executeSteerableAgent(subCtx context.Context, cancel context.CancelFunc, ma *ManagedAgent, m model.ChatModel, cfg *AgentConfig, task string) {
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
		opts = append(opts, agent.WithToolkit(tool.NewToolkit(cfg.Tools...)))
	}
	opts = append(opts, agent.WithReactConfig(agent.ReactConfig{MaxIters: maxIters}))
	sub := agent.NewUnifiedAgent(ma.Name, prompt, m, opts...)

	conv, err := sub.NewConversation(subCtx)
	if err != nil {
		ma.mu.Lock()
		ma.Status = AgentStatusFailed
		ma.Err = fmt.Errorf("spawn steerable %s: %w", ma.Name, err)
		ma.FinishedAt = time.Now()
		ma.mu.Unlock()
		return
	}
	ma.mu.Lock()
	ma.conv = conv
	ma.mu.Unlock()

	if err := conv.Submit(task); err != nil {
		_ = conv.Close()
		ma.mu.Lock()
		ma.Status = AgentStatusFailed
		ma.Err = fmt.Errorf("spawn steerable %s: %w", ma.Name, err)
		ma.FinishedAt = time.Now()
		ma.mu.Unlock()
		return
	}

	result := &agent.SpawnResult{}
	var lastText string
	var totalTokens int
	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for ev := range conv.Events() {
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
	}()

	<-subCtx.Done()
	_ = conv.Close()
	<-eventsDone

	result.Duration = time.Since(ma.StartedAt)
	result.Output = lastText
	if am.budget != nil && totalTokens > 0 {
		_ = am.budget.AddTokens(totalTokens)
	}
	ma.mu.Lock()
	ma.Status = AgentStatusStopped
	ma.Result = result
	ma.FinishedAt = time.Now()
	ma.mu.Unlock()
}

// Steer submits additional user input to a running steerable background agent.
// It returns an error when the agent is not steerable or not running.
func (ma *ManagedAgent) Steer(input string) error {
	ma.mu.Lock()
	conv := ma.conv
	status := ma.Status
	ma.mu.Unlock()
	if conv == nil {
		return fmt.Errorf("runtime: agent %s is not steerable", ma.ID)
	}
	if status != AgentStatusRunning {
		return fmt.Errorf("runtime: agent %s is not running", ma.ID)
	}
	return conv.Submit(input)
}

// Interrupt aborts the active turn of a steerable background agent and reports
// whether a turn was running. Pending steered input is retained.
func (ma *ManagedAgent) Interrupt() bool {
	ma.mu.Lock()
	conv := ma.conv
	ma.mu.Unlock()
	if conv == nil {
		return false
	}
	return conv.Interrupt()
}

// Steer submits input to the running steerable agent with the given ID.
func (am *AgentManager) Steer(id, input string) error {
	ma, ok := am.Get(id)
	if !ok {
		return fmt.Errorf("agent %s not found", id)
	}
	return ma.Steer(input)
}

// Interrupt aborts the active turn of the steerable agent with the given ID.
func (am *AgentManager) Interrupt(id string) (bool, error) {
	ma, ok := am.Get(id)
	if !ok {
		return false, fmt.Errorf("agent %s not found", id)
	}
	return ma.Interrupt(), nil
}
