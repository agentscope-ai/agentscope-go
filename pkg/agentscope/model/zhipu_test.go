package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type zhipuTestTransport func(*http.Request) (*http.Response, error)

func (f zhipuTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newZhipuTestModel(t *testing.T, cfg *ZhipuConfig) *ZhipuChatModel {
	t.Helper()
	m, err := NewZhipuChatModel(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func zhipuTestCall(t *testing.T, m ChatModel, stream bool, msgs []*message.Msg, opts ...CallOption) *ChatResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !stream {
		r, err := m.Chat(ctx, msgs, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ch, err := m.ChatStream(ctx, msgs, opts...)
	if err != nil {
		t.Fatal(err)
	}
	var last *ChatResponse
	for r := range ch {
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		if r.IsLast {
			cp := r
			last = &cp
		}
	}
	if last == nil {
		t.Fatalf("missing final response: %v", ctx.Err())
	}
	return last
}

func zhipuTool(name string) ToolSchema {
	return ToolSchema{Type: "function", Function: ToolFunction{Name: name, Parameters: json.RawMessage(`{"type":"object"}`)}}
}

func TestZhipuConfiguration(t *testing.T) {
	if _, err := NewZhipuChatModel(nil); err == nil {
		t.Fatal("accepted nil config")
	}
	for _, cfg := range []ZhipuConfig{{}, {APIKey: "key"}, {Model: "glm-4.6"}} {
		if _, err := NewZhipuChatModel(&cfg); err == nil {
			t.Fatalf("accepted incomplete config: %+v", cfg)
		}
	}

	var gotURL, gotAuth string
	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		gotURL, gotAuth = r.URL.String(), r.Header.Get("Authorization")
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(openAIResponseJSON())),
			Request:    r,
		}, nil
	})
	m := newZhipuTestModel(t, &ZhipuConfig{
		APIKey: "legacy", SecretAPIKey: NewSecretStr("secret"), Model: "glm-4.6",
		HTTPClient: &http.Client{Transport: transport},
	})
	var _ ChatModel = m
	if got := m.ModelName(); got != "glm-4.6" {
		t.Errorf("ModelName = %q", got)
	}
	if m.CountTokens(nil, nil) != 0 || m.CountTokens([]*message.Msg{message.UserMsg("u", "hello world")}, nil) <= 0 {
		t.Error("invalid token estimate")
	}
	zhipuTestCall(t, m, false, []*message.Msg{message.UserMsg("user", "hello")})
	if gotURL != defaultZhipuBaseURL+"/chat/completions" {
		t.Errorf("URL = %s", gotURL)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q", gotAuth)
	}

	// Models that always think get no no-think fallback rung; older models that
	// reject the field get none either.
	for model, want := range map[string]int{"glm-5.3": 0, "glm-4-flash": 0, "glm-4.6": 1} {
		got := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: model}).DisableThinkingOptions()
		if len(got) != want {
			t.Errorf("DisableThinkingOptions(%q) len = %d, want %d", model, len(got), want)
		}
	}
}

