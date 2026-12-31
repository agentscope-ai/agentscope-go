package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// A synchronous pipe exercises the real stdio reader and lets the test
// control precisely when a response, a late update or a cancellation occurs.
func progressPipe(t *testing.T) (*stdioProgressTool, net.Conn) {
	t.Helper()
	local, server := net.Pipe()
	if err := local.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := server.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c := &StdioClient{cfg: &StdioConfig{}, nextID: 1, stdin: local, stdout: bufio.NewScanner(local), wire: make(chan struct{}, 1)}
	t.Cleanup(func() { _ = server.Close(); _ = c.Close() })
	return &stdioProgressTool{MCPTool: NewMCPTool(c, gapfillSchema("archive")), stdio: c}, server
}

func readProgressCall(t *testing.T, server net.Conn) (int, string) {
	t.Helper()
	var req struct {
		ID     int
		Method string
		Params stdioCallParams
	}
	if err := json.NewDecoder(server).Decode(&req); err != nil {
		t.Fatal(err)
	}
	if req.Method != "tools/call" || req.Params.Meta == nil || req.Params.Meta.ProgressToken == "" {
		t.Fatalf("missing progress token: %+v", req)
	}
	return req.ID, req.Params.Meta.ProgressToken
}

func writeFrame(t *testing.T, server net.Conn, format string, args ...any) {
	t.Helper()
	if _, err := fmt.Fprintf(server, format, args...); err != nil {
		t.Fatal(err)
	}
}

func sendUpdate(t *testing.T, server net.Conn, token, fields string) {
	t.Helper()
	writeFrame(t, server, `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%q,%s}}`+"\n", token, fields)
}

func TestStdioServerNumericProgressToken(t *testing.T) {
	// Our client generates strings. Other clients can send numeric tokens,
	// which the server must continue to accept and ignore.
	srv := NewStdioServer([]tool.Tool{newEchoTool()}, StdioServerConfig{})
	params := json.RawMessage(`{"name":"echo","arguments":{"text":"hi"},"_meta":{"progressToken":42}}`)
	reply := srv.handleToolsCall(t.Context(), 1, params)
	if reply.Error != nil {
		t.Fatalf("numeric progress token rejected: %+v", reply.Error)
	}
	var result toolCallResult
	if err := json.Unmarshal(reply.Result, &result); err != nil || len(result.Content) != 1 || result.Content[0].Text != "echo: hi" {
		t.Fatalf("unexpected response: %s (%v)", reply.Result, err)
	}
}

