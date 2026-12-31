// Package mcpprogress identifies transient MCP updates without reserving a
// metadata key on ordinary tools or changing the public ToolChunk layout.
package mcpprogress

import (
	"context"
	"maps"
)

const Name = "mcp_progress"

// Update is carried only by progress-only, non-final chunks. A pointer
// distinguishes an omitted total from an explicit zero.
type Update struct {
	Progress float64  `json:"progress"`
	Total    *float64 `json:"total,omitempty"`
}

// Split separates a typed update from durable metadata. Leave the original
// map intact, including an unrelated tool's use of the same string key.
func Split(meta map[string]any) (map[string]any, Update, bool) {
	update, ok := meta[Name].(Update)
	if !ok {
		return meta, Update{}, false
	}
	if len(meta) == 1 {
		return nil, update, true
	}
	rest := maps.Clone(meta)
	delete(rest, Name)
	return rest, update, true
}

// Source lets the agent listen during a normal, validated toolkit call.
// The callback belongs to this invocation, never to the shared client.
type Source interface {
	WithMCPProgress(context.Context, func(Update)) context.Context
}