func TestZhipuRequestWire(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		opts    []CallOption
		wantErr string
		check   func(t *testing.T, body map[string]any)
	}{
		{
			name: "defaults", model: "glm-4.6",
			opts: []CallOption{WithMaxTokens(99), WithTemperature(0.3), WithTopP(0.5)},
			check: func(t *testing.T, body map[string]any) {
				if body["model"] != "glm-4.6" || body["max_tokens"] != float64(99) {
					t.Errorf("model/max_tokens = %v/%v", body["model"], body["max_tokens"])
				}
				if body["temperature"] != 0.3 || body["top_p"] != 0.5 || body["stream"] != nil {
					t.Errorf("sampling = %v/%v stream=%v", body["temperature"], body["top_p"], body["stream"])
				}
				for _, key := range []string{"thinking", "reasoning_effort", "tools", "tool_choice"} {
					if _, ok := body[key]; ok {
						t.Errorf("unexpected %q in request", key)
					}
				}
				msgs, _ := body["messages"].([]any)
				if len(msgs) != 1 {
					t.Fatalf("messages = %v", body["messages"])
				}
				first, _ := msgs[0].(map[string]any)
				if first["role"] != "user" || first["content"] != "hello" {
					t.Errorf("message = %v", first)
				}
			},
		},
		{
			name: "thinking enabled", model: "glm-4.6", opts: []CallOption{WithThinking(true, 0)},
			check: func(t *testing.T, body map[string]any) {
				got, _ := body["thinking"].(map[string]any)
				if got["type"] != "enabled" {
					t.Errorf("thinking = %v", body["thinking"])
				}
			},
		},
		{
			name: "thinking disabled", model: "glm-4.6", opts: []CallOption{WithThinkingDisabled()},
			check: func(t *testing.T, body map[string]any) {
				got, _ := body["thinking"].(map[string]any)
				if got["type"] != "disabled" {
					t.Errorf("thinking = %v", body["thinking"])
				}
			},
		},
		{
			name: "always-think model rejects disabling", model: "glm-5.3",
			opts:    []CallOption{WithThinkingDisabled()},
			wantErr: "always thinks",
		},
		{
			name: "old model omits thinking", model: "glm-4-flash", opts: []CallOption{WithThinking(true, 0)},
			check: func(t *testing.T, body map[string]any) {
				if _, ok := body["thinking"]; ok {
					t.Error("thinking sent to a model that rejects it")
				}
			},
		},
		{
			name: "effort from 5.2", model: "glm-5.2", opts: []CallOption{WithReasoningEffort("high")},
			check: func(t *testing.T, body map[string]any) {
				if body["reasoning_effort"] != "high" {
					t.Errorf("reasoning_effort = %v", body["reasoning_effort"])
				}
			},
		},
		{
			name: "effort dropped before 5.2", model: "glm-4.6", opts: []CallOption{WithReasoningEffort("high")},
			check: func(t *testing.T, body map[string]any) {
				if _, ok := body["reasoning_effort"]; ok {
					t.Error("reasoning_effort sent to a model that rejects it")
				}
			},
		},
		{
			name: "unknown alias keeps toggle, drops effort", model: "glm-prod-alias",
			opts: []CallOption{WithThinking(true, 0), WithReasoningEffort("max")},
			check: func(t *testing.T, body map[string]any) {
				got, _ := body["thinking"].(map[string]any)
				if got["type"] != "enabled" {
					t.Errorf("thinking = %v", body["thinking"])
				}
				if _, ok := body["reasoning_effort"]; ok {
					t.Error("reasoning_effort sent to a model with unknown version")
				}
			},
		},
		{
			name: "named choice becomes auto", model: "glm-4.6",
			opts: []CallOption{WithTools([]ToolSchema{zhipuTool("weather")}), WithToolChoice(&ToolChoice{Mode: "weather"})},
			check: func(t *testing.T, body map[string]any) {
				if body["tool_choice"] != "auto" {
					t.Errorf("tool_choice = %v", body["tool_choice"])
				}
				if tools, _ := body["tools"].([]any); len(tools) != 1 {
					t.Errorf("tools = %v", body["tools"])
				}
			},
		},
		{
			name: "whitelist filters tools", model: "glm-4.6",
			opts: []CallOption{WithTools([]ToolSchema{zhipuTool("weather"), zhipuTool("clock")}), WithToolChoice(&ToolChoice{Mode: "required", Tools: []string{"clock"}})},
			check: func(t *testing.T, body map[string]any) {
				tools, _ := body["tools"].([]any)
				if len(tools) != 1 {
					t.Fatalf("tools = %v", body["tools"])
				}
				fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
				if fn["name"] != "clock" || body["tool_choice"] != "auto" {
					t.Errorf("tools[0] = %v, tool_choice = %v", fn, body["tool_choice"])
				}
			},
		},
		{
			name: "whitelist without matches drops tools", model: "glm-4.6",
			opts: []CallOption{WithTools([]ToolSchema{zhipuTool("weather")}), WithToolChoice(&ToolChoice{Mode: "auto", Tools: []string{"clock"}})},
			check: func(t *testing.T, body map[string]any) {
				if _, ok := body["tools"]; ok {
					t.Error("tools sent after the whitelist removed every schema")
				}
				if _, ok := body["tool_choice"]; ok {
					t.Error("tool_choice sent without tools")
				}
			},
		},
		{
			name: "choice without tools is dropped", model: "glm-4.6",
			opts: []CallOption{WithToolChoice(&ToolChoice{Mode: "auto"})},
			check: func(t *testing.T, body map[string]any) {
				if _, ok := body["tool_choice"]; ok {
					t.Error("tool_choice sent without tool schemas")
				}
			},
		},
		{
			name: "none drops tools", model: "glm-4.6",
			opts: []CallOption{WithTools([]ToolSchema{zhipuTool("weather")}), WithToolChoice(&ToolChoice{Mode: "none"})},
			check: func(t *testing.T, body map[string]any) {
				if _, ok := body["tools"]; ok {
					t.Error("tools sent with tool_choice none")
				}
				if _, ok := body["tool_choice"]; ok {
					t.Error("tool_choice sent as none")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
				called = true
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				tc.check(t, body)
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(openAIResponseJSON())),
					Request:    r,
				}, nil
			})
			m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: tc.model, HTTPClient: &http.Client{Transport: transport}})
			_, err := m.Chat(context.Background(), []*message.Msg{message.UserMsg("user", "hello")}, tc.opts...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				if called {
					t.Error("request sent despite a rejected option")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Error("no request sent")
			}
		})
	}
}

