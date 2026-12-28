package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func gapfillServerConfig() *StdioConfig {
	return &StdioConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperGapfillMCPServer"},
		Env:     []string{"GO_WANT_HELPER_GAPFILL_MCP_SERVER=1"},
	}
}

// TestHelperGapfillMCPServer runs this test binary as a minimal MCP stdio
// server exercising roots/list and notifications/tools/list_changed. It is a
// no-op unless GO_WANT_HELPER_GAPFILL_MCP_SERVER=1. tools/list returns {alpha}
// until the "triggerchange" tool flips it to {alpha, beta}.
func TestHelperGapfillMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_GAPFILL_MCP_SERVER") != "1" {
		return
	}
	sawRootsCapability := false
	changed := false
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      *int            `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if req.ID == nil {
			continue // notification
		}
		var result any
		switch req.Method {
		case "initialize":
			var initParams struct {
				Capabilities map[string]json.RawMessage `json:"capabilities"`
			}
			_ = json.Unmarshal(req.Params, &initParams)
			_, sawRootsCapability = initParams.Capabilities["roots"]
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "gapfill", "version": "0"},
			}
		case "tools/list":
			names := []string{"alpha"}
			if changed {
				names = []string{"alpha", "beta"}
			}
			tools := make([]any, len(names))
			for idx, name := range names {
				tools[idx] = map[string]any{"name": name, "description": "tool " + name, "inputSchema": map[string]any{"type": "object"}}
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &params)
			switch params.Name {
			case "roots":
				// Server-initiated roots/list with a string ID; the client must
				// echo the ID and answer with its workspace roots.
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":"srv-roots","method":"roots/list","params":{}}`)
				result = map[string]any{"content": []any{
					map[string]any{"type": "text", "text": "roots-result:" + readRootsResponse(sc)},
				}}
			case "triggerchange":
				changed = true
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
				result = map[string]any{"content": []any{
					map[string]any{"type": "text", "text": "changed"},
				}}
			case "capcheck":
				result = map[string]any{"content": []any{
					map[string]any{"type": "text", "text": fmt.Sprintf("roots-capable:%v", sawRootsCapability)},
				}}
			default:
				result = map[string]any{"content": []any{
					map[string]any{"type": "text", "text": fmt.Sprintf("pid-%d", os.Getpid())},
				}}
			}
		case "resources/list":
			result = map[string]any{"resources": []any{
				map[string]any{"uri": "file:///ws/a.go", "name": "a.go", "mimeType": "text/x-go"},
			}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{
				map[string]any{"name": "review", "description": "code review"},
			}}
		default:
			result = map[string]any{}
		}
		resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
		fmt.Fprintln(os.Stdout, string(resp))
	}
	os.Exit(0)
}

// readRootsResponse reads the client's answer to a server-initiated roots/list
// and summarizes it as "id:<raw> roots:<uri,...>" or "error:<code>".
func readRootsResponse(sc *bufio.Scanner) string {
	if !sc.Scan() {
		os.Exit(1)
	}
	var resp struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Roots []struct {
				URI  string `json:"uri"`
				Name string `json:"name"`
			} `json:"roots"`
		} `json:"result"`
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		os.Exit(1)
	}
	if resp.Error != nil {
		return fmt.Sprintf("error:%d", resp.Error.Code)
	}
	uris := make([]string, len(resp.Result.Roots))
	for idx, root := range resp.Result.Roots {
		uris[idx] = root.URI
	}
	return fmt.Sprintf("id:%s roots:%s", string(resp.ID), strings.Join(uris, ","))
}

func newGapfillClient(t *testing.T, mutate func(*StdioConfig)) *StdioClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := gapfillServerConfig()
	if mutate != nil {
		mutate(cfg)
	}
	client, err := NewStdioClient(ctx, cfg)
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func gapfillCallText(t *testing.T, client *StdioClient, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := client.CallTool(ctx, name, map[string]any{})
	if err != nil {
		t.Fatalf("CallTool(%q): %v", name, err)
	}
	if len(resp.Content) == 0 {
		t.Fatalf("CallTool(%q): empty response", name)
	}
	text, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("CallTool(%q): content[0] is %T, want TextBlock", name, resp.Content[0])
	}
	return text.Text
}

func gapfillSchema(name string) model.ToolSchema {
	return model.ToolSchema{
		Type: "function",
		Function: model.ToolFunction{
			Name:        name,
			Description: "tool " + name,
			Parameters:  json.RawMessage(`{"type":"object"}`),
		},
	}
}

// gapfillFakeClient is an in-memory Client implementing the optional resource,
// prompt and change-signal interfaces, for pool/refresh unit tests.
type gapfillFakeClient struct {
	mu        sync.Mutex
	tools     []model.ToolSchema
	resources []Resource
	prompts   []Prompt
	listErr   error
	closed    bool
	changed   chan struct{}
}

func (f *gapfillFakeClient) ListTools(_ context.Context) ([]model.ToolSchema, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.tools, nil
}

func (f *gapfillFakeClient) CallTool(_ context.Context, _ string, _ map[string]any) (*tool.ToolResponse, error) {
	return tool.NewTextResponse("ok"), nil
}

func (f *gapfillFakeClient) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *gapfillFakeClient) ListResources(_ context.Context) ([]Resource, error) {
	return f.resources, nil
}

func (f *gapfillFakeClient) ListPrompts(_ context.Context) ([]Prompt, error) {
	return f.prompts, nil
}

func (f *gapfillFakeClient) ToolsListChanged() <-chan struct{} {
	return f.changed
}

func (f *gapfillFakeClient) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *gapfillFakeClient) setTools(tools []model.ToolSchema) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tools = tools
}

func (f *gapfillFakeClient) signalChange() {
	if f.changed == nil {
		return
	}
	select {
	case f.changed <- struct{}{}:
	default:
	}
}
