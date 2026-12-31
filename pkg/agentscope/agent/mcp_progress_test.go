package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/mcp"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// TestMCPProgressServer runs in a child process. A roots/list round trip
// lets the test withhold the result until the agent has emitted BOTH updates.
func TestMCPProgressServer(t *testing.T) {
	if os.Getenv("MCP_PROGRESS_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     int
			Method string
			Params struct {
				Meta      struct{ ProgressToken string } `json:"_meta"`
				Arguments map[string]any
			}
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || req.ID == 0 {
			continue
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2024-11-05","capabilities":{}}`
		case "tools/list":
			result = `{"tools":[{"name":"archive","inputSchema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}}]}`
		case "tools/call":
			result = `{"content":[{"type":"text","text":"no token"}]}`
			if token := req.Params.Meta.ProgressToken; token != "" {
				if req.Params.Arguments["n"] != float64(10) {
					os.Exit(2) // Normal toolkit coercion must still run.
				}
				for _, n := range []int{3, 7} {
					fmt.Printf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%q,"progress":%d,"total":10}}`+"\n", token, n)
				}
				fmt.Println(`{"jsonrpc":"2.0","id":"gate","method":"roots/list"}`)
				if !sc.Scan() {
					os.Exit(3)
				}
				result = `{"content":[{"type":"text","text":"export.zip"}]}`
			}
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":%s}`+"\n", req.ID, result)
	}
	os.Exit(0)
}