func TestZhipuBufferedResponse(t *testing.T) {
	const body = `{
		"id": "zhipu-1", "model": "glm-5.3",
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant", "content": "done", "reasoning_content": "plan",
				"tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "weather", "arguments": "{\"city\":\"Paris\"}"}}]
			},
			"finish_reason": "sensitive"
		}],
		"usage": {"prompt_tokens": 12, "completion_tokens": 3, "prompt_tokens_details": {"cached_tokens": 4}}
	}`
	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})
	m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-5.3", HTTPClient: &http.Client{Transport: transport}})
	resp := zhipuTestCall(t, m, false, []*message.Msg{message.UserMsg("user", "hi")})

	if resp.StopReason != StopReasonContentFilter {
		t.Errorf("StopReason = %q", resp.StopReason)
	}
	if resp.ModelName != "glm-5.3" || resp.ID != "zhipu-1" {
		t.Errorf("model/id = %q/%q", resp.ModelName, resp.ID)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 3 || resp.Usage.CacheInputTokens != 4 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if len(resp.Content) != 3 {
		t.Fatalf("content = %#v", resp.Content)
	}
	if th, ok := resp.Content[0].(message.ThinkingBlock); !ok || th.Thinking != "plan" {
		t.Errorf("thinking block = %#v", resp.Content[0])
	}
	if txt, ok := resp.Content[1].(message.TextBlock); !ok || txt.Text != "done" {
		t.Errorf("text block = %#v", resp.Content[1])
	}
	tc, ok := resp.Content[2].(message.ToolCallBlock)
	if !ok || tc.ID != "call_1" || tc.Name != "weather" || tc.Input != `{"city":"Paris"}` {
		t.Errorf("tool call = %#v", resp.Content[2])
	}
}

func TestZhipuStream(t *testing.T) {
	const sse = `data: {"id":"z1","model":"glm-5.3","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"plan"},"finish_reason":null}]}

data: {"id":"z1","model":"glm-5.3","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}

data: {"id":"z1","model":"glm-5.3","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}

data: {"id":"z1","model":"glm-5.3","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}

data: {"id":"z1","model":"glm-5.3","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]},"finish_reason":"tool_calls"}]}

data: {"id":"z1","model":"glm-5.3","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":2}}}

data: [DONE]

`
	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    r,
		}, nil
	})
	m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-5.3", HTTPClient: &http.Client{Transport: transport}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := m.ChatStream(ctx, []*message.Msg{message.UserMsg("user", "hi")})
	if err != nil {
		t.Fatal(err)
	}
	var last *ChatResponse
	for r := range ch {
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		if r.IsLast {
			cp := r
			last = &cp
		}
	}
	if last == nil {
		t.Fatal("missing final response")
	}
	if last.StopReason != StopReasonToolCalls {
		t.Errorf("StopReason = %q", last.StopReason)
	}
	if last.Usage == nil || last.Usage.InputTokens != 7 || last.Usage.OutputTokens != 4 || last.Usage.CacheInputTokens != 2 {
		t.Errorf("usage = %+v", last.Usage)
	}
	if len(last.Content) != 3 {
		t.Fatalf("content = %#v", last.Content)
	}
	if th, ok := last.Content[0].(message.ThinkingBlock); !ok || th.Thinking != "plan" {
		t.Errorf("thinking = %#v", last.Content[0])
	}
	if txt, ok := last.Content[1].(message.TextBlock); !ok || txt.Text != "Hello" {
		t.Errorf("text = %#v", last.Content[1])
	}
	if tc, ok := last.Content[2].(message.ToolCallBlock); !ok || tc.ID != "call_1" || tc.Name != "weather" || tc.Input != `{"city":"Paris"}` {
		t.Errorf("tool call = %#v", last.Content[2])
	}
}