func TestStdioProgressTokenIsolation(t *testing.T) {
	st, server := progressPipe(t)
	var previous string
	for i := range 2 {
		ch, err := st.ExecuteStream(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		id, token := readProgressCall(t, server)
		if token == previous {
			t.Fatal("reused progress token")
		}
		sendUpdate(t, server, previous, `"progress":99`)
		sendUpdate(t, server, token, `"progress":null`)
		sendUpdate(t, server, token, `"progress":"invalid"`)
		sendUpdate(t, server, token, `"progress":0,"total":0`)
		sendUpdate(t, server, token, `"progress":0.5`)
		sendUpdate(t, server, token, `"progress":1.25,"total":3.5`)
		// Leave a late notification in the scanner for the next request.
		writeFrame(t, server, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"ok"}]}}`+"\n"+
			`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%q,"progress":8}}`+"\n", id, token)
		var updates []mcpprogress.Update
		finals := 0
		for chunk := range ch {
			if chunk.IsFinal {
				finals++
				if chunk.State != message.ToolResultSuccess || len(chunk.Metadata) != 0 ||
					len(chunk.Content) != 1 || chunk.Content[0].(message.TextBlock).Text != "ok" {
					t.Fatalf("invalid final: %+v", chunk)
				}
				continue
			}
			u, ok := chunk.Metadata[mcpprogress.Name].(mcpprogress.Update)
			if !ok || finals != 0 || chunk.State != message.ToolResultRunning || len(chunk.Content) != 0 {
				t.Fatalf("unexpected update: %+v", chunk)
			}
			updates = append(updates, u)
		}
		if finals != 1 || len(updates) != 3 || updates[0].Progress != 0 || updates[0].Total == nil || *updates[0].Total != 0 ||
			updates[1].Progress != 0.5 || updates[1].Total != nil ||
			updates[2].Progress != 1.25 || updates[2].Total == nil || *updates[2].Total != 3.5 {
			t.Fatalf("call %d: updates=%v finals=%d", i, updates, finals)
		}
		previous = token
	}
}

func TestStdioProgressSlowConsumer(t *testing.T) {
	st, server := progressPipe(t)
	ch, err := st.ExecuteStream(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, token := readProgressCall(t, server)
	// No consumer until the wire has accepted more than the buffer and
	// the final response. An unbounded or blocking implementation fails.
	for i := range maxPendingProgress + 3 {
		sendUpdate(t, server, token, fmt.Sprintf(`"progress":%d`, i))
	}
	writeFrame(t, server, `{"jsonrpc":"2.0","id":%d,"result":{"isError":true,"content":[{"type":"text","text":"failed"}]}}`+"\n", id)
	first, ok := (<-ch).Metadata[mcpprogress.Name].(mcpprogress.Update)
	if !ok || first.Progress != 3 {
		t.Fatalf("oldest retained progress = %v", first.Progress)
	}
	resp := tool.CollectStream(ch)
	if resp.State != message.ToolResultError || len(resp.Metadata) > 0 || len(resp.Content) != 1 || resp.Content[0].(message.TextBlock).Text != "failed" {
		t.Fatalf("lost or contaminated final result: %+v", resp)
	}
}

func TestStdioProgressCancel(t *testing.T) {
	st, server := progressPipe(t)
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := st.ExecuteStream(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled stream: %v", err)
	}
	active, cancelActive := context.WithCancel(t.Context())
	defer cancelActive()
	first, err := st.ExecuteStream(active, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, token := readProgressCall(t, server)
	queued, cancelQueued := context.WithCancel(t.Context())
	second, err := st.ExecuteStream(queued, nil)
	if err != nil {
		t.Fatal(err)
	}
	cancelQueued()
	interrupted := func(ch <-chan tool.ToolChunk) {
		t.Helper()
		select {
		case last := <-ch:
			if !last.IsFinal || last.State != message.ToolResultInterrupted {
				t.Fatalf("want interrupted: %+v", last)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancellation blocked on wire I/O")
		}
	}
	interrupted(second)
	// Cancellation of a waiting call must leave the active call alone.
	sendUpdate(t, server, token, `"progress":1`)
	if chunk := <-first; chunk.IsFinal || chunk.State != message.ToolResultRunning {
		t.Fatalf("active call: %+v", chunk)
	}
	cancelActive()
	interrupted(first)
	// Canceling a stream must not kill the shared client. The server may
	// still finish the old request before processing the next one.
	sendUpdate(t, server, token, `"progress":2`)
	writeFrame(t, server, `{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", id)
	if _, open := <-first; open {
		t.Fatal("received a chunk after cancellation")
	}
	next, err := st.ExecuteStream(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, nextToken := readProgressCall(t, server)
	sendUpdate(t, server, token, `"progress":3`)
	sendUpdate(t, server, nextToken, `"progress":4`)
	writeFrame(t, server, `{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", id)
	if u, ok := (<-next).Metadata[mcpprogress.Name].(mcpprogress.Update); !ok || u.Progress != 4 {
		t.Fatalf("wrong progress after cancellation: %+v", u)
	}
	if last := <-next; !last.IsFinal || last.State != message.ToolResultSuccess {
		t.Fatalf("client unusable after cancellation: %+v", last)
	}
}

func TestStdioProgressTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, server := progressPipe(t)
		st.executionTimeout = 1
		ch, err := st.ExecuteStream(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, token := readProgressCall(t, server)
		sendUpdate(t, server, token, `"progress":1`)
		synctest.Wait()
		// Leave an update pending when the deadline interrupts the call.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if last := <-ch; !last.IsFinal || last.State != message.ToolResultInterrupted {
			t.Fatalf("replayed progress after timeout: %+v", last)
		}
		if _, ok := <-ch; ok {
			t.Fatal("extra result after timeout")
		}
	})
}

func TestStdioProgressOptIn(t *testing.T) {
	client := newGapfillClient(t, nil)
	ctx := t.Context()
	plain, err := NewMCPToolkit(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	if tool.IsStreamingTool(plain.Get("alpha")) {
		t.Fatal("stdio progress enabled by default")
	}
	mock := &gapfillFakeClient{tools: plain.GetToolSchemas()}
	other, err := NewMCPToolkit(ctx, mock, WithStdioProgress())
	if err != nil || tool.IsStreamingTool(other.Get("alpha")) {
		t.Fatalf("non-stdio client changed: %v", err)
	}
	tk := tool.NewToolkit()
	r, err := NewToolkitRefresher(ctx, client, tk, "", WithStdioProgress(), WithExecutionTimeout(5))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !tool.IsStreamingTool(tk.Get("alpha")) {
		t.Fatal("missing progress on initial load")
	}
	gapfillCallText(t, client, "triggerchange")
	if err := r.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	st, ok := tk.Get("beta").(*stdioProgressTool)
	if !ok || st.executionTimeout != 5 || !st.IsConcurrencySafe() {
		t.Fatal("refresh lost tool options")
	}
	ch, err := st.ExecuteStream(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp := tool.CollectStream(ch); resp.State != message.ToolResultSuccess || len(resp.Content) != 1 || len(resp.Metadata) != 0 {
		t.Fatalf("server without progress: %+v", resp)
	}
}

func TestStdioProgressListenerScope(t *testing.T) {
	st, server := progressPipe(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	updates := make(chan float64, 2)
	listening := st.WithMCPProgress(ctx, func(u mcpprogress.Update) { updates <- u.Progress })
	// The listener must not leak to another tool sharing the same connection.
	other := &stdioProgressTool{MCPTool: NewMCPTool(st.stdio, gapfillSchema("other")), stdio: st.stdio}
	for _, tc := range []struct {
		ctx          context.Context
		tool         *stdioProgressTool
		wantProgress bool
	}{
		{ctx, st, false},
		{listening, other, false},
		{listening, st, true},
	} {
		done := make(chan error, 1)
		go func() {
			resp, err := tc.tool.Execute(tc.ctx, nil)
			if err == nil && (resp.State != message.ToolResultSuccess || len(resp.Metadata) != 0) {
				err = fmt.Errorf("unexpected result: %+v", resp)
			}
			done <- err
		}()
		var req struct {
			ID     int
			Params stdioCallParams
		}
		if err := json.NewDecoder(server).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if (req.Params.Meta != nil) != tc.wantProgress {
			t.Fatalf("unexpected _meta for %s: %v", req.Params.Name, req.Params.Meta)
		}
		if tc.wantProgress {
			sendUpdate(t, server, req.Params.Meta.ProgressToken, `"progress":2.5`)
		}
		writeFrame(t, server, `{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", req.ID)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(updates) != 1 || <-updates != 2.5 {
		t.Fatal("expected one update for the selected tool")
	}
	cancel()
	if _, err := st.Execute(listening, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled execution: %v", err)
	}
}

func TestStdioProgressRPCError(t *testing.T) {
	st, server := progressPipe(t)
	ch, err := st.ExecuteStream(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, token := readProgressCall(t, server)
	sendUpdate(t, server, token, `"progress":1`)
	const rpcError = `{"jsonrpc":"2.0","id":%d,"error":{"code":-1,"message":"server failed"}}` + "\n"
	writeFrame(t, server, rpcError, id)
	got := tool.CollectStream(ch)
	if got.State != message.ToolResultError || len(got.Metadata) != 0 || len(got.Content) != 1 || got.Content[0].(message.TextBlock).Text != "mcp error -1: server failed" {
		t.Fatalf("RPC error result: %+v", got)
	}

	// Acting middleware must still receive the original error from Execute.
	done := make(chan error, 1)
	go func() {
		ctx := st.WithMCPProgress(t.Context(), func(mcpprogress.Update) {})
		_, err := st.Execute(ctx, nil)
		done <- err
	}()
	id, _ = readProgressCall(t, server)
	writeFrame(t, server, rpcError, id)
	if err := <-done; err == nil || err.Error() != "mcp error -1: server failed" {
		t.Fatalf("Execute error = %v", err)
	}
}
