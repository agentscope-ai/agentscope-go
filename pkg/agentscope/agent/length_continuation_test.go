package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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

type continuationWireRequest struct {
	Messages             []struct{ Role, Content string }
	Max                  int   `json:"max_completion_tokens"`
	Stream               bool  `json:"stream"`
	Tools                []any `json:"tools"`
	ContinueFinalMessage *bool `json:"continue_final_message"`
	AddGenerationPrompt  *bool `json:"add_generation_prompt"`
}

func TestLengthContinuation(t *testing.T) {
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		var req continuationWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("Chat Completions request: %+v, %v", req, err)
		}
		if n == 1 {
			if req.Max != 4 || len(req.Tools) == 0 || req.ContinueFinalMessage != nil || req.AddGenerationPrompt != nil {
				t.Errorf("initial request = %+v", req)
			}
			completion(w, cutText, "length", 7, 3)
			return
		}
		// Local httptest server (127.0.0.1) uses open-turn prefill: trailing
		// assistant message, both open-turn flags, no synthetic user prompt.
		// The budget left is 8-3, not 8-4.
		m := req.Messages
		if req.Max != 5 || len(req.Tools) != 0 || len(m) != 3 || m[1].Content != "ask" ||
			m[2].Role != "assistant" || m[2].Content != "hel" ||
			req.ContinueFinalMessage == nil || !*req.ContinueFinalMessage ||
			req.AddGenerationPrompt == nil || *req.AddGenerationPrompt {
			t.Errorf("open-turn continuation request = %+v", req)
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
		{"thinking only", `{"reasoning_content":"think"}`, "length", 2, enabled, incomplete},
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

type hostRewriteRoundTripper struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt hostRewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func continuationAgentWithConfig(
	t *testing.T,
	baseURL string,
	allowOpenTurn bool,
	handle func(int, http.ResponseWriter, *http.Request),
	opts ...AgentOption,
) (*UnifiedAgent, *model.OpenAIChatModel, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(int(requests.Add(1)), w, r)
	}))
	t.Cleanup(srv.Close)

	cfg := model.OpenAIConfig{
		Model:                     "offline",
		APIKey:                    "test",
		BaseURL:                   baseURL,
		AllowOpenTurnContinuation: allowOpenTurn,
	}
	if baseURL != srv.URL {
		target, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.HTTPClient = &http.Client{
			Transport: hostRewriteRoundTripper{target: target, base: srv.Client().Transport},
		}
	}
	m, err := model.NewOpenAIChatModel(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return NewUnifiedAgent("bot", "test", m, opts...), m, &requests
}

func TestLengthContinuationOpenTurnPreservesWhitespaceAndNoFlagLeakage(t *testing.T) {
	const (
		rawPrefix = "def fib(n):\n    if n <= 1:\n\t\t"
		rawSuffix = "return n\n"
	)
	var (
		mu       sync.Mutex
		requests []continuationWireRequest
	)
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		var req continuationWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request %d: %v", n, err)
		}
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		switch n {
		case 1:
			delta, _ := json.Marshal(map[string]string{"content": rawPrefix})
			completion(w, string(delta), "length", 10, 4)
		case 2:
			delta, _ := json.Marshal(map[string]string{"content": rawSuffix})
			completion(w, string(delta), "stop", 14, 3)
		default:
			completion(w, `{"content":"done"}`, "stop", 20, 1)
		}
	}, WithLengthContinuation(4, 8))

	reply, err := a.Reply(t.Context(), "code")
	if err != nil {
		t.Fatalf("first reply: %v", err)
	}
	if got := reply.Content[0].(message.TextBlock).Text; got != rawPrefix+rawSuffix {
		t.Fatalf("reply text = %q, want %q", got, rawPrefix+rawSuffix)
	}

	// Second normal turn must not leak open-turn flags.
	reply2, err := a.Reply(t.Context(), "next")
	if err != nil {
		t.Fatalf("second reply: %v", err)
	}
	if got := reply2.Content[0].(message.TextBlock).Text; got != "done" {
		t.Fatalf("second reply text = %q, want %q", got, "done")
	}

	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if requests[0].ContinueFinalMessage != nil || requests[0].AddGenerationPrompt != nil {
		t.Errorf("initial request leaked flags: %+v", requests[0])
	}
	cont := requests[1]
	if cont.ContinueFinalMessage == nil || !*cont.ContinueFinalMessage ||
		cont.AddGenerationPrompt == nil || *cont.AddGenerationPrompt {
		t.Errorf("continuation missing open-turn flags: %+v", cont)
	}
	last := cont.Messages[len(cont.Messages)-1]
	if last.Role != "assistant" || last.Content != rawPrefix {
		t.Errorf("continuation trailing message = %+v, want assistant with exact %q", last, rawPrefix)
	}
	if requests[2].ContinueFinalMessage != nil || requests[2].AddGenerationPrompt != nil {
		t.Errorf("subsequent normal request leaked flags: %+v", requests[2])
	}
}

