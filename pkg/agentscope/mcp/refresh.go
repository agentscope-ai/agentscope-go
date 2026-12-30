package mcp

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// ToolsListChangedClient is the optional interface a Client implements to
// signal that the server sent notifications/tools/list_changed. StdioClient
// implements it; the returned channel is non-nil only when the client was
// constructed with StdioConfig.WatchToolsListChanged. The bare Client interface
// is unchanged.
type ToolsListChangedClient interface {
	ToolsListChanged() <-chan struct{}
}

// refreshTimeout bounds a single background refresh so a slow server cannot
// stall the watch loop forever (the client must still honor ctx cancellation).
const refreshTimeout = 30 * time.Second

// ToolkitRefresher keeps one dedicated group of a tool.Toolkit in sync with an
// MCP client's tool set. It performs an initial load, refreshes on demand via
// Refresh, and — when the client implements ToolsListChangedClient with a
// non-nil channel — refreshes automatically on notifications/tools/list_changed
// without reconnecting.
//
// Ownership: the refresher does not own the client or the toolkit. Close stops
// only the background watch; it neither closes the client nor clears the
// toolkit. Refresh replaces exactly its group (default "mcp"), leaving other
// groups untouched. A name collision with another group makes Refresh fail
// without altering the toolkit.
type ToolkitRefresher struct {
	client  Client
	toolkit *tool.Toolkit
	group   string
	cfg     mcpToolkitConfig

	mu      sync.Mutex // serializes refreshes and guards lastErr
	lastErr error

	cancel context.CancelFunc // stops the background watch; nil when not watching
	done   chan struct{}      // closed when the watch goroutine exits; nil when not watching
}

// NewToolkitRefresher loads the client's tools into toolkit under group (empty
// defaults to "mcp") and, if the client supports it, starts a background watch
// for tools/list_changed. The passed ctx governs the initial load only; the
// watch lives until Close. The same options as NewMCPToolkit apply on every
// refresh.
func NewToolkitRefresher(ctx context.Context, client Client, toolkit *tool.Toolkit, group string, opts ...MCPToolkitOption) (*ToolkitRefresher, error) {
	if client == nil {
		return nil, fmt.Errorf("mcp refresh: nil client")
	}
	if toolkit == nil {
		return nil, fmt.Errorf("mcp refresh: nil toolkit")
	}
	if group == "" {
		group = "mcp"
	}
	cfg := mcpToolkitConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.executionTimeout < 0 {
		return nil, fmt.Errorf("mcp refresh: ExecutionTimeout must be non-negative")
	}

	refresher := &ToolkitRefresher{client: client, toolkit: toolkit, group: group, cfg: cfg}
	if err := refresher.Refresh(ctx); err != nil {
		return nil, err
	}

	if notifier, ok := client.(ToolsListChangedClient); ok {
		if changed := notifier.ToolsListChanged(); changed != nil {
			watchCtx, cancel := context.WithCancel(context.Background())
			refresher.cancel = cancel
			refresher.done = make(chan struct{})
			go refresher.watch(watchCtx, changed)
		}
	}
	return refresher, nil
}

// Refresh re-queries the client's tools and atomically replaces the refresher's
// group. On any error (including a name collision with another group) the
// toolkit is left unchanged. It is safe to call concurrently with the
// background watch.
func (r *ToolkitRefresher) Refresh(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	schemas, err := r.client.ListTools(ctx)
	if err != nil {
		return err
	}
	tools := buildMCPTools(r.client, schemas, r.cfg)
	return r.replaceGroup(tools)
}

// replaceGroup swaps the group via Toolkit.AddGroup, converting its panic on a
// cross-group name collision into an error. AddGroup validates before mutating,
// so a recovered panic leaves the previous tools intact.
func (r *ToolkitRefresher) replaceGroup(tools []tool.Tool) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("mcp refresh: replace group %q: %v", r.group, rec)
		}
	}()
	r.toolkit.AddGroup(r.group, tools...)
	return nil
}

// LastRefreshError returns the error from the most recent background refresh
// (nil if it succeeded or no background refresh has run). Manual Refresh errors
// are returned directly and are not recorded here.
func (r *ToolkitRefresher) LastRefreshError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastErr
}

// Close stops the background watch. It is idempotent and does not close the
// client or clear the toolkit. If a background refresh is blocked on an
// unresponsive client, Close waits up to a bounded interval and then returns;
// close the client to unblock it.
func (r *ToolkitRefresher) Close() error {
	if r.cancel != nil {
		r.cancel()
	}
	if r.done != nil {
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// watch consumes tools/list_changed signals until ctx is canceled or the
// channel is closed. Signals coalesce (the channel is buffered size 1), so a
// burst triggers at most one pending refresh.
func (r *ToolkitRefresher) watch(ctx context.Context, changed <-chan struct{}) {
	defer close(r.done)
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-changed:
			if !ok {
				return
			}
			refreshCtx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
			err := r.Refresh(refreshCtx)
			cancel()
			r.mu.Lock()
			r.lastErr = err
			r.mu.Unlock()
		}
	}
}

// buildMCPTools applies the same options on initial discovery and refresh.
func buildMCPTools(client Client, schemas []model.ToolSchema, cfg mcpToolkitConfig) []tool.Tool {
	sorted := slices.Clone(schemas)
	slices.SortStableFunc(sorted, func(a, b model.ToolSchema) int {
		return cmp.Compare(a.Function.Name, b.Function.Name)
	})
	var tools []tool.Tool
	for _, schema := range sorted {
		if !cfg.isAllowed(schema.Function.Name) {
			continue
		}
		mcpTool := NewMCPTool(client, schema)
		if cfg.executionTimeout > 0 {
			mcpTool.executionTimeout = cfg.executionTimeout
		}
		if stdio, ok := client.(*StdioClient); ok && cfg.stdioProgress {
			tools = append(tools, &stdioProgressTool{MCPTool: mcpTool, stdio: stdio})
		} else {
			tools = append(tools, mcpTool)
		}
	}
	return tools
}

// Compile-time check that StdioClient exposes the change signal.
var _ ToolsListChangedClient = (*StdioClient)(nil)
