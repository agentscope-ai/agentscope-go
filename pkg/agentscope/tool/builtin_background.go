package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

var backgroundAgentSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"action": {
			"type": "string",
			"enum": ["spawn", "steer", "interrupt", "status", "list"],
			"description": "The background-agent operation to perform"
		},
		"prompt": {"type": "string", "description": "Task for a spawned background agent (spawn)"},
		"name": {"type": "string", "description": "Optional name for the background agent (spawn)"},
		"system_prompt": {"type": "string", "description": "Optional system prompt (spawn)"},
		"agent_id": {"type": "string", "description": "Target agent id (steer/interrupt/status)"},
		"input": {"type": "string", "description": "Steering input to submit (steer)"}
	},
	"required": ["action"]
}`)

// BackgroundSpawnConfig configures a background agent spawned through the tool.
type BackgroundSpawnConfig struct {
	Name         string
	SystemPrompt string
	Timeout      time.Duration
}

// BackgroundAgentStatus is a read-only snapshot of a background agent.
type BackgroundAgentStatus struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	Output     string    `json:"output,omitempty"`
	Err        string    `json:"error,omitempty"`
}

// BackgroundAgentManager is the surface the background-agent tool drives. It is
// implemented by an adapter over runtime.AgentManager (B12). SpawnBackground
// creates a steerable background agent so it can later be steered/interrupted.
// It is distinct from BackgroundManager, which manages background shell commands.
type BackgroundAgentManager interface {
	SpawnBackground(ctx context.Context, cfg BackgroundSpawnConfig, task string) (string, error)
	SteerAgent(ctx context.Context, id, input string) error
	InterruptAgent(ctx context.Context, id string) (bool, error)
	BackgroundStatus(ctx context.Context, id string) (BackgroundAgentStatus, error)
	ListBackground(ctx context.Context) ([]BackgroundAgentStatus, error)
}

type backgroundAgentTool struct {
	BaseTool
	manager BackgroundAgentManager
}

// BackgroundAgentOption configures the background-agent tool.
type BackgroundAgentOption func(*backgroundAgentTool)

// WithBackgroundAgentManager sets the BackgroundAgentManager implementation.
func WithBackgroundAgentManager(m BackgroundAgentManager) BackgroundAgentOption {
	return func(t *backgroundAgentTool) { t.manager = m }
}

func (t *backgroundAgentTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	if t.manager == nil {
		return NewErrorResponse(fmt.Errorf("no background agent manager configured")), nil
	}
	action, _ := args["action"].(string)
	switch action {
	case "spawn":
		return t.spawn(ctx, args)
	case "steer":
		return t.steer(ctx, args)
	case "interrupt":
		return t.interrupt(ctx, args)
	case "status":
		return t.status(ctx, args)
	case "list":
		return t.list(ctx)
	default:
		return NewErrorResponse(fmt.Errorf("unknown action %q", action)), nil
	}
}

func (t *backgroundAgentTool) spawn(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	prompt, _ := args["prompt"].(string)
	if prompt == "" {
		return NewErrorResponse(fmt.Errorf("prompt is required for spawn")), nil
	}
	name, _ := args["name"].(string)
	systemPrompt, _ := args["system_prompt"].(string)
	id, err := t.manager.SpawnBackground(ctx, BackgroundSpawnConfig{Name: name, SystemPrompt: systemPrompt}, prompt)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return jsonAgentResponse(map[string]any{"agent_id": id})
}

func (t *backgroundAgentTool) steer(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	id, _ := args["agent_id"].(string)
	input, _ := args["input"].(string)
	if id == "" || input == "" {
		return NewErrorResponse(fmt.Errorf("agent_id and input are required for steer")), nil
	}
	if err := t.manager.SteerAgent(ctx, id, input); err != nil {
		return NewErrorResponse(err), nil
	}
	return jsonAgentResponse(map[string]any{"steered": true})
}

func (t *backgroundAgentTool) interrupt(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	id, _ := args["agent_id"].(string)
	if id == "" {
		return NewErrorResponse(fmt.Errorf("agent_id is required for interrupt")), nil
	}
	interrupted, err := t.manager.InterruptAgent(ctx, id)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return jsonAgentResponse(map[string]any{"interrupted": interrupted})
}

func (t *backgroundAgentTool) status(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	id, _ := args["agent_id"].(string)
	if id == "" {
		return NewErrorResponse(fmt.Errorf("agent_id is required for status")), nil
	}
	status, err := t.manager.BackgroundStatus(ctx, id)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return jsonAgentResponse(status)
}

func (t *backgroundAgentTool) list(ctx context.Context) (*ToolResponse, error) {
	agents, err := t.manager.ListBackground(ctx)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return jsonAgentResponse(map[string]any{"agents": agents})
}

func jsonAgentResponse(value any) (*ToolResponse, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return NewTextResponse(string(data)), nil
}

// BackgroundAgentTool returns a tool that spawns steerable background agents and
// steers, interrupts, inspects and lists them.
func BackgroundAgentTool(opts ...BackgroundAgentOption) Tool {
	t := &backgroundAgentTool{
		BaseTool: BaseTool{
			ToolName:        "BackgroundAgent",
			ToolDescription: "Spawn a steerable background agent and steer, interrupt, inspect or list background agents by id.",
			ToolSchema:      backgroundAgentSchema,
		},
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}