func TestLengthContinuationOpenTurnFallbackAndSessionDisable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http 400", http.StatusBadRequest, `{"error":{"message":"unrecognized field continue_final_message"}}`},
		{"http 422", http.StatusUnprocessableEntity, `{"detail":"continue_final_message not supported"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				requests []continuationWireRequest
			)
			a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
				var req continuationWireRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request %d: %v", n, err)
				}
				mu.Lock()
				requests = append(requests, req)
				mu.Unlock()
				switch n {
				case 1:
					completion(w, cutText, "length", 7, 3)
				case 2:
					// Reject open-turn prefill request.
					http.Error(w, tc.body, tc.status)
				case 3:
					// Immediate fallback with synthetic user prompt.
					completion(w, endText, "stop", 15, 5)
				case 4:
					// Second turn cut off again.
					completion(w, `{"content":"foo"}`, "length", 18, 3)
				case 5:
					// Must go straight to user prompt without another open-turn probe.
					completion(w, `{"content":"bar"}`, "stop", 22, 4)
				default:
					t.Errorf("unexpected request %d", n)
					http.Error(w, "unexpected", http.StatusInternalServerError)
				}
			}, WithLengthContinuation(4, 8))

			// First reply: open-turn rejected -> immediate fallback succeeds.
			ch, err := a.ReplyStream(t.Context(), "ask1")
			if err != nil {
				t.Fatal(err)
			}
			var events []event.Event
			var text string
			var end event.ReplyEndEvent
			for e := range ch {
				events = append(events, e)
				switch v := e.(type) {
				case event.TextBlockDeltaEvent:
					text += v.Delta
				case event.ReplyEndEvent:
					end = v
				}
			}
			if err := streamcheck.Validate(events); err != nil {
				t.Fatalf("invalid stream events: %v", err)
			}
			if text != "hello" || end.FinishedReason != types.ReplyCompleted {
				t.Fatalf("first reply text=%q, end=%+v", text, end)
			}

			// Second reply on the same model instance: open-turn stays disabled for the session.
			reply2, err := a.Reply(t.Context(), "ask2")
			if err != nil {
				t.Fatalf("second reply: %v", err)
			}
			if got := reply2.Content[0].(message.TextBlock).Text; got != "foobar" {
				t.Fatalf("second reply text = %q, want %q", got, "foobar")
			}

			if calls.Load() != 5 {
				t.Fatalf("calls = %d, want 5", calls.Load())
			}

			mu.Lock()
			defer mu.Unlock()
			// Request 2 was the rejected open-turn attempt.
			if requests[1].ContinueFinalMessage == nil || !*requests[1].ContinueFinalMessage ||
				requests[1].AddGenerationPrompt == nil || *requests[1].AddGenerationPrompt ||
				requests[1].Messages[len(requests[1].Messages)-1].Role != "assistant" {
				t.Errorf("request 2 should be open-turn attempt: %+v", requests[1])
			}
			// Request 3 was the immediate user-prompt fallback (no open-turn flags).
			r3 := requests[2]
			if r3.ContinueFinalMessage != nil || r3.AddGenerationPrompt != nil ||
				len(r3.Messages) < 2 ||
				r3.Messages[len(r3.Messages)-2].Role != "assistant" ||
				r3.Messages[len(r3.Messages)-2].Content != "hel" ||
				r3.Messages[len(r3.Messages)-1].Role != "user" ||
				r3.Messages[len(r3.Messages)-1].Content == "" {
				t.Errorf("request 3 should be user-prompt fallback: %+v", r3)
			}
			// Request 5 went straight to user-prompt continuation without probing open-turn.
			r5 := requests[4]
			if r5.ContinueFinalMessage != nil || r5.AddGenerationPrompt != nil ||
				r5.Messages[len(r5.Messages)-2].Role != "assistant" ||
				r5.Messages[len(r5.Messages)-2].Content != "foo" ||
				r5.Messages[len(r5.Messages)-1].Role != "user" {
				t.Errorf("request 5 should skip open-turn after session disable: %+v", r5)
			}
		})
	}
}

func TestLengthContinuationContextOverflowDoesNotDisableOpenTurn(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []continuationWireRequest
	)
	a, calls := continuationAgent(t, func(n int, w http.ResponseWriter, r *http.Request) {
		var req continuationWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request %d: %v", n, err)
		}
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		switch n {
		case 1:
			completion(w, cutText, "length", 7, 3)
		case 2:
			http.Error(w, `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`, http.StatusBadRequest)
		case 3:
			completion(w, cutText, "length", 7, 3)
		case 4:
			completion(w, endText, "stop", 14, 5)
		default:
			t.Errorf("unexpected request %d", n)
		}
	}, WithLengthContinuation(4, 8))

	// First reply fails on context overflow during continuation without retrying user prompt.
	if _, err := a.Reply(t.Context(), "ask1"); err == nil || !strings.Contains(err.Error(), "context_length_exceeded") {
		t.Fatalf("first reply error = %v, want context_length_exceeded", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("after overflow calls = %d, want 2 (no user-prompt fallback)", calls.Load())
	}

	// Second reply must still use open-turn prefill.
	reply, err := a.Reply(t.Context(), "ask2")
	if err != nil {
		t.Fatalf("second reply: %v", err)
	}
	if got := reply.Content[0].(message.TextBlock).Text; got != "hello" {
		t.Fatalf("second reply text = %q, want %q", got, "hello")
	}
	if calls.Load() != 4 {
		t.Fatalf("total calls = %d, want 4", calls.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	r4 := requests[3]
	if r4.ContinueFinalMessage == nil || !*r4.ContinueFinalMessage ||
		r4.AddGenerationPrompt == nil || *r4.AddGenerationPrompt ||
		r4.Messages[len(r4.Messages)-1].Role != "assistant" {
		t.Errorf("request 4 should still use open-turn prefill after context overflow: %+v", r4)
	}
}

func TestLengthContinuationEndpointGating(t *testing.T) {
	tests := []struct {
		name          string
		baseURL       string
		allowOpenTurn bool
		wantOpenTurn  bool
	}{
		{"default official openai", "", false, false},
		{"explicit official openai", "https://api.openai.com", false, false},
		{"hosted commercial openrouter", "https://openrouter.ai/api", false, false},
		{"public remote url", "https://vllm.example.com", false, false},
		{"ollama port 11434", "http://127.0.0.1:11434", false, false},
		{"ollama hostname", "http://ollama:8000", false, false},
		{"private rfc1918 host", "http://192.168.1.50:8000", false, true},
		{"dotless lan host", "http://vllm:8000", false, true},
		{"explicit opt-in remote", "https://vllm.example.com", true, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				requests []continuationWireRequest
			)
			a, m, calls := continuationAgentWithConfig(t, tc.baseURL, tc.allowOpenTurn, func(n int, w http.ResponseWriter, r *http.Request) {
				var req continuationWireRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request %d: %v", n, err)
				}
				mu.Lock()
				requests = append(requests, req)
				mu.Unlock()
				if n == 1 {
					completion(w, cutText, "length", 7, 3)
					return
				}
				completion(w, endText, "stop", 14, 5)
			}, WithLengthContinuation(4, 8))

			if got := m.SupportsOpenTurnContinuation(); got != tc.wantOpenTurn {
				t.Fatalf("SupportsOpenTurnContinuation() = %v, want %v", got, tc.wantOpenTurn)
			}

			reply, err := a.Reply(t.Context(), "ask")
			if err != nil {
				t.Fatalf("reply error: %v", err)
			}
			if got := reply.Content[0].(message.TextBlock).Text; got != "hello" {
				t.Fatalf("reply text = %q, want %q", got, "hello")
			}
			if calls.Load() != 2 {
				t.Fatalf("calls = %d, want 2", calls.Load())
			}

			mu.Lock()
			defer mu.Unlock()
			if requests[0].ContinueFinalMessage != nil || requests[0].AddGenerationPrompt != nil {
				t.Errorf("initial request leaked flags: %+v", requests[0])
			}
			cont := requests[1]
			last := cont.Messages[len(cont.Messages)-1]
			if tc.wantOpenTurn {
				if cont.ContinueFinalMessage == nil || !*cont.ContinueFinalMessage ||
					cont.AddGenerationPrompt == nil || *cont.AddGenerationPrompt ||
					last.Role != "assistant" || last.Content != "hel" {
					t.Errorf("want open-turn continuation, got %+v", cont)
				}
			} else {
				if cont.ContinueFinalMessage != nil || cont.AddGenerationPrompt != nil ||
					len(cont.Messages) < 2 ||
					cont.Messages[len(cont.Messages)-2].Role != "assistant" ||
					cont.Messages[len(cont.Messages)-2].Content != "hel" ||
					last.Role != "user" || last.Content == "" {
					t.Errorf("want user-prompt continuation without open-turn flags, got %+v", cont)
				}
			}
		})
	}
}
