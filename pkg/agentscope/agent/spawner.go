package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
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
	// Tools is the child's whole toolkit; nil or empty leaves the child with
	// no tools (the parent's toolkit is not inherited).
	Tools     []tool.Tool
	MaxIters  int
	Timeout   time.Duration
	Isolation SpawnIsolation
}

// SpawnResult is the outcome of a subagent execution.
type SpawnResult struct {
	Output    string
	TokensIn  int
	TokensOut int
	Duration  time.Duration
	Events    []event.Event
	// FinishedReason is the child reply's terminal reason (completed,
	// exceed_max_iters, ...). It is set even when Spawn returns an error, as
	// long as a terminal event was observed.
	FinishedReason types.ReplyFinishedReason
}

// Spawn creates a temporary subagent, runs it with the given task, and returns
// the result. The subagent has its own state and an empty toolkit — no tools
// unless cfg.Tools lists them — but inherits the parent's model if none is
// specified, along with the parent's thinking config (a copy, so later parent
// changes do not affect a running child).
//
// Security: when the parent has a permission context, the child receives a
// snapshot of it (rules, mode and working directories), so a tool denied in
// the parent is denied in the child too. The child runs unattended: nobody
// can answer its confirmation requests, so an Ask/Passthrough decision is
// denied immediately rather than blocking until the timeout or auto-running.
// A parent without a permission context spawns unchecked children, matching
// the parent's own posture.
//
// A child reply that ends in error, is interrupted, or whose context is
// canceled or times out fails the spawn: Spawn returns the partial result
// (output so far, usage, events, finished reason) alongside the error so the
// caller can still account for it. An exhausted iteration budget is not an
// error: the forced max-iteration summary is returned as Output with
// FinishedReason types.ReplyExceedMaxIters.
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
	opts = append(opts,
		WithReactConfig(ReactConfig{MaxIters: maxIters}),
		WithModelConfig(ModelConfig{Thinking: a.modelCfg.Thinking.clone()}))
	if a.engine != nil && a.engine.Context != nil {
		opts = append(opts, WithPermissionContext(a.engine.SnapshotContext()))
	}
	opts = append(opts, withUnattended())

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
	var replyID string
	var end *event.ReplyEndEvent
	for ev := range ch {
		result.Events = append(result.Events, ev)
		switch e := ev.(type) {
		case event.TextBlockDeltaEvent:
			lastText += e.Delta
		case event.ReplyStartEvent:
			replyID = e.ReplyID
		case event.ReplyEndEvent:
			if e.ReplyID == replyID {
				end = &e
			}
		}
	}

	result.Duration = time.Since(start)
	result.Output = lastText
	if end != nil {
		result.FinishedReason = end.FinishedReason
	}

	// Extract token usage from subagent state
	sub.mu.Lock()
	for _, msg := range sub.state.Context {
		if msg.Usage != nil {
			result.TokensIn += msg.Usage.InputTokens
			result.TokensOut += msg.Usage.OutputTokens
		}
	}
	sub.mu.Unlock()

	// A canceled context may have dropped the terminal event (emit selects
	// on ctx.Done), so check the context first, then the terminal reason.
	if err := subCtx.Err(); err != nil {
		return result, fmt.Errorf("spawn %s: %w", cfg.Name, err)
	}
	switch {
	case end == nil:
		return result, fmt.Errorf("spawn %s: reply stream closed without a terminal event", cfg.Name)
	case end.FinishedReason == types.ReplyError:
		if end.Error != nil {
			return result, fmt.Errorf("spawn %s: reply failed (%s): %s", cfg.Name, end.Error.Type, end.Error.Message)
		}
		return result, fmt.Errorf("spawn %s: reply failed", cfg.Name)
	case end.FinishedReason == types.ReplyInterrupted:
		return result, fmt.Errorf("spawn %s: reply interrupted", cfg.Name)
	}
	return result, nil
}

