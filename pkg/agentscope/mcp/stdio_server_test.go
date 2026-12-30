package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

type echoTool struct {
	tool.BaseTool
}

func (t *echoTool) Execute(_ context.Context, args map[string]any) (*tool.ToolResponse, error) {
	text, _ := args["text"].(string)
	return &tool.ToolResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "echo: " + text}},
		State:   message.ToolResultSuccess,
	}, nil
}

func newEchoTool() tool.Tool {
	return &echoTool{
		BaseTool: tool.BaseTool{
			ToolName:        "echo",
			ToolDescription: "Echoes back input",
			ToolSchema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`),
		},
	}
}

func TestStdioServer_Initialize(t *testing.T) {
	req := jsonrpcRequest{JSONRPC: "2.0", ID: 1, Method: "initialize", Params: initializeParams{
		ProtocolVersion: "2024-11-05",
		ClientInfo:      clientInfo{Name: "test", Version: "1.0"},
	}}
	reqData, _ := json.Marshal(req)

	input := string(reqData) + "\n"
	var output bytes.Buffer

	srv := NewStdioServer(nil, StdioServerConfig{
		Reader: strings.NewReader(input),
		Writer: &output,
	})

	err := srv.Serve(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var resp jsonrpcResponse
	if err := json.Unmarshal(output.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v (raw: %s)", err, output.String())
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %s", resp.Error.Message)
	}

	var result map[string]any
	_ = json.Unmarshal(resp.Result, &result)
	if result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocol version = %v", result["protocolVersion"])
	}
}

func TestStdioServer_ToolsList(t *testing.T) {
	echo := newEchoTool()
	srv := NewStdioServer([]tool.Tool{echo}, StdioServerConfig{})

	req := jsonrpcRequest{JSONRPC: "2.0", ID: 1, Method: "tools/list"}
	reqData, _ := json.Marshal(req)

	var output bytes.Buffer
	srv.reader = strings.NewReader(string(reqData) + "\n")
	srv.writer = &output

	_ = srv.Serve(context.Background())

	var resp jsonrpcResponse
	_ = json.Unmarshal(output.Bytes(), &resp)

	var result toolListResult
	_ = json.Unmarshal(resp.Result, &result)

	if len(result.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(result.Tools))
	}
	if result.Tools[0].Name != "echo" {
		t.Fatalf("tool name = %s", result.Tools[0].Name)
	}
}

func TestStdioServer_ToolsCall(t *testing.T) {
	echo := newEchoTool()
	srv := NewStdioServer([]tool.Tool{echo}, StdioServerConfig{})

	req := jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: toolCallParams{
			Name:      "echo",
			Arguments: map[string]any{"text": "hello"},
		},
	}
	reqData, _ := json.Marshal(req)

	var output bytes.Buffer
	srv.reader = strings.NewReader(string(reqData) + "\n")
	srv.writer = &output

	_ = srv.Serve(context.Background())

	var resp jsonrpcResponse
	_ = json.Unmarshal(output.Bytes(), &resp)
	if resp.Error != nil {
		t.Fatalf("error: %s", resp.Error.Message)
	}

	var result toolCallResult
	_ = json.Unmarshal(resp.Result, &result)

	if result.IsError {
		t.Fatal("unexpected error result")
	}
	if len(result.Content) == 0 || result.Content[0].Text != "echo: hello" {
		t.Fatalf("unexpected content: %+v", result.Content)
	}
}

func TestStdioServer_RegisterTool(t *testing.T) {
	srv := NewStdioServer(nil, StdioServerConfig{})
	if len(srv.tools) != 0 {
		t.Fatal("should start with no tools")
	}

	srv.RegisterTool(newEchoTool())
	if len(srv.tools) != 1 {
		t.Fatal("should have 1 tool after register")
	}
}

type failingTool struct {
	tool.BaseTool
}

func (t *failingTool) Execute(_ context.Context, _ map[string]any) (*tool.ToolResponse, error) {
	return nil, errors.New("tool boom")
}

func newFailingTool() tool.Tool {
	return &failingTool{
		BaseTool: tool.BaseTool{
			ToolName:        "fail",
			ToolDescription: "Always fails",
			ToolSchema:      json.RawMessage(`{"type":"object"}`),
		},
	}
}

// TestHelperStrictInitMCPServer is invoked as a subprocess by
// TestStdioClient_InitializedNotificationHasNoID. It enforces the JSON-RPC 2.0
// and MCP lifecycle rule that notifications/initialized must omit "id" and
// serves tools/list only after receiving that notification without an id.
func TestHelperStrictInitMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_STRICT_INIT_MCP_SERVER") != "1" {
		return
	}
	initialized := false
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &raw); err != nil {
			continue
		}
		var method string
		_ = json.Unmarshal(raw["method"], &method)
		idRaw, hasID := raw["id"]

		switch method {
		case "initialize":
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      idRaw,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "strict", "version": "1.0"},
				},
			})
			fmt.Fprintln(os.Stdout, string(resp))
		case "notifications/initialized":
			if hasID {
				// Spec-compliant server rejects a notification that carries an id
				// and does not mark the session initialized.
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      idRaw,
					"error": map[string]any{
						"code":    -32601,
						"message": "notifications/initialized must not carry an id",
					},
				})
				fmt.Fprintln(os.Stdout, string(resp))
				continue
			}
			initialized = true
		case "tools/list":
			if !initialized {
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      idRaw,
					"error": map[string]any{
						"code":    -32600,
						"message": "received request before initialization completed",
					},
				})
				fmt.Fprintln(os.Stdout, string(resp))
				continue
			}
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      idRaw,
				"result": map[string]any{
					"tools": []any{
						map[string]any{
							"name":        "strict_ok",
							"description": "available after spec-compliant handshake",
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				},
			})
			fmt.Fprintln(os.Stdout, string(resp))
		}
	}
	os.Exit(0)
}

func TestStdioClient_InitializedNotificationHasNoID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &StdioConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperStrictInitMCPServer$"},
		Env:     []string{"GO_WANT_STRICT_INIT_MCP_SERVER=1"},
	}
	client, err := NewStdioClient(ctx, cfg)
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer client.Close()

	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools against strict MCP server failed (notifications/initialized likely carried an id): %v", err)
	}
	if len(tools) != 1 || tools[0].Function.Name != "strict_ok" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
}

// TestHelperStdioServerSubprocess runs StdioServer over os.Stdin/os.Stdout so
// StdioClient and StdioServer can be verified end-to-end.
func TestHelperStdioServerSubprocess(t *testing.T) {
	if os.Getenv("GO_WANT_STDIO_SERVER_SUBPROCESS") != "1" {
		return
	}
	srv := NewStdioServer([]tool.Tool{newEchoTool()}, StdioServerConfig{
		Name:    "e2e-server",
		Version: "1.0",
		Reader:  os.Stdin,
		Writer:  os.Stdout,
	})
	_ = srv.Serve(context.Background())
	os.Exit(0)
}

func TestStdioClient_InteroperatesWithStdioServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &StdioConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperStdioServerSubprocess$"},
		Env:     []string{"GO_WANT_STDIO_SERVER_SUBPROCESS=1"},
	}
	client, err := NewStdioClient(ctx, cfg)
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer client.Close()

	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Function.Name != "echo" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	resp, err := client.CallTool(ctx, "echo", map[string]any{"text": "roundtrip"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(resp.Content) == 0 {
		t.Fatal("empty tool response")
	}
	tb, ok := resp.Content[0].(message.TextBlock)
	if !ok || tb.Text != "echo: roundtrip" {
		t.Fatalf("unexpected response content: %+v", resp.Content)
	}
}

func TestStdioServer_RequestIDTypes(t *testing.T) {
	cases := []struct {
		name   string
		line   string
		wantID string
	}{
		{
			name:   "zero integer id on initialize",
			line:   `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`,
			wantID: `0`,
		},
		{
			name:   "negative integer id on ping",
			line:   `{"jsonrpc":"2.0","id":-1,"method":"ping"}`,
			wantID: `-1`,
		},
		{
			name:   "large integer id preserved verbatim",
			line:   `{"jsonrpc":"2.0","id": 9007199254740993 ,"method":"ping"}`,
			wantID: `9007199254740993`,
		},
		{
			name:   "string id on ping",
			line:   `{"jsonrpc":"2.0","id":"req-1","method":"ping"}`,
			wantID: `"req-1"`,
		},
		{
			name:   "empty string id on tools/list",
			line:   `{"jsonrpc":"2.0","id":"","method":"tools/list"}`,
			wantID: `""`,
		},
		{
			name:   "string id on tools/call",
			line:   `{"jsonrpc":"2.0","id":"call-42","method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`,
			wantID: `"call-42"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			srv := NewStdioServer([]tool.Tool{newEchoTool()}, StdioServerConfig{
				Reader: strings.NewReader(tc.line + "\n"),
				Writer: &output,
			})
			if err := srv.Serve(context.Background()); err != nil {
				t.Fatalf("Serve: %v", err)
			}
			raw := bytes.TrimSpace(output.Bytes())
			if len(raw) == 0 {
				t.Fatalf("expected JSON-RPC response for %s, got empty output", tc.line)
			}
			var resp struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
				Error   *jsonrpcError   `json:"error"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", string(raw), err)
			}
			if resp.JSONRPC != "2.0" {
				t.Fatalf("response jsonrpc = %q, want \"2.0\" (raw: %s)", resp.JSONRPC, string(raw))
			}
			if resp.Error != nil {
				t.Fatalf("unexpected error: %+v", resp.Error)
			}
			if string(resp.ID) != tc.wantID {
				t.Fatalf("response id = %s, want %s (raw: %s)", string(resp.ID), tc.wantID, string(raw))
			}
			if len(resp.Result) == 0 {
				t.Fatalf("expected non-empty result field (raw: %s)", string(raw))
			}
			if resp.Result[0] != '{' {
				t.Fatalf("expected JSON object result, got %s", string(resp.Result))
			}
		})
	}
}

