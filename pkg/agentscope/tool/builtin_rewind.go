package tool

import (
	"context"
	"encoding/json"
	"fmt"
)

var rewindSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"checkpoint_id": {
			"type": "string",
			"description": "The checkpoint to rewind the conversation and workspace files to"
		}
	},
	"required": ["checkpoint_id"]
}`)

// RewindReport summarizes a rewind operation.
type RewindReport struct {
	CheckpointID         string   `json:"checkpoint_id"`
	RestoredFiles        []string `json:"restored_files"`
	ConversationRestored bool     `json:"conversation_restored"`
}

// Rewinder restores conversation and file state to a checkpoint. It is
// implemented by a coordinator that binds agent checkpoints to workspace
// shadow snapshots (see the durability package).
type Rewinder interface {
	Rewind(ctx context.Context, checkpointID string) (*RewindReport, error)
}

type rewindTool struct {
	BaseTool
	rewinder Rewinder
}

// RewindOption configures the rewind tool.
type RewindOption func(*rewindTool)

// WithRewinder sets the Rewinder implementation.
func WithRewinder(r Rewinder) RewindOption {
	return func(t *rewindTool) { t.rewinder = r }
}

func (t *rewindTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	checkpointID, _ := args["checkpoint_id"].(string)
	if checkpointID == "" {
		return NewErrorResponse(fmt.Errorf("checkpoint_id is required")), nil
	}
	if t.rewinder == nil {
		return NewErrorResponse(fmt.Errorf("no rewinder configured")), nil
	}
	report, err := t.rewinder.Rewind(ctx, checkpointID)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	data, err := json.Marshal(report)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return NewTextResponse(string(data)), nil
}

// RewindTool returns a tool that rewinds the conversation and workspace files
// to a previously captured checkpoint.
func RewindTool(opts ...RewindOption) Tool {
	t := &rewindTool{
		BaseTool: BaseTool{
			ToolName:        "Rewind",
			ToolDescription: "Rewind the conversation and workspace file state to a named checkpoint, undoing edits made after it.",
			ToolSchema:      rewindSchema,
		},
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}
