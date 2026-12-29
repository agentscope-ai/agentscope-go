package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func waitForSchemas(t *testing.T, toolkit *tool.Toolkit, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ",")
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("schemas = %q, want %q (timed out)", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestToolkitRefresher_HotRefresh drives the real stdio notification path: a
// tools/list_changed sent mid-call refreshes the toolkit without reconnect.
func TestToolkitRefresher_HotRefresh(t *testing.T) {
	client := newGapfillClient(t, func(cfg *StdioConfig) { cfg.WatchToolsListChanged = true })
	toolkit := tool.NewToolkit()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	refresher, err := NewToolkitRefresher(ctx, client, toolkit, "mcp")
	if err != nil {
		t.Fatalf("NewToolkitRefresher: %v", err)
	}
	defer refresher.Close()

	if got := toolSchemaNames(toolkit.GetToolSchemas()); strings.Join(got, ",") != "alpha" {
		t.Fatalf("initial schemas = %v, want [alpha]", got)
	}
	gapfillCallText(t, client, "triggerchange")
	waitForSchemas(t, toolkit, "alpha,beta", 5*time.Second)
	if err := refresher.LastRefreshError(); err != nil {
		t.Fatalf("background refresh error: %v", err)
	}
}

// TestToolkitRefresher_ManualRefresh: without WatchToolsListChanged there is no
// auto refresh; Refresh re-queries on demand.
func TestToolkitRefresher_ManualRefresh(t *testing.T) {
	client := newGapfillClient(t, nil)
	if client.ToolsListChanged() != nil {
		t.Fatal("expected nil change channel without WatchToolsListChanged")
	}
	toolkit := tool.NewToolkit()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	refresher, err := NewToolkitRefresher(ctx, client, toolkit, "")
	if err != nil {
		t.Fatalf("NewToolkitRefresher: %v", err)
	}
	defer refresher.Close()
	if !toolkit.HasGroup("mcp") {
		t.Fatalf("empty group must default to \"mcp\", groups = %v", toolkit.GroupNames())
	}

	gapfillCallText(t, client, "triggerchange")
	if got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ","); got != "alpha" {
		t.Fatalf("unexpected auto refresh without watch: %q", got)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ","); got != "alpha,beta" {
		t.Fatalf("after manual refresh schemas = %q, want alpha,beta", got)
	}
}

// TestToolkitRefresher_RefreshAppliesFilter: enable/disable filtering applies on
// every refresh, not just the initial load.
func TestToolkitRefresher_RefreshAppliesFilter(t *testing.T) {
	fake := &gapfillFakeClient{
		tools:   []model.ToolSchema{gapfillSchema("alpha"), gapfillSchema("beta")},
		changed: make(chan struct{}, 1),
	}
	toolkit := tool.NewToolkit()
	refresher, err := NewToolkitRefresher(context.Background(), fake, toolkit, "mcp", WithDisableTools("beta"))
	if err != nil {
		t.Fatalf("NewToolkitRefresher: %v", err)
	}
	defer refresher.Close()
	if got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ","); got != "alpha" {
		t.Fatalf("initial filtered schemas = %q, want alpha", got)
	}

	fake.setTools([]model.ToolSchema{gapfillSchema("alpha"), gapfillSchema("beta"), gapfillSchema("gamma")})
	fake.signalChange()
	waitForSchemas(t, toolkit, "alpha,gamma", 5*time.Second)
}

// TestToolkitRefresher_CloseStopsWatch: Close stops the background watch (no
// further auto refresh) but leaves the client open and manual Refresh working.
func TestToolkitRefresher_CloseStopsWatch(t *testing.T) {
	fake := &gapfillFakeClient{
		tools:   []model.ToolSchema{gapfillSchema("alpha")},
		changed: make(chan struct{}, 1),
	}
	toolkit := tool.NewToolkit()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refresher, err := NewToolkitRefresher(ctx, fake, toolkit, "mcp")
	if err != nil {
		t.Fatalf("NewToolkitRefresher: %v", err)
	}

	fake.setTools([]model.ToolSchema{gapfillSchema("alpha"), gapfillSchema("beta")})
	fake.signalChange()
	waitForSchemas(t, toolkit, "alpha,beta", 5*time.Second)

	if err := refresher.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := refresher.Close(); err != nil {
		t.Fatalf("Close must be idempotent: %v", err)
	}
	if fake.isClosed() {
		t.Fatal("refresher.Close must not close the client")
	}

	fake.setTools([]model.ToolSchema{gapfillSchema("alpha"), gapfillSchema("beta"), gapfillSchema("gamma")})
	fake.signalChange()
	time.Sleep(100 * time.Millisecond)
	if got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ","); got != "alpha,beta" {
		t.Fatalf("watch refreshed after Close: %q", got)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("manual Refresh after Close: %v", err)
	}
	if got := strings.Join(toolSchemaNames(toolkit.GetToolSchemas()), ","); got != "alpha,beta,gamma" {
		t.Fatalf("manual refresh after Close = %q, want alpha,beta,gamma", got)
	}
}

// TestToolkitRefresher_NameCollision: a tool name colliding with another group
// fails the load without mutating the toolkit.
func TestToolkitRefresher_NameCollision(t *testing.T) {
	basicTool := NewMCPTool(&gapfillFakeClient{}, gapfillSchema("alpha"))
	toolkit := tool.NewToolkit(basicTool)
	mcpFake := &gapfillFakeClient{tools: []model.ToolSchema{gapfillSchema("alpha")}}
	if _, err := NewToolkitRefresher(context.Background(), mcpFake, toolkit, "mcp"); err == nil {
		t.Fatal("expected a name-collision error")
	}
	if !toolkit.HasGroup("basic") || toolkit.HasGroup("mcp") {
		t.Fatalf("toolkit mutated on collision: groups = %v", toolkit.GroupNames())
	}
}

func TestToolkitRefresher_InitialLoadError(t *testing.T) {
	fake := &gapfillFakeClient{listErr: errors.New("boom")}
	if _, err := NewToolkitRefresher(context.Background(), fake, tool.NewToolkit(), "mcp"); err == nil {
		t.Fatal("expected initial load error")
	}
}

func TestToolkitRefresher_InvalidArgs(t *testing.T) {
	if _, err := NewToolkitRefresher(context.Background(), nil, tool.NewToolkit(), "mcp"); err == nil {
		t.Fatal("nil client must error")
	}
	if _, err := NewToolkitRefresher(context.Background(), &gapfillFakeClient{}, nil, "mcp"); err == nil {
		t.Fatal("nil toolkit must error")
	}
}
