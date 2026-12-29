package mcp

import (
	"context"
	"fmt"
	"sort"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// ResourceLister is the optional interface a Client implements to expose
// resources/list. StdioClient and HttpClient implement it; the bare Client
// interface does not require it.
type ResourceLister interface {
	ListResources(ctx context.Context) ([]Resource, error)
}

// PromptLister is the optional interface a Client implements to expose
// prompts/list. StdioClient and HttpClient implement it.
type PromptLister interface {
	ListPrompts(ctx context.Context) ([]Prompt, error)
}

// ServerStatus is a lightweight snapshot of a registered server. It does not
// query the server; use Tools/Resources/Prompts for live introspection.
type ServerStatus struct {
	Name      string
	Connected bool
}

// Servers lists every registered server and whether it is currently connected,
// sorted by name. It never connects a server.
func (p *Pool) Servers() []ServerStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	statuses := make([]ServerStatus, 0, len(p.entries))
	for name, entry := range p.entries {
		statuses = append(statuses, ServerStatus{Name: name, Connected: entry.client != nil})
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	return statuses
}

// Tools returns the tool schemas advertised by name, connecting it lazily if
// needed. It is a live query (tools/list).
func (p *Pool) Tools(ctx context.Context, name string) ([]model.ToolSchema, error) {
	client, err := p.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return client.ListTools(ctx)
}

// Resources returns the resources advertised by name, connecting it lazily if
// needed. It errors if the client does not implement ResourceLister.
func (p *Pool) Resources(ctx context.Context, name string) ([]Resource, error) {
	client, err := p.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	lister, ok := client.(ResourceLister)
	if !ok {
		return nil, fmt.Errorf("mcp pool: server %q does not support resources/list", name)
	}
	return lister.ListResources(ctx)
}

// Prompts returns the prompts advertised by name, connecting it lazily if
// needed. It errors if the client does not implement PromptLister.
func (p *Pool) Prompts(ctx context.Context, name string) ([]Prompt, error) {
	client, err := p.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	lister, ok := client.(PromptLister)
	if !ok {
		return nil, fmt.Errorf("mcp pool: server %q does not support prompts/list", name)
	}
	return lister.ListPrompts(ctx)
}

// Compile-time checks that the concrete clients satisfy the optional
// management interfaces.
var (
	_ ResourceLister = (*StdioClient)(nil)
	_ PromptLister   = (*StdioClient)(nil)
	_ ResourceLister = (*HttpClient)(nil)
	_ PromptLister   = (*HttpClient)(nil)
)
