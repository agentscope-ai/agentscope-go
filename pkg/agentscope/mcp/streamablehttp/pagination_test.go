package streamablehttp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// newPagedFixtureServer starts an SDK Streamable HTTP server whose list
// methods paginate at pageSize, with the given numbers of generated
// resources, prompts and tools (named res-NN / prompt-NN / tool-NN).
func newPagedFixtureServer(t *testing.T, pageSize, resources, prompts, tools int) *httptest.Server {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "paged-fixture", Version: "0.1"}, &sdkmcp.ServerOptions{PageSize: pageSize})
	for i := 0; i < resources; i++ {
		name := fmt.Sprintf("res-%02d", i)
		uri := "file:///" + name + ".txt"
		server.AddResource(&sdkmcp.Resource{
			URI:         uri,
			Name:        name,
			Description: "resource " + name,
			MIMEType:    "text/plain",
		}, func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
			return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "content of " + req.Params.URI},
			}}, nil
		})
	}
	for i := 0; i < prompts; i++ {
		name := fmt.Sprintf("prompt-%02d", i)
		server.AddPrompt(&sdkmcp.Prompt{
			Name:        name,
			Description: "prompt " + name,
			Arguments:   []*sdkmcp.PromptArgument{{Name: "path", Description: "file path", Required: true}},
		}, func(_ context.Context, req *sdkmcp.GetPromptRequest) (*sdkmcp.GetPromptResult, error) {
			return &sdkmcp.GetPromptResult{
				Description: "rendered " + req.Params.Name,
				Messages: []*sdkmcp.PromptMessage{
					{Role: "user", Content: &sdkmcp.TextContent{Text: req.Params.Name + " " + req.Params.Arguments["path"]}},
				},
			}, nil
		})
	}
	for i := 0; i < tools; i++ {
		name := fmt.Sprintf("tool-%02d", i)
		server.AddTool(&sdkmcp.Tool{
			Name:        name,
			Description: "tool " + name,
			InputSchema: map[string]any{"type": "object"},
		}, func(_ context.Context, _ *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok"}}}, nil
		})
	}
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// TestListTools_Paginated proves ListTools follows nextCursor: the fixture
// serves 3 tools at pageSize 2, so a single-page client sees only 2.
func TestListTools_Paginated(t *testing.T) {
	srv := newPagedFixtureServer(t, 2, 0, 0, 3)
	c := mustClient(t, srv, nil)
	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 {
		t.Fatalf("got %d tools, want 3 (pagination dropped?)", len(tools))
	}
	for i, want := range []string{"tool-00", "tool-01", "tool-02"} {
		if tools[i].Function.Name != want {
			t.Fatalf("tools[%d] = %q, want %q", i, tools[i].Function.Name, want)
		}
	}
}
