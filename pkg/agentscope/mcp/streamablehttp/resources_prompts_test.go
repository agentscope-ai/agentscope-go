package streamablehttp

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestListResources_Paginated proves ListResources follows nextCursor and maps
// SDK resources to mcp.Resource: 5 resources at pageSize 2 span 3 pages.
func TestListResources_Paginated(t *testing.T) {
	srv := newPagedFixtureServer(t, 2, 5, 0, 0)
	c := mustClient(t, srv, nil)
	resources, err := c.ListResources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 5 {
		t.Fatalf("got %d resources, want 5 (pagination dropped?)", len(resources))
	}
	for i, r := range resources {
		name := r.Name
		if !strings.HasPrefix(name, "res-") {
			t.Fatalf("resources[%d] name = %q", i, name)
		}
		if r.URI != "file:///"+name+".txt" || r.Description != "resource "+name || r.MimeType != "text/plain" {
			t.Fatalf("resources[%d] mapping wrong: %+v", i, r)
		}
	}
}

// TestListPrompts_Paginated proves ListPrompts follows nextCursor and maps
// arguments: 3 prompts at pageSize 2 span 2 pages.
func TestListPrompts_Paginated(t *testing.T) {
	srv := newPagedFixtureServer(t, 2, 0, 3, 0)
	c := mustClient(t, srv, nil)
	prompts, err := c.ListPrompts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 3 {
		t.Fatalf("got %d prompts, want 3 (pagination dropped?)", len(prompts))
	}
	for _, p := range prompts {
		if len(p.Arguments) != 1 || p.Arguments[0].Name != "path" || !p.Arguments[0].Required || p.Arguments[0].Description != "file path" {
			t.Fatalf("prompt %q arguments mapping wrong: %+v", p.Name, p.Arguments)
		}
	}
}

// TestListResources_PageLimit proves a legitimate but oversized pagination
// (101 resources at pageSize 1) fails explicitly at the page budget.
func TestListResources_PageLimit(t *testing.T) {
	srv := newPagedFixtureServer(t, 1, maxListPages+1, 0, 0)
	c := mustClient(t, srv, nil)
	_, err := c.ListResources(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected page-limit error, got %v", err)
	}
}

// newReadFixtureServer serves one text resource, one binary resource and one
// prompt for the read/get mapping tests.
func newReadFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "read-fixture", Version: "0.1"}, nil)
	server.AddResource(&sdkmcp.Resource{URI: "file:///note.txt", Name: "note", MIMEType: "text/plain"},
		func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
			return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "hello note"},
			}}, nil
		})
	server.AddResource(&sdkmcp.Resource{URI: "file:///blob.bin", Name: "blob", MIMEType: "application/octet-stream"},
		func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
			return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "application/octet-stream", Blob: []byte{0xff, 0x00, 0x10}},
			}}, nil
		})
	server.AddPrompt(&sdkmcp.Prompt{Name: "review", Description: "code review"},
		func(_ context.Context, req *sdkmcp.GetPromptRequest) (*sdkmcp.GetPromptResult, error) {
			return &sdkmcp.GetPromptResult{
				Description: "rendered " + req.Params.Name,
				Messages: []*sdkmcp.PromptMessage{
					{Role: "user", Content: &sdkmcp.TextContent{Text: "review " + req.Params.Arguments["path"]}},
				},
			}, nil
		})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestReadResource_TextAndBlob(t *testing.T) {
	srv := newReadFixtureServer(t)
	c := mustClient(t, srv, nil)

	text, err := c.ReadResource(context.Background(), "file:///note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(text) != 1 || text[0].URI != "file:///note.txt" || text[0].Text != "hello note" || text[0].MimeType != "text/plain" || text[0].Blob != "" {
		t.Fatalf("text resource mapping wrong: %+v", text)
	}

	blob, err := c.ReadResource(context.Background(), "file:///blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(blob) != 1 || blob[0].Text != "" {
		t.Fatalf("blob resource mapping wrong: %+v", blob)
	}
	decoded, err := base64.StdEncoding.DecodeString(blob[0].Blob)
	if err != nil || len(decoded) != 3 || decoded[0] != 0xff || decoded[2] != 0x10 {
		t.Fatalf("blob not base64 of raw bytes: %q (%v)", blob[0].Blob, err)
	}
}

func TestReadResource_UnknownURI(t *testing.T) {
	srv := newReadFixtureServer(t)
	c := mustClient(t, srv, nil)
	if _, err := c.ReadResource(context.Background(), "file:///missing"); err == nil {
		t.Fatal("expected error for unknown resource URI")
	}
}

func TestGetPrompt_Rendered(t *testing.T) {
	srv := newReadFixtureServer(t)
	c := mustClient(t, srv, nil)
	pr, err := c.GetPrompt(context.Background(), "review", map[string]string{"path": "main.go"})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Description != "rendered review" || len(pr.Messages) != 1 {
		t.Fatalf("prompt result wrong: %+v", pr)
	}
	msg := pr.Messages[0]
	if msg.Role != "user" || msg.Content.Type != "text" || msg.Content.Text != "review main.go" {
		t.Fatalf("prompt message mapping wrong: %+v", msg)
	}
}

func TestGetPrompt_UnknownName(t *testing.T) {
	srv := newReadFixtureServer(t)
	c := mustClient(t, srv, nil)
	if _, err := c.GetPrompt(context.Background(), "missing", nil); err == nil {
		t.Fatal("expected error for unknown prompt name")
	}
}
