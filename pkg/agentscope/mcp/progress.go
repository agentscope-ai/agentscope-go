package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// Only the opt-in wrapper implements StreamingTool. Adding ExecuteStream
// directly to MCPTool would change dispatch for every client.
type stdioProgressTool struct {
	*MCPTool
	stdio *StdioClient
}

// Key the listener by the selected tool so other tools using the same
// context (e.g. from middleware) cannot publish progress under its call ID.
func (t *stdioProgressTool) WithMCPProgress(ctx context.Context, send func(mcpprogress.Update)) context.Context {
	return context.WithValue(ctx, t, send)
}

// Execute runs after normal toolkit validation and input coercion. Without
// a live listener (including batch execution), do not request progress.
func (t *stdioProgressTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	send, ok := ctx.Value(t).(func(mcpprogress.Update))
	if !ok {
		return t.MCPTool.Execute(ctx, input)
	}
	p, err := t.startStream(ctx, input)
	if err != nil {
		return nil, err
	}
	for chunk := range p.chunks {
		if update, ok := chunk.Metadata[mcpprogress.Name].(mcpprogress.Update); ok && ctx.Err() == nil {
			send(update)
		}
	}
	return p.response, p.err
}

// As in Python AgentScope #3325, bound pending updates and drop the oldest
// under pressure. Reserve a separate slot for the one non-droppable result.
const maxPendingProgress = 1024

type progressStream struct {
	token  string
	chunks chan tool.ToolChunk

	mu       sync.Mutex // cancellation can race the stdio reader
	finished bool
	// Preserve the original result/error for acting middleware. Closing
	// chunks publishes both fields to Execute.
	response *tool.ToolResponse
	err      error
}

func (t *stdioProgressTool) ExecuteStream(ctx context.Context, input map[string]any) (<-chan tool.ToolChunk, error) {
	p, err := t.startStream(ctx, input)
	if err != nil {
		return nil, err
	}
	return p.chunks, nil
}

func (t *stdioProgressTool) startStream(ctx context.Context, input map[string]any) (*progressStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := &progressStream{token: uuid.NewString(), chunks: make(chan tool.ToolChunk, maxPendingProgress+1)}
	go func() {
		if t.executionTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(t.executionTimeout)*time.Second)
			defer cancel()
		}
		resp, err := t.stdio.callTool(ctx, t.toolName, input, p)
		p.finish(ctx, resp, err)
	}()
	return p, nil
}

// finish delivers exactly one terminal chunk, even when cancellation
// interrupts a blocked read and the server eventually replies.
func (p *progressStream) finish(ctx context.Context, resp *tool.ToolResponse, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return
	}
	p.finished = true
	if ctx.Err() != nil {
		p.trim(0) // Don't replay buffered updates after cancellation.
		resp = tool.NewErrorResponse(ctx.Err())
		resp.State = message.ToolResultInterrupted
		err = nil
	}
	p.response, p.err = resp, err
	if err != nil {
		resp = tool.NewErrorResponse(err)
	}
	p.chunks <- tool.ToolChunk{Content: resp.Content, State: resp.State, Metadata: resp.Metadata, IsFinal: true}
	close(p.chunks)
}

// trim drops the oldest updates while holding mu. The consumer may be
// draining the queue concurrently, so never wait for a receive.
func (p *progressStream) trim(keep int) {
	for len(p.chunks) > keep {
		select {
		case <-p.chunks:
		default:
			return
		}
	}
}

// notify runs on the serialized stdio reader. No consumer can stall it or
// prevent the final response from being read.
func (p *progressStream) notify(ctx context.Context, raw json.RawMessage) {
	var params struct {
		Token    string   `json:"progressToken"`
		Progress *float64 `json:"progress"`
		Total    *float64 `json:"total"`
	}
	if json.Unmarshal(raw, &params) != nil || params.Token != p.token || params.Progress == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished || ctx.Err() != nil {
		return
	}
	p.trim(maxPendingProgress - 1)
	p.chunks <- tool.ToolChunk{
		Metadata: map[string]any{
			mcpprogress.Name: mcpprogress.Update{Progress: *params.Progress, Total: params.Total},
		},
		State: message.ToolResultRunning,
	}
}