// AgentSpawner adapts a UnifiedAgent to the tool.Spawner interface so the spawn
// tool can launch subagents of a parent agent. The subagent inherits the
// parent's model and runs with its own context and no tools unless the spawn
// arguments pass tools: ModelResolver resolves the tool-layer
// model name (tool.SpawnConfig.Model) to a runtime model instance, and Tools
// resolves tool names (tool.SpawnConfig.Tools) to runtime tools. Both are
// optional and opt-in; requesting an override without the matching resolver
// configured, or naming an unknown model or tool, is an error. The tool result
// carries the subagent's final output; its event stream is not surfaced in
// this slice. A child reply that fails, is interrupted or is canceled fails
// the spawn (the tool layer turns the error into a tool error result); an
// exhausted iteration budget keeps the forced summary and is reported via
// SpawnResult.FinishedReason. Children inherit the parent's permission
// snapshot and thinking config; see UnifiedAgent.Spawn for the security
// policy. An allowed external tool in an unattended child still pauses for
// the host result until the spawn timeout bounds it.
//
// Definitions, when set, lets the spawn tool reference a predefined agent by
// name (SpawnConfig.Agent): the definition supplies default Name/SystemPrompt/
// MaxIters, which explicit spawn arguments override. Model and Tools overrides
// are independent of definitions and always apply when set.
type AgentSpawner struct {
	Parent      *UnifiedAgent
	Definitions map[string]AgentDefinition

	// ModelResolver resolves a model name to a runtime model instance. It is
	// only called when tool.SpawnConfig.Model is non-empty. A nil resolver
	// with a requested model name is an error; a resolver returning a nil
	// model without an error is also an error (no silent parent fallback).
	ModelResolver func(name string) (model.ChatModel, error)

	// Tools is a registry of named tools available to spawned subagents. A
	// requested tool set becomes the subagent's whole toolkit; without one the
	// subagent has no tools. Names are deduplicated by the resolved tool's
	// Name(); unknown names and nil entries are errors, and the unknown-name
	// error lists the registry's available names. A nil registry with requested
	// tools is an error.
	Tools map[string]tool.Tool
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
	resolvedModel, resolvedTools, err := s.resolveOverrides(cfg)
	if err != nil {
		return nil, err
	}
	res, err := s.Parent.Spawn(ctx, &SpawnConfig{
		Name:         name,
		SystemPrompt: systemPrompt,
		MaxIters:     maxIters,
		Timeout:      cfg.Timeout,
		Model:        resolvedModel,
		Tools:        resolvedTools,
	}, task)
	if err != nil {
		return nil, err
	}
	return &tool.SpawnResult{
		Output:         res.Output,
		TokensIn:       res.TokensIn,
		TokensOut:      res.TokensOut,
		Duration:       res.Duration,
		FinishedReason: res.FinishedReason,
	}, nil
}

// resolveOverrides turns the tool-layer model and tool names into runtime
// instances. Empty overrides yield nil values, which UnifiedAgent.Spawn treats
// as "inherit the parent model / no tools".
func (s AgentSpawner) resolveOverrides(cfg *tool.SpawnConfig) (model.ChatModel, []tool.Tool, error) {
	var resolvedModel model.ChatModel
	if cfg.Model != "" {
		if s.ModelResolver == nil {
			return nil, nil, fmt.Errorf("agent spawner: model %q requested but no ModelResolver is configured", cfg.Model)
		}
		resolved, err := s.ModelResolver(cfg.Model)
		if err != nil {
			return nil, nil, fmt.Errorf("agent spawner: resolve model %q: %w", cfg.Model, err)
		}
		if resolved == nil {
			return nil, nil, fmt.Errorf("agent spawner: model resolver returned nil for %q", cfg.Model)
		}
		resolvedModel = resolved
	}

	var resolvedTools []tool.Tool
	if len(cfg.Tools) > 0 {
		if s.Tools == nil {
			return nil, nil, fmt.Errorf("agent spawner: tools requested but no Tools registry is configured")
		}
		resolvedTools = make([]tool.Tool, 0, len(cfg.Tools))
		seen := make(map[string]bool, len(cfg.Tools))
		for _, toolName := range cfg.Tools {
			registered, ok := s.Tools[toolName]
			if !ok {
				return nil, nil, fmt.Errorf("agent spawner: unknown tool %q (%s)", toolName, availableToolNames(s.Tools))
			}
			if registered == nil {
				return nil, nil, fmt.Errorf("agent spawner: tool %q is registered as nil", toolName)
			}
			if seen[registered.Name()] {
				continue
			}
			seen[registered.Name()] = true
			resolvedTools = append(resolvedTools, registered)
		}
	}

	return resolvedModel, resolvedTools, nil
}

// availableToolNames lists the registry's names for the unknown-tool error:
// sorted and comma-separated, or a note that the registry is empty.
func availableToolNames(registry map[string]tool.Tool) string {
	if len(registry) == 0 {
		return "no tools are registered"
	}
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return "available: " + strings.Join(names, ", ")
}
