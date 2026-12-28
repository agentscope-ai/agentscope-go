package streamablehttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/mcp"
)

// maxListPages bounds cursor pagination for the list methods so a server that
// keeps returning a nextCursor (bug or cursor loop) cannot spin the client
// forever. Exceeding it is an explicit error, not a silent truncation.
const maxListPages = 100

// listPages follows nextCursor until exhaustion, concatenating items in page
// order. A repeated cursor fails fast; maxListPages bounds the total fetches.
func listPages[T any](ctx context.Context, fetch func(context.Context, string) ([]T, string, error)) ([]T, error) {
	var all []T
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		items, next, err := fetch(ctx, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if next == "" {
			return all, nil
		}
		if next == cursor {
			return nil, fmt.Errorf("streamablehttp: pagination cursor repeated: %q", next)
		}
		cursor = next
	}
	return nil, fmt.Errorf("streamablehttp: pagination exceeded %d pages", maxListPages)
}

// ListResources queries the MCP server for available resources
// (resources/list), following pagination cursors to exhaustion.
func (c *Client) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	return listPages(ctx, func(ctx context.Context, cursor string) ([]mcp.Resource, string, error) {
		result, err := c.session.ListResources(ctx, &sdkmcp.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, "", fmt.Errorf("streamablehttp: list resources: %w", err)
		}
		resources := make([]mcp.Resource, 0, len(result.Resources))
		for _, r := range result.Resources {
			resources = append(resources, mcp.Resource{
				URI:         r.URI,
				Name:        r.Name,
				Description: r.Description,
				MimeType:    r.MIMEType,
			})
		}
		return resources, result.NextCursor, nil
	})
}

// ReadResource reads a resource's contents by URI (resources/read). Binary
// contents are returned as base64 in Blob, matching the stdio client.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]mcp.ResourceContents, error) {
	result, err := c.session.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, fmt.Errorf("streamablehttp: read resource %q: %w", uri, err)
	}
	contents := make([]mcp.ResourceContents, 0, len(result.Contents))
	for _, r := range result.Contents {
		item := mcp.ResourceContents{URI: r.URI, MimeType: r.MIMEType, Text: r.Text}
		if len(r.Blob) > 0 {
			item.Blob = base64.StdEncoding.EncodeToString(r.Blob)
		}
		contents = append(contents, item)
	}
	return contents, nil
}

// ListPrompts queries the MCP server for available prompts (prompts/list),
// following pagination cursors to exhaustion.
func (c *Client) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	return listPages(ctx, func(ctx context.Context, cursor string) ([]mcp.Prompt, string, error) {
		result, err := c.session.ListPrompts(ctx, &sdkmcp.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return nil, "", fmt.Errorf("streamablehttp: list prompts: %w", err)
		}
		prompts := make([]mcp.Prompt, 0, len(result.Prompts))
		for _, p := range result.Prompts {
			prompt := mcp.Prompt{Name: p.Name, Description: p.Description}
			for _, arg := range p.Arguments {
				prompt.Arguments = append(prompt.Arguments, mcp.PromptArgument{
					Name:        arg.Name,
					Description: arg.Description,
					Required:    arg.Required,
				})
			}
			prompts = append(prompts, prompt)
		}
		return prompts, result.NextCursor, nil
	})
}

// GetPrompt renders a prompt by name with the given arguments (prompts/get).
func (c *Client) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*mcp.PromptResult, error) {
	result, err := c.session.GetPrompt(ctx, &sdkmcp.GetPromptParams{Name: name, Arguments: arguments})
	if err != nil {
		return nil, fmt.Errorf("streamablehttp: get prompt %q: %w", name, err)
	}
	return convertPromptResult(result)
}

// convertPromptResult maps the SDK result through its wire JSON: the SDK
// content types and mcp.PromptMessage share the protocol JSON shape, and mcp's
// content type is unexported. Text, image, audio and embedded blob contents
// survive; resource-link identity fields (uri/name) are not represented by
// mcp.PromptMessage's content type, matching the stdio client's decode.
func convertPromptResult(result *sdkmcp.GetPromptResult) (*mcp.PromptResult, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("streamablehttp: marshal prompt: %w", err)
	}
	var out mcp.PromptResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("streamablehttp: parse prompt: %w", err)
	}
	return &out, nil
}

// Compile-time checks that Client satisfies the optional management
// interfaces alongside the core mcp.Client interface.
var (
	_ mcp.ResourceLister = (*Client)(nil)
	_ mcp.PromptLister   = (*Client)(nil)
)