func progressToolkit(t *testing.T, ctx context.Context, release <-chan struct{}) *tool.Toolkit {
	t.Helper()
	client, err := mcp.NewStdioClient(ctx, &mcp.StdioConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestMCPProgressServer$"},
		Env:     []string{"MCP_PROGRESS_HELPER=1"},
		RootsHandler: func(ctx context.Context) ([]mcp.Root, error) {
			select {
			case <-release:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tk, err := mcp.NewMCPToolkit(ctx, client, mcp.WithStdioProgress())
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestMCPStdioProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	tk := progressToolkit(t, ctx, release)
	call := message.ToolCallBlock{Type: "tool_call", ID: "c1", Name: "archive", Input: `{"n":"10"}`, State: message.ToolCallPending}
	a := NewUnifiedAgent("bot", "test", hookModel(call), WithToolkit(tk))
	stream, err := a.ReplyStream(ctx, "archive")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	var updates []map[string]any
	for e := range stream {
		switch ev := e.(type) {
		case event.ToolCallStartEvent:
			order = append(order, "call:"+ev.ToolCallID)
		case event.ToolResultStartEvent:
			order = append(order, "start:"+ev.ToolCallID)
		case event.CustomEvent:
			if ev.Name != "mcp_progress" {
				continue
			}
			order = append(order, ev.Name)
			updates = append(updates, ev.Value)
			if len(updates) == 2 {
				close(release)
			}
		case event.ToolResultTextDeltaEvent:
			order = append(order, ev.Delta)
		case event.ToolResultEndEvent:
			order = append(order, "end:"+ev.ToolCallID)
			if len(ev.Metadata) != 0 || ev.State != message.ToolResultSuccess {
				t.Errorf("unexpected tool end: %+v", ev)
			}
		}
	}
	want := []string{"call:c1", "start:c1", "mcp_progress", "mcp_progress", "export.zip", "end:c1"}
	if !slices.Equal(order, want) {
		t.Fatalf("events = %v, want %v (ctx: %v)", order, want, ctx.Err())
	}
	for i, n := range []float64{3, 7} {
		if !reflect.DeepEqual(updates[i], map[string]any{"tool_call_id": "c1", "progress": n, "total": float64(10)}) {
			t.Errorf("update %d: %v", i, updates[i])
		}
	}
	var saved []message.ContentBlock
	for _, msg := range a.state.Context {
		saved = append(saved, msg.GetContentBlocks(message.ContentBlockToolResult)...)
	}
	if len(saved) != 1 {
		t.Fatalf("saved results = %v", saved)
	}
	tr := saved[0].(message.ToolResultBlock)
	if tr.ID != "c1" || tr.Output != "export.zip" || len(tr.Metadata) != 0 {
		t.Fatalf("saved result = %+v", tr)
	}

	// The progress option must not bypass schema validation.
	call.Input = `{}`
	b := NewUnifiedAgent("bot", "test", hookModel(call), WithToolkit(tk))
	ch, err := b.ReplyStream(ctx, "invalid")
	if err != nil {
		t.Fatal(err)
	}
	var failure string
	for e := range ch {
		if ev, ok := e.(event.ToolResultTextDeltaEvent); ok {
			failure += ev.Delta
		}
	}
	if !strings.Contains(failure, "input validation") {
		t.Fatalf("invalid call reached the server: %q", failure)
	}
}

// Simulate middleware that must read a local file before calling the MCP
// tool. Reading outside the workspace triggers the real grant prompt.
type stageArchiveFile struct {
	middleware.BaseMiddleware
	path string
}

func (m *stageArchiveFile) OnActing(ctx context.Context, in *middleware.ActingInput, next middleware.ActingHandler) (*tool.ToolResponse, error) {
	resp, err := tool.ReadTool().Execute(ctx, map[string]any{"file_path": m.path})
	if err != nil || resp.State != message.ToolResultSuccess {
		return resp, err
	}
	return next(ctx, in)
}

func TestMCPStdioProgressWorkspaceGrant(t *testing.T) {
	for _, approve := range []bool{false, true} {
		t.Run(fmt.Sprintf("approve=%t", approve), func(t *testing.T) {
			root, outside := writeOutsideFile(t, "archive input")
			ctx, cancel := context.WithTimeout(tool.WithWorkspaceRoot(t.Context(), root), 10*time.Second)
			defer cancel()
			release := make(chan struct{})
			close(release)
			call := message.ToolCallBlock{Type: "tool_call", ID: "c1", Name: "archive", Input: `{"n":10}`, State: message.ToolCallPending}
			a := NewUnifiedAgent("bot", "test", hookModel(call),
				WithToolkit(progressToolkit(t, ctx, release)),
				WithPermissionContext(permission.NewContext(permission.ModeBypass)),
				WithMiddlewares(&stageArchiveFile{path: outside}))
			events, err := a.ReplyStream(ctx, "archive")
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			for e := range events {
				switch ev := e.(type) {
				case event.ToolResultStartEvent:
					order = append(order, "start")
				case event.RequireUserConfirmEvent:
					order = append(order, "ask")
					tc := ev.ToolCalls[0]
					tc.State = message.ToolCallAllowed
					a.SubmitUserConfirm(&event.UserConfirmResultEvent{
						ConfirmResults: []event.ConfirmResult{{Confirmed: approve, ToolCall: tc}},
					})
				case event.CustomEvent:
					if ev.Name == "mcp_progress" {
						order = append(order, "progress")
					}
				case event.ToolResultEndEvent:
					order = append(order, string(ev.State))
				}
			}
			want := []string{"start", "ask", string(message.ToolResultError)}
			if approve {
				want = []string{"start", "ask", "progress", "progress", string(message.ToolResultSuccess)}
			}
			if !slices.Equal(order, want) {
				t.Fatalf("events = %v, want %v", order, want)
			}
		})
	}
}

func TestMCPStdioProgressMixedBatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	close(release)
	tk := progressToolkit(t, ctx, release)
	mixed := tool.NewToolkit(tk.Get("archive"), newMetaTool())
	archive := message.ToolCallBlock{Type: "tool_call", ID: "a", Name: "archive", Input: `{"n":10}`, State: message.ToolCallPending}
	other := message.ToolCallBlock{Type: "tool_call", ID: "b", Name: "meta_tool", Input: `{}`, State: message.ToolCallPending}
	for _, width := range []int{0, 1, 2} {
		for _, calls := range [][]message.ToolCallBlock{{archive, other}, {other, archive}} {
			t.Run(fmt.Sprintf("width=%d/first=%s", width, calls[0].Name), func(t *testing.T) {
				opts := []AgentOption{WithToolkit(mixed)}
				if width > 0 {
					opts = append(opts, WithToolConcurrencyLimit(width))
				}
				a := NewUnifiedAgent("bot", "test", hookModel(calls...), opts...)
				stream, err := a.ReplyStream(ctx, "both")
				if err != nil {
					t.Fatal(err)
				}
				var ended []string
				var output string
				for e := range stream {
					switch ev := e.(type) {
					case event.CustomEvent:
						if ev.Name == "mcp_progress" {
							t.Fatal("batch emitted live or replayed progress")
						}
					case event.ToolResultTextDeltaEvent:
						if ev.ToolCallID == "a" {
							output += ev.Delta
						}
					case event.ToolResultEndEvent:
						ended = append(ended, ev.ToolCallID)
						if ev.State != message.ToolResultSuccess || ev.ToolCallID == "a" && len(ev.Metadata) > 0 || ev.ToolCallID == "b" && ev.Metadata["diff"] == nil {
							t.Errorf("unexpected end: %+v", ev)
						}
					}
				}
				if !slices.Equal(ended, []string{calls[0].ID, calls[1].ID}) || output != "no token" {
					t.Errorf("end order=%v, archive output=%q", ended, output)
				}
			})
		}
	}
}

// A streaming decorator can forward the tool's chunks without exposing
// its private listener. Preserve any ordinary metadata it adds.
type decoratedProgressTool struct{ *streamingMetaTool }

func (decoratedProgressTool) ExecuteStream(context.Context, map[string]any) (<-chan tool.ToolChunk, error) {
	ch := make(chan tool.ToolChunk, 3)
	zero := 0.0
	ch <- tool.ToolChunk{Metadata: map[string]any{
		mcpprogress.Name: mcpprogress.Update{Progress: 0, Total: &zero}, "audit": 42,
	}}
	ch <- tool.ToolChunk{Metadata: map[string]any{mcpprogress.Name: mcpprogress.Update{Progress: 1.5}}}
	ch <- tool.ToolChunk{IsFinal: true, State: message.ToolResultSuccess}
	close(ch)
	return ch, nil
}

func TestMCPProgressDecoratedStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := make(chan event.Event, 6)
	st := decoratedProgressTool{newStreamingMetaTool()}
	call := &message.ToolCallBlock{ID: "t", Name: st.Name(), Input: "{}"}
	a := NewUnifiedAgent("bot", "test", hookModel(*call), WithToolkit(tool.NewToolkit(st)))
	out := a.executeStreamingTool(ctx, ch, "r", call, st)
	if !reflect.DeepEqual(out.metadata, map[string]any{"audit": 42}) {
		t.Fatalf("result metadata = %v", out.metadata)
	}
	cancel()
	emitMCPProgress(ctx, ch, "r", "t", mcpprogress.Update{Progress: 2})
	close(ch)
	var values []map[string]any
	for e := range ch {
		ev, ok := e.(event.CustomEvent)
		if !ok {
			continue
		}
		if ev.ReplyID != "r" || ev.Name != "mcp_progress" {
			t.Fatalf("wrong event: %+v", ev)
		}
		values = append(values, ev.Value)
	}
	want := []map[string]any{{"tool_call_id": "t", "progress": 0.0, "total": 0.0}, {"tool_call_id": "t", "progress": 1.5}}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("got %v, want %v", values, want)
	}
}