func TestStdioServer_NotificationsProduceNoOutput(t *testing.T) {
	input := strings.Join([]string{
		"",
		"   ",
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		//nolint:misspell // MCP protocol spells this notification "notifications/cancelled".
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	}, "\n") + "\n"

	var output bytes.Buffer
	srv := NewStdioServer(nil, StdioServerConfig{
		Reader: strings.NewReader(input),
		Writer: &output,
	})
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("expected no output for notifications/blank lines, got %q", output.String())
	}
}

func TestStdioServer_ErrorsAndInvalidInputs(t *testing.T) {
	cases := []struct {
		name          string
		line          string
		wantID        string
		wantCode      int
		wantMsgSubstr string
	}{
		{
			name:          "malformed json yields parse error with null id",
			line:          `{not valid json`,
			wantID:        `null`,
			wantCode:      -32700,
			wantMsgSubstr: "parse error",
		},
		{
			name:          "empty batch array yields invalid request with null id",
			line:          `[]`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "scalar json yields invalid request with null id",
			line:          `123`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "json null yields invalid request with null id",
			line:          `null`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "empty object yields invalid request with null id",
			line:          `{}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "non-string method yields invalid request with null id",
			line:          `{"jsonrpc":"2.0","method":1,"params":"bar"}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "null id rejected per MCP RequestId spec",
			line:          `{"jsonrpc":"2.0","id":null,"method":"ping"}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "object id rejected",
			line:          `{"jsonrpc":"2.0","id":{},"method":"ping"}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "boolean id rejected",
			line:          `{"jsonrpc":"2.0","id":true,"method":"ping"}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "wrong jsonrpc version rejected echoing valid id",
			line:          `{"jsonrpc":"1.0","id":"v1","method":"ping"}`,
			wantID:        `"v1"`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "missing jsonrpc version rejected with null id",
			line:          `{"method":"ping"}`,
			wantID:        `null`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "missing method with valid id rejected echoing id",
			line:          `{"jsonrpc":"2.0","id":0}`,
			wantID:        `0`,
			wantCode:      -32600,
			wantMsgSubstr: "invalid request",
		},
		{
			name:          "unknown method with zero id echoes zero id",
			line:          `{"jsonrpc":"2.0","id":0,"method":"unknown/method"}`,
			wantID:        `0`,
			wantCode:      -32601,
			wantMsgSubstr: "method not found",
		},
		{
			name:          "tools/call with null params and int id returns invalid params",
			line:          `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":null}`,
			wantID:        `7`,
			wantCode:      -32602,
			wantMsgSubstr: "invalid params",
		},
		{
			name:          "tools/call with missing params returns invalid params",
			line:          `{"jsonrpc":"2.0","id":"p-miss","method":"tools/call"}`,
			wantID:        `"p-miss"`,
			wantCode:      -32602,
			wantMsgSubstr: "invalid params",
		},
		{
			name:          "tools/call with non-object params returns invalid params",
			line:          `{"jsonrpc":"2.0","id":"p-arr","method":"tools/call","params":["echo"]}`,
			wantID:        `"p-arr"`,
			wantCode:      -32602,
			wantMsgSubstr: "invalid params",
		},
		{
			name:          "tools/call unknown tool echoes string id",
			line:          `{"jsonrpc":"2.0","id":"missing-tool","method":"tools/call","params":{"name":"nope"}}`,
			wantID:        `"missing-tool"`,
			wantCode:      -32602,
			wantMsgSubstr: "not found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			srv := NewStdioServer([]tool.Tool{newEchoTool()}, StdioServerConfig{
				Reader: strings.NewReader(tc.line + "\n"),
				Writer: &output,
			})
			if err := srv.Serve(context.Background()); err != nil {
				t.Fatalf("Serve: %v", err)
			}
			raw := bytes.TrimSpace(output.Bytes())
			var resp struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
				Error   *jsonrpcError   `json:"error"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", string(raw), err)
			}
			if resp.JSONRPC != "2.0" {
				t.Fatalf("error jsonrpc = %q, want \"2.0\" (raw: %s)", resp.JSONRPC, string(raw))
			}
			if resp.Error == nil {
				t.Fatalf("expected error response, got %s", string(raw))
			}
			if len(resp.Result) != 0 {
				t.Fatalf("error response must not contain result field: %s", string(raw))
			}
			if string(resp.ID) != tc.wantID {
				t.Fatalf("error id = %s, want %s (raw: %s)", string(resp.ID), tc.wantID, string(raw))
			}
			if resp.Error.Code != tc.wantCode {
				t.Fatalf("error code = %d, want %d (raw: %s)", resp.Error.Code, tc.wantCode, string(raw))
			}
			if !strings.Contains(resp.Error.Message, tc.wantMsgSubstr) {
				t.Fatalf("error message = %q, want substring %q (raw: %s)", resp.Error.Message, tc.wantMsgSubstr, string(raw))
			}
		})
	}
}

func TestStdioServer_ToolsCallExecutionErrorReturnsJSONResult(t *testing.T) {
	var output bytes.Buffer
	srv := NewStdioServer([]tool.Tool{newFailingTool()}, StdioServerConfig{
		Reader: strings.NewReader(`{"jsonrpc":"2.0","id":"err-1","method":"tools/call","params":{"name":"fail","arguments":{}}}` + "\n"),
		Writer: &output,
	})
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	raw := bytes.TrimSpace(output.Bytes())
	var resp struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *jsonrpcError   `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal %q: %v", string(raw), err)
	}
	if resp.Error != nil {
		t.Fatalf("expected tool error result, not protocol error: %+v", resp.Error)
	}
	if string(resp.ID) != `"err-1"` {
		t.Fatalf("id = %s, want \"err-1\"", string(resp.ID))
	}
	var callRes toolCallResult
	if err := json.Unmarshal(resp.Result, &callRes); err != nil {
		t.Fatalf("result is not a JSON toolCallResult object (%s): %v", string(resp.Result), err)
	}
	if !callRes.IsError || len(callRes.Content) != 1 || callRes.Content[0].Text != "tool boom" {
		t.Fatalf("unexpected callResult: %+v", callRes)
	}
}
