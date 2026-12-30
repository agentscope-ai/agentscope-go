package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

// spawnBlockingModel blocks every Chat call until ctx is done, then returns
// ctx.Err(). entered is closed on the first call so a test can cancel a
// reply that is already in flight.
type spawnBlockingModel struct {
	entered chan struct{}
}

func (m *spawnBlockingModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	select {
	case <-m.entered:
	default:
		close(m.entered)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (m *spawnBlockingModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *spawnBlockingModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

// spawnOutcome carries a Spawn result across the goroutine boundary without
// sharing memory with the test goroutine.
type spawnOutcome struct {
	res *SpawnResult
	err error
}

// TestSpawnModelErrorIsFailure drives the child through a real OpenAI
// adapter against an HTTP 400 fixture: the terminal ReplyEnd error must
// surface as a Spawn error, not an empty success.
func TestSpawnModelErrorIsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"Invalid 'model': not found","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	defer srv.Close()
	m, err := model.NewOpenAIChatModel(model.OpenAIConfig{APIKey: "fixture", Model: "gpt-test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	parent := NewUnifiedAgent("parent", "helpful", m)

	res, err := parent.Spawn(context.Background(), &SpawnConfig{}, "task")
	if err == nil {
		t.Fatal("a child reply that ended in error must fail the spawn")
	}
	if !strings.Contains(err.Error(), "Invalid 'model'") {
		t.Fatalf("spawn error must carry the child's failure: %v", err)
	}
	if res == nil {
		t.Fatal("the partial result must be retained alongside the error")
	}
	var end *event.ReplyEndEvent
	for _, ev := range res.Events {
		if e, ok := ev.(event.ReplyEndEvent); ok {
			end = &e
		}
	}
	if end == nil || end.FinishedReason != types.ReplyError || end.Error == nil {
		t.Fatalf("terminal event = %+v, want a reply error", end)
	}

	spawner := AgentSpawner{Parent: parent}
	if _, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{}, "task"); err == nil {
		t.Fatal("the tool adapter must propagate the child's failure")
	}
}

// TestSpawnCancelledContextIsFailure cancels the parent context while the
// child's model call is in flight. The terminal event may never be delivered
// on a canceled context, so Spawn must also check ctx.Err().
func TestSpawnCancelledContextIsFailure(t *testing.T) {
	m := &spawnBlockingModel{entered: make(chan struct{})}
	parent := NewUnifiedAgent("parent", "helpful", m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan spawnOutcome, 1)
	go func() {
		res, err := parent.Spawn(ctx, &SpawnConfig{}, "task")
		done <- spawnOutcome{res: res, err: err}
	}()
	<-m.entered
	cancel()

	select {
	case out := <-done:
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("spawn error = %v, want context.Canceled", out.err)
		}
		if out.res == nil {
			t.Fatal("the partial result must be retained alongside the error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("spawn did not return after cancellation")
	}
}

// TestSpawnPrecancelledContextIsFailure covers a context that is already
// canceled before Spawn is called.
func TestSpawnPrecancelledContextIsFailure(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := parent.Spawn(ctx, &SpawnConfig{}, "task"); !errors.Is(err, context.Canceled) {
		t.Fatalf("spawn error = %v, want context.Canceled", err)
	}
}

// TestSpawnTimeoutIsFailure covers the spawn timeout: the child is cut off
// by the deadline and the spawn must report it instead of an empty success.
func TestSpawnTimeoutIsFailure(t *testing.T) {
	m := &spawnBlockingModel{entered: make(chan struct{})}
	parent := NewUnifiedAgent("parent", "helpful", m)
	res, err := parent.Spawn(context.Background(), &SpawnConfig{Timeout: 100 * time.Millisecond}, "task")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("spawn error = %v, want context.DeadlineExceeded", err)
	}
	if res == nil {
		t.Fatal("the partial result must be retained alongside the error")
	}
}

// partialThenFailModel streams text plus a tool call with usage on the first
// call and fails on the second, so a spawn fails after partial progress.
type partialThenFailModel struct {
	calls int
}

func (m *partialThenFailModel) Chat(context.Context, []*message.Msg, ...model.CallOption) (*model.ChatResponse, error) {
	m.calls++
	if m.calls == 1 {
		return &model.ChatResponse{
			Content: []message.ContentBlock{
				message.TextBlock{Type: "text", Text: "partial"},
				message.ToolCallBlock{Type: "tool_call", ID: "c1", Name: "ghost", Input: "{}", State: message.ToolCallPending},
			},
			Usage:  &model.ChatUsage{InputTokens: 7, OutputTokens: 3},
			IsLast: true,
		}, nil
	}
	return nil, errors.New("upstream exploded")
}

func (m *partialThenFailModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *partialThenFailModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

// TestSpawnRetainsPartialOutputAndUsage checks a failing spawn keeps the
// output streamed before the failure, the recorded token usage and the
// terminal reason alongside the error.
func TestSpawnRetainsPartialOutputAndUsage(t *testing.T) {
	parent := NewUnifiedAgent("parent", "helpful", &partialThenFailModel{})
	res, err := parent.Spawn(context.Background(), &SpawnConfig{}, "task")
	if err == nil || !strings.Contains(err.Error(), "upstream exploded") {
		t.Fatalf("spawn error = %v, want the child's failure", err)
	}
	if res.Output != "partial" {
		t.Fatalf("output = %q, want the text streamed before the failure", res.Output)
	}
	if res.TokensIn != 7 || res.TokensOut != 3 {
		t.Fatalf("usage = %d/%d, want 7/3", res.TokensIn, res.TokensOut)
	}
	if res.FinishedReason != types.ReplyError {
		t.Fatalf("finished reason = %q, want error", res.FinishedReason)
	}
}
