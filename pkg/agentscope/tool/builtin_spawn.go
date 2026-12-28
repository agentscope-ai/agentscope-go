package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

var spawnSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"prompt": {
			"type": "string",
			"description": "The task for the subagent to perform"
		},
		"description": {
			"type": "string",
			"description": "A short (3-5 word) description of the task"
		},
		"system_prompt": {
			"type": "string",
			"description": "Optional system prompt for the subagent"
		},
		"max_iters": {
			"type": "integer",
			"description": "Optional maximum reasoning-acting iterations for the subagent (uses the agent default when omitted)"
		},
		"agent": {
			"type": "string",
			"description": "Optional name of a predefined agent definition to spawn; its prompt and iteration budget are used as defaults"
		},
		"model": {
			"type": "string",
			"description": "Optional name of the model to run the subagent with, resolved by the host spawner; the parent model is inherited when omitted"
		},
		"tools": {
			"type": "array",
			"items": {"type": "string"},
			"description": "Optional names of tools to give the subagent, resolved by the host spawner's registry; the subagent has no tools unless names are passed here. An unknown name fails with the available names listed."
		}
	},
	"required": ["prompt"]
}`)

// Spawner is the interface used by the spawn tool to create subagents.
// Implemented by agent.AgentSpawner, which adapts *agent.UnifiedAgent.
type Spawner interface {
	Spawn(ctx context.Context, cfg *SpawnConfig, task string) (*SpawnResult, error)
}

// SpawnConfig mirrors agent.SpawnConfig for the tool layer. Model and Tools
// are names, not runtime instances: the Spawner resolves them (see
// agent.AgentSpawner.ModelResolver and agent.AgentSpawner.Tools). Empty values
// inherit the parent agent's model; empty Tools leaves the subagent with no
// tools. MaxIters is serializable and forwarded by the built-in adapter.
type SpawnConfig struct {
	Name         string
	SystemPrompt string
	Timeout      time.Duration
	MaxIters     int
	Agent        string
	Model        string
	Tools        []string
}

// SpawnResult mirrors agent.SpawnResult for the tool layer.
type SpawnResult struct {
	Output    string
	TokensIn  int
	TokensOut int
	Duration  time.Duration
	// FinishedReason is the subagent reply's terminal reason. An exhausted
	// iteration budget (types.ReplyExceedMaxIters) is a successful spawn whose
	// Output is the forced max-iteration summary; failures are returned as
	// errors from Spawner.Spawn instead.
	FinishedReason types.ReplyFinishedReason
}

type spawnTool struct {
	BaseTool
	spawner Spawner
}

// SpawnOption configures the spawn tool.
type SpawnOption func(*spawnTool)

// WithSpawner sets the Spawner implementation.
func WithSpawner(s Spawner) SpawnOption {
	return func(t *spawnTool) { t.spawner = s }
}

func (t *spawnTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	prompt, _ := args["prompt"].(string)
	if prompt == "" {
		return NewErrorResponse(fmt.Errorf("prompt is required")), nil
	}

	if t.spawner == nil {
		return NewErrorResponse(fmt.Errorf("no spawner configured")), nil
	}

	systemPrompt, _ := args["system_prompt"].(string)
	maxIters := toInt(args["max_iters"])
	if maxIters < 0 {
		maxIters = 0
	}
	agentName, _ := args["agent"].(string)
	modelName, _ := args["model"].(string)

	var toolNames []string
	if rawTools, ok := args["tools"]; ok && rawTools != nil {
		names, err := toStringSliceStrict(rawTools)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("tools: %w", err)), nil
		}
		toolNames = names
	}

	cfg := &SpawnConfig{
		SystemPrompt: systemPrompt,
		MaxIters:     maxIters,
		Agent:        agentName,
		Model:        modelName,
		Tools:        toolNames,
	}

	result, err := t.spawner.Spawn(ctx, cfg, prompt)
	if err != nil {
		return NewErrorResponse(err), nil
	}

	out := map[string]any{
		"output":      result.Output,
		"tokens_in":   result.TokensIn,
		"tokens_out":  result.TokensOut,
		"duration_ms": result.Duration.Milliseconds(),
	}
	if result.FinishedReason != "" {
		out["finished_reason"] = string(result.FinishedReason)
	}
	b, _ := json.Marshal(out)
	return NewTextResponse(string(b)), nil
}

// SpawnTool returns a tool that spawns subagents to handle tasks.
func SpawnTool(opts ...SpawnOption) Tool {
	t := &spawnTool{
		BaseTool: BaseTool{
			ToolName:        "Agent",
			ToolDescription: "Launch a subagent to handle a complex task. The subagent runs with its own context and returns the result. It gets no tools by default: pass tools (names from the host spawner's registry; an unknown name fails with the available names listed) to give it a toolkit.",
			ToolSchema:      spawnSchema,
		},
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}