func TestZhipuStreamTerminalError(t *testing.T) {
	const sse = "data: {\"id\":\"z1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\ndata: {not json}\n\n"
	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    r,
		}, nil
	})
	m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-4.6", HTTPClient: &http.Client{Transport: transport}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := m.ChatStream(ctx, []*message.Msg{message.UserMsg("user", "hi")})
	if err != nil {
		t.Fatal(err)
	}
	var final *ChatResponse
	for r := range ch {
		if r.IsLast {
			cp := r
			final = &cp
		}
	}
	if final == nil || final.Error == nil || !strings.Contains(final.Error.Error(), "invalid stream chunk") {
		t.Fatalf("final = %+v", final)
	}
}

func TestZhipuErrors(t *testing.T) {
	m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-4.6"})
	ctx := context.Background()
	if _, err := m.Chat(ctx, nil); err == nil || !strings.Contains(err.Error(), "msgs must not be empty") {
		t.Errorf("Chat(nil) err = %v", err)
	}
	if _, err := m.ChatStream(ctx, nil); err == nil || !strings.Contains(err.Error(), "msgs must not be empty") {
		t.Errorf("ChatStream(nil) err = %v", err)
	}

	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 400,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"bad request"}}`)),
			Request:    r,
		}, nil
	})
	m = newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-4.6", HTTPClient: &http.Client{Transport: transport}})
	if _, err := m.Chat(ctx, []*message.Msg{message.UserMsg("user", "hi")}); err == nil || !strings.Contains(err.Error(), "zhipu:") {
		t.Errorf("Chat error = %v", err)
	}
	if _, err := m.ChatStream(ctx, []*message.Msg{message.UserMsg("user", "hi")}); err == nil || !strings.Contains(err.Error(), "zhipu:") {
		t.Errorf("ChatStream error = %v", err)
	}
}

func TestZhipuImageInput(t *testing.T) {
	var body map[string]any
	transport := zhipuTestTransport(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(openAIResponseJSON())),
			Request:    r,
		}, nil
	})
	m := newZhipuTestModel(t, &ZhipuConfig{APIKey: "k", Model: "glm-5.4", HTTPClient: &http.Client{Transport: transport}})
	msg := message.UserMsg("user", "describe")
	msg.Content = append(msg.Content, message.DataBlock{
		Type:   "data",
		ID:     "img-1",
		Source: message.Base64Source{Type: "base64", MediaType: "image/png", Data: "aGVsbG8="},
	})
	if _, err := m.Chat(context.Background(), []*message.Msg{msg}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := body["messages"].([]any)
	first, _ := msgs[0].(map[string]any)
	parts, ok := first["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v", first["content"])
	}
	image, _ := parts[1].(map[string]any)["image_url"].(map[string]any)
	if image["url"] != "data:image/png;base64,aGVsbG8=" {
		t.Errorf("image_url = %v", image)
	}
}

func TestZhipuModelCards(t *testing.T) {
	// GLM names are also bundled for DashScope, so look up within the native
	// provider instead of relying on the name-only GetModelCard.
	byName := make(map[string]ModelCard)
	for _, card := range ListModels("zhipu") {
		byName[card.Name] = card
	}
	for _, tc := range []struct {
		name        string
		contextSize int
		images      bool
	}{
		{"glm-4.6", 200000, false},
		{"glm-5.3", 1000000, false},
		{"glm-5.4", 1000000, true},
	} {
		card, ok := byName[tc.name]
		if !ok {
			t.Fatalf("missing zhipu card %q", tc.name)
		}
		if card.ContextSize != tc.contextSize || card.SupportsImages() != tc.images {
			t.Errorf("card %q = context %d, images %v", tc.name, card.ContextSize, card.SupportsImages())
		}
	}
}
