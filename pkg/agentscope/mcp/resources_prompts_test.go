package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newResourcePromptServer(t *testing.T) *HttpClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "rp-server", "version": "1.0"},
			}
		case "resources/list":
			result = resourceListResult{Resources: []Resource{
				{URI: "file:///a.go", Name: "a.go", MimeType: "text/x-go"},
			}}
		case "resources/read":
			var p struct {
				URI string `json:"uri"`
			}
			pb, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(pb, &p)
			result = resourceReadResult{Contents: []ResourceContents{
				{URI: p.URI, MimeType: "text/plain", Text: "hello"},
			}}
		case "prompts/list":
			result = promptListResult{Prompts: []Prompt{
				{Name: "review", Description: "code review", Arguments: []PromptArgument{{Name: "path", Required: true}}},
			}}
		case "prompts/get":
			var p struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			}
			pb, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(pb, &p)
			result = PromptResult{Description: "rendered " + p.Name, Messages: []PromptMessage{
				{Role: "user", Content: mcpContent{Type: "text", Text: "review " + p.Arguments["path"]}},
			}}
		}
		resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
		resp.Result, _ = json.Marshal(result)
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

func TestHttpClient_ListResources(t *testing.T) {
	c := newResourcePromptServer(t)
	rs, err := c.ListResources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].URI != "file:///a.go" || rs[0].Name != "a.go" {
		t.Fatalf("resources not parsed: %+v", rs)
	}
}

func TestHttpClient_ReadResource(t *testing.T) {
	c := newResourcePromptServer(t)
	contents, err := c.ReadResource(context.Background(), "file:///a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(contents) != 1 || contents[0].Text != "hello" || contents[0].URI != "file:///a.go" {
		t.Fatalf("resource contents not parsed: %+v", contents)
	}
}

func TestHttpClient_ListPrompts(t *testing.T) {
	c := newResourcePromptServer(t)
	ps, err := c.ListPrompts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Name != "review" || len(ps[0].Arguments) != 1 || !ps[0].Arguments[0].Required {
		t.Fatalf("prompts not parsed: %+v", ps)
	}
}

func TestHttpClient_GetPrompt(t *testing.T) {
	c := newResourcePromptServer(t)
	pr, err := c.GetPrompt(context.Background(), "review", map[string]string{"path": "main.go"})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Description != "rendered review" || len(pr.Messages) != 1 || pr.Messages[0].Content.Text != "review main.go" {
		t.Fatalf("prompt not rendered: %+v", pr)
	}
}

func TestStdioClient_ResourcesPrompts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := NewStdioClient(ctx, fakeMCPServerConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	rs, err := c.ListResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].URI != "file:///a.go" {
		t.Fatalf("stdio resources: %+v", rs)
	}
	contents, err := c.ReadResource(ctx, "file:///a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(contents) != 1 || contents[0].Text != "stdio-hello" {
		t.Fatalf("stdio resource contents: %+v", contents)
	}
	ps, err := c.ListPrompts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Name != "review" {
		t.Fatalf("stdio prompts: %+v", ps)
	}
	pr, err := c.GetPrompt(ctx, "review", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Messages) != 1 || pr.Messages[0].Content.Text != "stdio-review" {
		t.Fatalf("stdio prompt: %+v", pr)
	}
}
