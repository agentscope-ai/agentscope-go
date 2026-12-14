package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event/streamcheck"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

const (
	cutText  = `{"content":"hel"}`
	endText  = `{"content":"lo"}`
	withTool = `{"content":"hel","tool_calls":[{"index":0,"id":"tc","type":"function","function":{"name":"echo_a","arguments":"{}"}}]}`
)

// A separate usage chunk after finish_reason mirrors OpenAI's include_usage.
func completion(w http.ResponseWriter, delta, reason string, in, out int) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s,\"finish_reason\":%q}]}\n\n", delta, reason)
	if out >= 0 {
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", in, out)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func continuationAgent(t *testing.T, handle func(int, http.ResponseWriter, *http.Request), opts ...AgentOption) (*UnifiedAgent, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(int(requests.Add(1)), w, r)
	}))
	t.Cleanup(srv.Close)
	m, err := model.NewOpenAIChatModel(model.OpenAIConfig{Model: "offline", APIKey: "test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewUnifiedAgent("bot", "test", m, opts...), &requests
}

func TestLengthContinuation(t *testing.T) {
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
			Max      int `json:"max_completion_tokens"`
			Stream   bool
			Tools    []any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("Chat Completions request: %+v, %v", req, err)
		}
		if n == 1 {
			if req.Max != 4 || len(req.Tools) == 0 {
				t.Errorf("initial request = %+v", req)
			}
			completion(w, cutText, "length", 7, 3)
			return
		}
		// The budget left is 8-3, not 8-4.
		m := req.Messages
		if req.Max != 5 || len(req.Tools) != 0 || len(m) != 4 || m[1].Content != "ask" ||
			m[2].Role != "assistant" || m[2].Content != "hel" || m[3].Role != "user" || m[3].Content == "" {
			t.Errorf("continuation request = %+v", req)
		}
		completion(w, endText, "stop", 14, 5)
	}, WithLengthContinuation(4, 8), WithReactConfig(ReactConfig{MaxIters: 1}), WithToolkit(tool.NewToolkit(echoToolFixtureA())))
	ch, err := a.ReplyStream(t.Context(), "ask")
	if err != nil {
		t.Fatal(err)
	}
	var events []event.Event
	var text string
	var stats map[string]any
	var end event.ReplyEndEvent
	var in, out int
	for e := range ch {
		events = append(events, e)
		switch v := e.(type) {
		case event.TextBlockDeltaEvent:
			text += v.Delta
		case event.ModelCallEndEvent:
			in += v.InputTokens
			out += v.OutputTokens
		case event.CustomEvent:
			if v.Name == "turn_stats" {
				stats = v.Value
			}
		case event.ReplyEndEvent:
			end = v
		}
	}
	if err := streamcheck.Validate(events); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || text != "hello" || end.FinishedReason != types.ReplyCompleted {
		t.Fatalf("calls=%d, text=%q, end=%+v", calls.Load(), text, end)
	}
	if in != 21 || out != 8 || stats["iterations"] != 1 || stats["model_calls"] != 2 || stats["last_input_tokens"] != 14 ||
		stats["input_tokens"] != 21 || stats["output_tokens"] != 8 {
		t.Fatalf("usage=%d/%d, turn_stats=%v", in, out, stats)
	}
	history := a.state.Context
	if len(history) != 2 || history[1].Role != message.RoleAssistant || len(history[1].Content) != 1 ||
		history[1].Content[0].(message.TextBlock).Text != "hello" || history[1].Usage == nil || history[1].Usage.OutputTokens != 8 {
		t.Fatalf("unexpected history: %+v", history)
	}
}

func TestLengthContinuationGuards(t *testing.T) {
	const incomplete = "incomplete model response (length)"
	enabled := []AgentOption{WithLengthContinuation(4, 8)}
	for _, tc := range []struct {
		name, delta, finish string
		tokens              int
		opts                []AgentOption
		want                string
	}{
		{"disabled", cutText, "length", 2, nil, incomplete},
		{"zero limit", cutText, "length", 2, []AgentOption{WithLengthContinuation(0, 8)}, incomplete},
		{"exhausted", cutText, "length", 3, []AgentOption{WithLengthContinuation(4, 3)}, incomplete},
		{"structured", cutText, "length", 2, []AgentOption{WithLengthContinuation(4, 8), WithResponseFormat(&model.ResponseFormat{Type: "json_object"})}, incomplete},
		{"missing usage", cutText, "length", -1, enabled, incomplete},
		{"zero usage", cutText, "length", 0, enabled, incomplete},
		{"inconsistent usage", cutText, "length", 5, enabled, incomplete},
		{"partial tool batch", withTool, "length", 2, enabled, incomplete},
		{"reasoning", `{"reasoning_content":"think","content":"hel"}`, "length", 2, enabled, incomplete},
		{"refusal", `{"refusal":"no"}`, "length", 2, enabled, incomplete},
		{"empty", `{}`, "length", 2, enabled, incomplete},
		{"filtered", cutText, "content_filter", 2, enabled, "content_filter"},
		{"complete", cutText, "stop", 2, enabled, ""},
		{"ignored limit", cutText, "stop", 5, enabled, "exceeded"},
		{"no finish reason", cutText, "", 2, enabled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, calls := continuationAgent(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				completion(w, tc.delta, tc.finish, 7, tc.tokens)
			}, tc.opts...)
			_, err := a.Reply(t.Context(), "ask")
			if calls.Load() != 1 || (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("calls=%d, error=%v", calls.Load(), err)
			}
		})
	}
}

func TestLengthContinuationTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, delta, reason string
		out                 int
		want                string
	}{
		{"truncated again", endText, "length", 4, "incomplete model response (length)"},
		{"filtered", endText, "content_filter", 1, "content_filter"},
		{"unexpected tool", withTool, "tool_calls", 1, "text continuation"},
		{"tool despite stop", withTool, "stop", 1, "text continuation"},
		{"missing usage", endText, "stop", -1, "output usage"},
		{"over budget", endText, "stop", 5, "output usage"},
		{"refusal", `{"refusal":"no"}`, "stop", 2, "text continuation"},
		{"mixed reasoning", `{"reasoning_content":"thought","content":"lo"}`, "stop", 2, "text continuation"},
		{"context overflow", "", "", 0, "context_length_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				switch {
				case n == 1:
					completion(w, cutText, "length", 7, 4)
				case tc.delta == "":
					http.Error(w, "context_length_exceeded", http.StatusBadRequest)
				default:
					completion(w, tc.delta, tc.reason, 14, tc.out)
				}
			}, WithLengthContinuation(4, 8), WithToolkit(tool.NewToolkit(echoToolFixtureA())))
			ch, err := a.ReplyStream(t.Context(), "ask")
			if err != nil {
				t.Fatal(err)
			}
			var end event.ReplyEndEvent
			for e := range ch {
				switch v := e.(type) {
				case event.ThinkingBlockDeltaEvent:
					t.Errorf("published unexpected reasoning: %q", v.Delta)
				case event.TextBlockDeltaEvent:
					if v.Delta == "no" {
						t.Error("published refusal as a continuation")
					}
				case event.ToolCallStartEvent:
					t.Error("dispatched tool")
				case event.ReplyEndEvent:
					end = v
				}
			}
			if end.FinishedReason != types.ReplyError || end.Error == nil || !strings.Contains(end.Error.Message, tc.want) ||
				calls.Load() != 2 || len(a.state.Context) != 1 {
				t.Fatalf("calls=%d, history=%d, end=%+v, error=%+v", calls.Load(), len(a.state.Context), end, end.Error)
			}
		})
	}
}

func TestLengthContinuationInterrupted(t *testing.T) {
	canceled := make(chan struct{})
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			completion(w, cutText, "length", 7, 4)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"l\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	}, WithLengthContinuation(4, 8))
	c, err := a.NewConversation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Submit("ask"); err != nil {
		t.Fatal(err)
	}
	convWait(t, c, "suffix", func(e event.Event) bool {
		d, ok := e.(event.TextBlockDeltaEvent)
		return ok && d.Delta == "l"
	})
	if !c.Interrupt() {
		t.Fatal("no active continuation")
	}
	convWait(t, c, "interrupted", replyEndWithReason(types.ReplyInterrupted))
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("continuation request still active")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestLengthContinuationOtherModel(t *testing.T) {
	m := &convModel{respond: func(int, []*message.Msg) *model.ChatResponse {
		resp := convText("hel")
		resp.StopReason = model.StopReasonLength
		return resp
	}}
	a := NewUnifiedAgent("bot", "test", m, WithLengthContinuation(4, 8))
	if _, err := a.Reply(t.Context(), "ask"); err == nil || m.callCount() != 1 {
		t.Fatalf("calls=%d, err=%v", m.callCount(), err)
	}
}

func TestLengthContinuationExcludesForcedSummary(t *testing.T) {
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			completion(w, withTool, "tool_calls", 7, 2)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["max_completion_tokens"] != nil || body["tool_choice"] != "none" {
			t.Errorf("forced summary changed: %+v, err=%v", body, err)
		}
		completion(w, cutText, "length", 7, 2)
	}, WithLengthContinuation(4, 8), WithReactConfig(ReactConfig{MaxIters: 1}), WithToolkit(tool.NewToolkit(echoToolFixtureA())))
	ch, err := a.ReplyStream(t.Context(), "ask")
	if err != nil {
		t.Fatal(err)
	}
	var end event.ReplyEndEvent
	for e := range ch {
		if v, ok := e.(event.ReplyEndEvent); ok {
			end = v
		}
	}
	if calls.Load() != 2 || end.FinishedReason != types.ReplyExceedMaxIters {
		t.Fatalf("calls=%d, end=%+v", calls.Load(), end)
	}
}
