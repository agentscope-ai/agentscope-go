package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newPagedHTTPServer serves JSON-RPC list methods with cursor pagination:
// methodPages maps a method to its pages; page 0 is served for an empty
// cursor, page N for cursor "page-N". nextCursor is added automatically
// between pages.
func newPagedHTTPServer(t *testing.T, methodPages map[string][]map[string]any) *HttpClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
		if req.Method == "initialize" {
			resp.Result, _ = json.Marshal(map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "paged", "version": "1.0"},
			})
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		pages, ok := methodPages[req.Method]
		if !ok {
			resp.Error = &jsonrpcError{Code: -32601, Message: "method not found: " + req.Method}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		cursor := ""
		if params, ok := req.Params.(map[string]any); ok {
			cursor, _ = params["cursor"].(string)
		}
		idx := 0
		if cursor != "" {
			if _, err := fmt.Sscanf(cursor, "page-%d", &idx); err != nil {
				resp.Error = &jsonrpcError{Code: -32602, Message: "invalid cursor: " + cursor}
				_ = json.NewEncoder(w).Encode(resp)
				return
			}
		}
		if idx < 0 || idx >= len(pages) {
			resp.Error = &jsonrpcError{Code: -32602, Message: "cursor out of range"}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		page := make(map[string]any, len(pages[idx])+1)
		for k, v := range pages[idx] {
			page[k] = v
		}
		if idx+1 < len(pages) {
			page["nextCursor"] = fmt.Sprintf("page-%d", idx+1)
		}
		resp.Result, _ = json.Marshal(page)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	client, err := NewHttpClient(context.Background(), &HttpConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func wireTool(name string) map[string]any {
	return map[string]any{"name": name, "description": "tool " + name, "inputSchema": map[string]any{"type": "object"}}
}

func TestHttpClient_ListResourcesPaginated(t *testing.T) {
	c := newPagedHTTPServer(t, map[string][]map[string]any{
		"resources/list": {
			{"resources": []any{Resource{URI: "file:///a.go", Name: "a.go"}}},
			{"resources": []any{Resource{URI: "file:///b.go", Name: "b.go"}}},
		},
	})
	rs, err := c.ListResources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].URI != "file:///a.go" || rs[1].URI != "file:///b.go" {
		t.Fatalf("expected both pages, got %+v", rs)
	}
}

func TestHttpClient_ListPromptsPaginated(t *testing.T) {
	c := newPagedHTTPServer(t, map[string][]map[string]any{
		"prompts/list": {
			{"prompts": []any{Prompt{Name: "review"}}},
			{"prompts": []any{Prompt{Name: "summarize"}}},
		},
	})
	ps, err := c.ListPrompts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "review" || ps[1].Name != "summarize" {
		t.Fatalf("expected both pages, got %+v", ps)
	}
}

func TestHttpClient_ListToolsPaginated(t *testing.T) {
	c := newPagedHTTPServer(t, map[string][]map[string]any{
		"tools/list": {
			{"tools": []any{wireTool("zeta")}},
			{"tools": []any{wireTool("alpha")}},
		},
	})
	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Function.Name != "alpha" || tools[1].Function.Name != "zeta" {
		t.Fatalf("expected both pages sorted, got %+v", tools)
	}
}

// TestHttpClient_ListPaginationBounded verifies a server that never stops
// paging fails with an explicit error after maxListPages requests instead of
// looping forever or truncating silently.
func TestHttpClient_ListPaginationBounded(t *testing.T) {
	var listCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
		var result any
		if req.Method == "initialize" {
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "loop", "version": "1.0"}}
		} else {
			call := listCalls.Add(1)
			result = map[string]any{"resources": []any{Resource{URI: "file:///x", Name: "x"}}, "nextCursor": fmt.Sprintf("cursor-%d", call)}
		}
		resp.Result, _ = json.Marshal(result)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	c, err := NewHttpClient(context.Background(), &HttpConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	_, err = c.ListResources(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected page-limit error, got %v", err)
	}
	if got := listCalls.Load(); got != maxListPages {
		t.Fatalf("list requests = %d, want %d", got, maxListPages)
	}
}

// TestHttpClient_ListPaginationRepeatedCursor verifies a server stuck on one
// cursor fails fast instead of burning the whole page budget.
func TestHttpClient_ListPaginationRepeatedCursor(t *testing.T) {
	var listCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
		var result any
		if req.Method == "initialize" {
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "stuck", "version": "1.0"}}
		} else {
			listCalls.Add(1)
			result = map[string]any{"prompts": []any{Prompt{Name: "p"}}, "nextCursor": "stuck"}
		}
		resp.Result, _ = json.Marshal(result)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	c, err := NewHttpClient(context.Background(), &HttpConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	_, err = c.ListPrompts(context.Background())
	if err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatalf("expected repeated-cursor error, got %v", err)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("list requests = %d, want 2 (fail fast)", got)
	}
}

