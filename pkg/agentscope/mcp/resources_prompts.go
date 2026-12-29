package mcp

import (
	"context"
	"encoding/json"
	"fmt"
)

// ListResources queries the MCP server for available resources
// (resources/list), following pagination cursors to exhaustion.
func (c *StdioClient) ListResources(ctx context.Context) ([]Resource, error) {
	return listAllPages(ctx, c.call, "resources/list", func(raw json.RawMessage) ([]Resource, string, error) {
		var r resourceListResult
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, "", fmt.Errorf("mcp stdio: parse resources: %w", err)
		}
		return r.Resources, r.NextCursor, nil
	})
}

// ReadResource reads a resource's contents by URI (resources/read).
func (c *StdioClient) ReadResource(ctx context.Context, uri string) ([]ResourceContents, error) {
	result, err := c.call(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return nil, err
	}
	var r resourceReadResult
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, fmt.Errorf("mcp stdio: parse resource contents: %w", err)
	}
	return r.Contents, nil
}

// ListPrompts queries the MCP server for available prompts (prompts/list),
// following pagination cursors to exhaustion.
func (c *StdioClient) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return listAllPages(ctx, c.call, "prompts/list", func(raw json.RawMessage) ([]Prompt, string, error) {
		var r promptListResult
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, "", fmt.Errorf("mcp stdio: parse prompts: %w", err)
		}
		return r.Prompts, r.NextCursor, nil
	})
}

// GetPrompt renders a prompt by name with the given arguments (prompts/get).
func (c *StdioClient) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*PromptResult, error) {
	result, err := c.call(ctx, "prompts/get", promptGetParams(name, arguments))
	if err != nil {
		return nil, err
	}
	var r PromptResult
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, fmt.Errorf("mcp stdio: parse prompt: %w", err)
	}
	return &r, nil
}

// ListResources queries the MCP server for available resources
// (resources/list), following pagination cursors to exhaustion.
func (c *HttpClient) ListResources(ctx context.Context) ([]Resource, error) {
	return listAllPages(ctx, c.call, "resources/list", func(raw json.RawMessage) ([]Resource, string, error) {
		var r resourceListResult
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, "", fmt.Errorf("mcp http: parse resources: %w", err)
		}
		return r.Resources, r.NextCursor, nil
	})
}

// ReadResource reads a resource's contents by URI (resources/read).
func (c *HttpClient) ReadResource(ctx context.Context, uri string) ([]ResourceContents, error) {
	result, err := c.call(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return nil, err
	}
	var r resourceReadResult
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, fmt.Errorf("mcp http: parse resource contents: %w", err)
	}
	return r.Contents, nil
}

// ListPrompts queries the MCP server for available prompts (prompts/list),
// following pagination cursors to exhaustion.
func (c *HttpClient) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return listAllPages(ctx, c.call, "prompts/list", func(raw json.RawMessage) ([]Prompt, string, error) {
		var r promptListResult
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, "", fmt.Errorf("mcp http: parse prompts: %w", err)
		}
		return r.Prompts, r.NextCursor, nil
	})
}

// GetPrompt renders a prompt by name with the given arguments (prompts/get).
func (c *HttpClient) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*PromptResult, error) {
	result, err := c.call(ctx, "prompts/get", promptGetParams(name, arguments))
	if err != nil {
		return nil, err
	}
	var r PromptResult
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, fmt.Errorf("mcp http: parse prompt: %w", err)
	}
	return &r, nil
}

func promptGetParams(name string, arguments map[string]string) map[string]any {
	params := map[string]any{"name": name}
	if len(arguments) > 0 {
		params["arguments"] = arguments
	}
	return params
}
