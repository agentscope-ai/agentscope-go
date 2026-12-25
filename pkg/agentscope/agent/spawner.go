package agent

import (
	"context"
	"fmt"
	"time"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// SpawnIsolation controls how isolated the subagent's execution environment is.
type SpawnIsolation int

const (
	SpawnIsolationNone     SpawnIsolation = iota // shared process
	SpawnIsolationWorktree                       // separate git worktree
)

// SpawnConfig configures a spawned subagent.
type SpawnConfig struct {
	Name         string
	SystemPrompt string
	Model        model.ChatModel
	Tools        []tool.Tool
	MaxIters     int
	Timeout      time.Duration
	Isolation    SpawnIsolation
}

// SpawnResult is the outcome of a subagent execution.
type SpawnResult struct {
	Output    string
	TokensIn  int
	TokensOut int
	Duration  time.Duration
	Events    []event.Event
}

// Spawn creates a temporary subagent, runs it with the given task, and returns
// the result. The subagent has its own state and toolkit but inherits the
// parent's model if none is specified.
func (a *UnifiedAgent) Spawn(ctx context.Context, cfg *SpawnConfig, task string) (*SpawnResult, error) {
	if cfg.Name == "" {
		cfg.Name = fmt.Sprintf("%s-sub-%s", a.name, agentscope.GenerateID()[:8])
	}

	m := cfg.Model
	if m == nil {
		m = a.model
	}

	maxIters := cfg.MaxIters
	if maxIters <= 0 {
		maxIters = defaultUnifiedMaxIters
	}

	prompt := cfg.SystemPrompt
	if prompt == "" {
		prompt = fmt.Sprintf("You are %s, a subagent spawned to handle a specific task. "+
			"Return your final answer as plain text. Be concise.", cfg.Name)
	}

	var opts []AgentOption
	if len(cfg.Tools) > 0 {
		tk := tool.NewToolkit(cfg.Tools...)
		opts = append(opts, WithToolkit(tk))
	}
	opts = append(opts, WithReactConfig(ReactConfig{MaxIters: maxIters}))

	sub := NewUnifiedAgent(cfg.Name, prompt, m, opts...)

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()

	ch, err := sub.ReplyStream(subCtx, task)
	if err != nil {
		return nil, fmt.Errorf("spawn %s: %w", cfg.Name, err)
	}

	result := &SpawnResult{}
	var lastText string
	for ev := range ch {
		result.Events = append(result.Events, ev)
		if e, ok := ev.(event.TextBlockDeltaEvent); ok {
			lastText += e.Delta
		}
	}

	result.Duration = time.Since(start)
	result.Output = lastText

	// Extract token usage from subagent state
	sub.mu.Lock()
	for _, msg := range sub.state.Context {
		if msg.Usage != nil {
			result.TokensIn += msg.Usage.InputTokens
			result.TokensOut += msg.Usage.OutputTokens
		}
	}
	sub.mu.Unlock()

	return result, nil
}

// AgentSpawner adapts a UnifiedAgent to the tool.Spawner interface so the spawn
// tool can launch subagents of a parent agent. The subagent inherits the
// parent's model and runs with its own context and a default toolkit; Model and
// Tools are runtime instances, not JSON parameters. The tool result carries the
// subagent's final output; its event stream is not surfaced in this slice.
//
// Definitions, when set, lets the spawn tool reference a predefined agent by
// name (SpawnConfig.Agent): the definition supplies default Name/SystemPrompt/
// MaxIters, which explicit spawn arguments override.
type AgentSpawner struct {
	Parent      *UnifiedAgent
	Definitions map[string]AgentDefinition
}

// Spawn implements tool.Spawner.
func (s AgentSpawner) Spawn(ctx context.Context, cfg *tool.SpawnConfig, task string) (*tool.SpawnResult, error) {
	if s.Parent == nil {
		return nil, fmt.Errorf("agent spawner: no parent agent configured")
	}
	if cfg == nil {
		cfg = &tool.SpawnConfig{}
	}
	name, systemPrompt, maxIters := cfg.Name, cfg.SystemPrompt, cfg.MaxIters
	if cfg.Agent != "" {
		def, ok := s.Definitions[cfg.Agent]
		if !ok {
			return nil, fmt.Errorf("agent spawner: unknown agent definition %q", cfg.Agent)
		}
		if name == "" {
			name = def.Name
		}
		if systemPrompt == "" {
			systemPrompt = def.SystemPrompt
		}
		if maxIters == 0 {
			maxIters = def.MaxIters
		}
	}
	res, err := s.Parent.Spawn(ctx, &SpawnConfig{
		Name:         name,
		SystemPrompt: systemPrompt,
		MaxIters:     maxIters,
		Timeout:      cfg.Timeout,
	}, task)
	if err != nil {
		return nil, err
	}
	return &tool.SpawnResult{
		Output:    res.Output,
		TokensIn:  res.TokensIn,
		TokensOut: res.TokensOut,
		Duration:  res.Duration,
	}, nil
}