// TestHttpClient_ListToolsDedupesAcrossPages verifies overlapping pages (tool
// set mutated mid-pagination) do not produce duplicate schemas, which would
// panic NewMCPToolkit downstream.
func TestHttpClient_ListToolsDedupesAcrossPages(t *testing.T) {
	c := newPagedHTTPServer(t, map[string][]map[string]any{
		"tools/list": {
			{"tools": []any{wireTool("alpha"), wireTool("beta")}},
			{"tools": []any{wireTool("beta"), wireTool("gamma")}},
		},
	})
	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 {
		t.Fatalf("got %d tools, want 3 unique: %+v", len(tools), tools)
	}
	for i, want := range []string{"alpha", "beta", "gamma"} {
		if tools[i].Function.Name != want {
			t.Fatalf("tools[%d] = %q, want %q", i, tools[i].Function.Name, want)
		}
	}
}

// TestHttpClient_ListPaginationMidError verifies an error on a later page
// surfaces instead of returning partial results as if complete.
func TestHttpClient_ListPaginationMidError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
		switch {
		case req.Method == "initialize":
			resp.Result, _ = json.Marshal(map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "mid", "version": "1.0"}})
		case req.Params == nil:
			resp.Result, _ = json.Marshal(map[string]any{"resources": []any{Resource{URI: "file:///a", Name: "a"}}, "nextCursor": "page-1"})
		default:
			resp.Error = &jsonrpcError{Code: -32603, Message: "page two exploded"}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	c, err := NewHttpClient(context.Background(), &HttpConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	rs, err := c.ListResources(context.Background())
	if err == nil || !strings.Contains(err.Error(), "page two exploded") {
		t.Fatalf("expected mid-pagination error, got rs=%+v err=%v", rs, err)
	}
}

func pagedStdioConfig() *StdioConfig {
	return &StdioConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperPagedMCPServer"},
		Env:     []string{"GO_WANT_HELPER_PAGED_MCP_SERVER=1"},
	}
}

// TestHelperPagedMCPServer is a fake MCP stdio server that splits tools,
// resources and prompts across two cursor pages. No-op unless
// GO_WANT_HELPER_PAGED_MCP_SERVER=1.
func TestHelperPagedMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PAGED_MCP_SERVER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil || req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "paged-stdio", "version": "1.0"}}
		case "tools/list", "resources/list", "prompts/list":
			var params struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &params)
			switch params.Cursor {
			case "":
				switch req.Method {
				case "tools/list":
					result = map[string]any{"tools": []any{wireTool("alpha")}, "nextCursor": "page-2"}
				case "resources/list":
					result = map[string]any{"resources": []any{Resource{URI: "file:///a.go", Name: "a.go"}}, "nextCursor": "page-2"}
				case "prompts/list":
					result = map[string]any{"prompts": []any{Prompt{Name: "review"}}, "nextCursor": "page-2"}
				}
			case "page-2":
				switch req.Method {
				case "tools/list":
					result = map[string]any{"tools": []any{wireTool("beta")}}
				case "resources/list":
					result = map[string]any{"resources": []any{Resource{URI: "file:///b.go", Name: "b.go"}}}
				case "prompts/list":
					result = map[string]any{"prompts": []any{Prompt{Name: "summarize"}}}
				}
			default:
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID,
					"error": map[string]any{"code": -32602, "message": "invalid cursor: " + params.Cursor}})
				fmt.Fprintln(os.Stdout, string(data))
				continue
			}
		default:
			result = map[string]any{}
		}
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
		fmt.Fprintln(os.Stdout, string(data))
	}
}

func TestStdioClient_ListPagination(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := NewStdioClient(ctx, pagedStdioConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Function.Name != "alpha" || tools[1].Function.Name != "beta" {
		t.Fatalf("stdio tools pagination: %+v", tools)
	}
	rs, err := c.ListResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].URI != "file:///a.go" || rs[1].URI != "file:///b.go" {
		t.Fatalf("stdio resources pagination: %+v", rs)
	}
	ps, err := c.ListPrompts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "review" || ps[1].Name != "summarize" {
		t.Fatalf("stdio prompts pagination: %+v", ps)
	}
}
