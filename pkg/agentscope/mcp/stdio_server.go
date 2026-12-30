package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// StdioServer implements the MCP server side, communicating via JSON-RPC over
// stdin/stdout. This allows agentscope-go tools and agents to be exposed as
// MCP servers to Claude Desktop, Cursor, Windsurf, and other MCP clients.
type StdioServer struct {
	mu      sync.RWMutex
	tools   map[string]tool.Tool
	name    string
	version string
	reader  io.Reader
	writer  io.Writer
}

// StdioServerConfig configures a StdioServer.
type StdioServerConfig struct {
	Name    string // server name reported during initialize
	Version string // server version
	Reader  io.Reader
	Writer  io.Writer
}

// NewStdioServer creates a new MCP stdio server with the given tools.
func NewStdioServer(tools []tool.Tool, cfg StdioServerConfig) *StdioServer {
	s := &StdioServer{
		tools:   make(map[string]tool.Tool),
		name:    cfg.Name,
		version: cfg.Version,
		reader:  cfg.Reader,
		writer:  cfg.Writer,
	}
	if s.name == "" {
		s.name = "agentscope-go"
	}
	if s.version == "" {
		s.version = "2.0"
	}
	if s.reader == nil {
		s.reader = os.Stdin
	}
	if s.writer == nil {
		s.writer = os.Stdout
	}
	for _, t := range tools {
		s.tools[t.Name()] = t
	}
	return s
}

// RegisterTool dynamically adds a tool to the server.
func (s *StdioServer) RegisterTool(t tool.Tool) {
	s.mu.Lock()
	s.tools[t.Name()] = t
	s.mu.Unlock()
}

// Serve reads JSON-RPC requests from stdin and writes responses to stdout.
// It blocks until ctx is canceled or stdin is closed.
func (s *StdioServer) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(s.reader)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var env jsonrpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				s.writeError(json.RawMessage("null"), -32600, "invalid request")
			} else {
				s.writeError(json.RawMessage("null"), -32700, "parse error")
			}
			continue
		}

		id := bytes.TrimSpace(env.ID)
		if len(id) > 0 && !isValidRequestID(id) {
			// MCP RequestId must be a string or number (unlike base JSON-RPC,
			// null is disallowed as a request ID).
			s.writeError(json.RawMessage("null"), -32600, "invalid request")
			continue
		}

		if env.JSONRPC != "2.0" || env.Method == "" {
			errID := id
			if len(errID) == 0 {
				errID = json.RawMessage("null")
			}
			s.writeError(errID, -32600, "invalid request")
			continue
		}

		if len(id) == 0 {
			// Notification — no response expected
			continue
		}

		env.ID = id
		resp := s.handleRequest(ctx, &env)
		if resp != nil {
			s.writeResponse(resp)
		}
	}

	return scanner.Err()
}

// isValidRequestID reports whether a trimmed JSON value is a valid MCP
// RequestId (string or number).
func isValidRequestID(id json.RawMessage) bool {
	if len(id) == 0 {
		return false
	}
	return id[0] == '"' || id[0] == '-' || (id[0] >= '0' && id[0] <= '9')
}

func (s *StdioServer) handleRequest(ctx context.Context, req *jsonrpcEnvelope) *jsonrpcRawResponse {
	switch req.Method {
	case "initialize":
		return s.handleInitialize(req.ID)
	case "tools/list":
		return s.handleToolsList(req.ID)
	case "tools/call":
		return s.handleToolsCall(ctx, req.ID, req.Params)
	case "ping":
		return &jsonrpcRawResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  json.RawMessage(`{}`),
		}
	default:
		return &jsonrpcRawResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonrpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *StdioServer) handleInitialize(id json.RawMessage) *jsonrpcRawResponse {
	return &jsonrpcRawResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    s.name,
				"version": s.version,
			},
		},
	}
}

func (s *StdioServer) handleToolsList(id json.RawMessage) *jsonrpcRawResponse {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var tools []mcpTool
	for _, t := range s.tools {
		tools = append(tools, mcpTool{
			Name:        t.Name(),
			Description: t.Description(),
			InputSchema: t.InputSchema(),
		})
	}

	return &jsonrpcRawResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  toolListResult{Tools: tools},
	}
}

func (s *StdioServer) handleToolsCall(ctx context.Context, id json.RawMessage, params json.RawMessage) *jsonrpcRawResponse {
	trimmed := bytes.TrimSpace(params)
	var callParams toolCallParams
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &callParams) != nil {
		return &jsonrpcRawResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonrpcError{Code: -32602, Message: "invalid params"},
		}
	}

	s.mu.RLock()
	t, ok := s.tools[callParams.Name]
	s.mu.RUnlock()
	if !ok {
		return &jsonrpcRawResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonrpcError{Code: -32602, Message: fmt.Sprintf("tool %q not found", callParams.Name)},
		}
	}

	resp, execErr := t.Execute(ctx, callParams.Arguments)
	if execErr != nil {
		return &jsonrpcRawResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: toolCallResult{
				Content: []mcpContent{{Type: "text", Text: execErr.Error()}},
				IsError: true,
			},
		}
	}

	var content []mcpContent
	for _, b := range resp.Content {
		switch block := b.(type) {
		case message.TextBlock:
			content = append(content, mcpContent{Type: "text", Text: block.Text})
		case message.DataBlock:
			if src, ok := block.Source.(message.Base64Source); ok {
				content = append(content, mcpContent{
					Type:     "image",
					Data:     src.Data,
					MimeType: src.MediaType,
				})
			}
		}
	}
	if len(content) == 0 {
		content = []mcpContent{{Type: "text", Text: ""}}
	}

	return &jsonrpcRawResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: content,
			IsError: resp.State == message.ToolResultError,
		},
	}
}

func (s *StdioServer) writeResponse(resp *jsonrpcRawResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	data = append(data, '\n')
	_, _ = s.writer.Write(data)
}

func (s *StdioServer) writeError(id json.RawMessage, code int, msg string) {
	resp := &jsonrpcRawResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &jsonrpcError{Code: code, Message: msg},
	}
	s.writeResponse(resp)
}
