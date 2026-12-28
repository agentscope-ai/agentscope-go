package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/formatter"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// captureChatCompletionsRequest runs one buffered or streamed call against a
// fixture server and returns the decoded request body.
func captureChatCompletionsRequest(t *testing.T, newModel func(string) (ChatModel, error), msg *message.Msg, opts []CallOption, stream bool) map[string]any {
	t.Helper()
	captured := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		captured <- body
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, openAIStreamResponseSSE())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, openAIResponseJSON())
	}))
	defer srv.Close()

	m, err := newModel(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msgs := []*message.Msg{msg}
	if stream {
		ch, err := m.ChatStream(ctx, msgs, opts...)
		if err != nil {
			t.Fatal(err)
		}
		for resp := range ch {
			if resp.Error != nil {
				t.Fatalf("stream error: %v", resp.Error)
			}
		}
	} else if _, err := m.Chat(ctx, msgs, opts...); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-captured:
		return body
	default:
		t.Fatal("adapter sent no request")
		return nil
	}
}

// TestChatCompletionsOptionParity checks that the buffered and streamed paths
// of every OpenAI-compatible adapter send the same request body apart from the
// streaming fields. Both paths share newOpenAIChatRequest, so this fails if an
// adapter maps an option in only one place.
func TestChatCompletionsOptionParity(t *testing.T) {
	tools := []ToolSchema{{
		Type: "function",
		Function: ToolFunction{
			Name:        "lookup",
			Description: "look up a value",
			Parameters:  json.RawMessage(`{"type":"object"}`),
		},
	}}
	toolChoice := &ToolChoice{Mode: "lookup"}

	optSets := []struct {
		name string
		opts []CallOption
	}{
		{name: "unset"},
		{name: "full-enabled", opts: []CallOption{
			WithTemperature(0.4), WithTopP(0.9), WithMaxTokens(321), WithSeed(42),
			WithTools(tools), WithToolChoice(toolChoice), WithThinking(true, 0),
			WithVoice("alloy"),
		}},
		{name: "full-disabled", opts: []CallOption{
			WithTemperature(0.4), WithTopP(0.9), WithMaxTokens(321), WithSeed(42),
			WithTools(tools), WithToolChoice(toolChoice), WithThinkingDisabled(),
			WithVoice("alloy"),
		}},
	}

	type providerCase struct {
		name         string
		newModel     func(string) (ChatModel, error)
		maxTokensKey string // wire field for WithMaxTokens; empty means not asserted on unset
		wantAudio    bool
		wantDetail   bool
		wantSeed     bool
		wantSampling bool
		thinking     string // "enable", "type", "reasoning_none" or "none"
	}
	cases := []providerCase{
		{name: "openai", newModel: func(u string) (ChatModel, error) {
			return NewOpenAIChatModel(OpenAIConfig{APIKey: "test", Model: "gpt-test", BaseURL: u})
		}, maxTokensKey: "max_completion_tokens", wantAudio: true, wantDetail: true, wantSeed: true, wantSampling: true, thinking: "none"},
		{name: "dashscope", newModel: func(u string) (ChatModel, error) {
			return NewDashScopeChatModel(DashScopeConfig{APIKey: "test", Model: "qwen-test", BaseURL: u})
		}, maxTokensKey: "max_tokens", wantAudio: true, wantSeed: true, wantSampling: true, thinking: "enable"},
		{name: "deepseek", newModel: func(u string) (ChatModel, error) {
			return NewDeepSeekChatModel(DeepSeekConfig{APIKey: "test", Model: "deepseek-test", BaseURL: u})
		}, maxTokensKey: "max_tokens", wantSeed: true, wantSampling: true, thinking: "type"},
		{name: "moonshot-k2", newModel: func(u string) (ChatModel, error) {
			return NewMoonshotChatModel(MoonshotConfig{APIKey: "test", Model: "kimi-k2.6", BaseURL: u})
		}, maxTokensKey: "max_tokens", wantSeed: true, wantSampling: true, thinking: "type"},
		{name: "moonshot-k3", newModel: func(u string) (ChatModel, error) {
			return NewMoonshotChatModel(MoonshotConfig{APIKey: "test", Model: "kimi-k3", BaseURL: u})
		}, maxTokensKey: "max_completion_tokens", wantSeed: true, thinking: "none"},
		{name: "ollama", newModel: func(u string) (ChatModel, error) {
			return NewOllamaChatModel(OllamaConfig{Model: "qwen-test", BaseURL: u})
		}, maxTokensKey: "max_tokens", wantSeed: true, wantSampling: true, thinking: "reasoning_none"},
		{name: "xai", newModel: func(u string) (ChatModel, error) {
			return NewXAIChatModel(XAIConfig{APIKey: "test", Model: "grok-test", BaseURL: u})
		}, maxTokensKey: "max_tokens", wantSeed: true, wantSampling: true, thinking: "none"},
		{name: "volcengine", newModel: func(u string) (ChatModel, error) {
			return NewVolcengineChatModel(&VolcengineConfig{APIKey: "test", Model: "ark-test", BaseURL: u + "/api/v3"})
		}, maxTokensKey: "max_tokens", wantSampling: true, thinking: "type"},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/image_detail", func(t *testing.T) {
			checkImageDetailRequests(t, tc.newModel, tc.wantDetail)
		})
		for _, set := range optSets {
			t.Run(tc.name+"/"+set.name, func(t *testing.T) {
				msg := message.UserMsg("user", "hello")
				buffered := captureChatCompletionsRequest(t, tc.newModel, msg, set.opts, false)
				streamed := captureChatCompletionsRequest(t, tc.newModel, msg, set.opts, true)

				if _, ok := buffered["stream"]; ok {
					t.Errorf("buffered request carries stream: %v", buffered)
				}
				if buffered["stream_options"] != nil {
					t.Errorf("buffered request carries stream_options: %v", buffered)
				}
				if v, _ := streamed["stream"].(bool); !v {
					t.Errorf("stream request stream = %v, want true", streamed["stream"])
				}
				if opts, ok := streamed["stream_options"].(map[string]any); !ok || opts["include_usage"] != true {
					t.Errorf("stream_options = %v, want include_usage true", streamed["stream_options"])
				}
				delete(streamed, "stream")
				delete(streamed, "stream_options")
				if !reflect.DeepEqual(buffered, streamed) {
					jb, _ := json.Marshal(buffered)
					js, _ := json.Marshal(streamed)
					t.Fatalf("Chat and ChatStream request bodies differ\nChat:   %s\nStream: %s", jb, js)
				}

				_, hasMax := buffered["max_tokens"]
				_, hasMaxCompletion := buffered["max_completion_tokens"]
				_, hasTemperature := buffered["temperature"]
				_, hasTopP := buffered["top_p"]
				_, hasSeed := buffered["seed"]
				_, hasTools := buffered["tools"]
				_, hasToolChoice := buffered["tool_choice"]
				_, hasAudio := buffered["audio"]
				_, hasEnableThinking := buffered["enable_thinking"]
				thinking, hasThinking := buffered["thinking"].(map[string]any)
				_, hasReasoningEffort := buffered["reasoning_effort"]

				if set.name == "unset" {
					for key, present := range map[string]bool{
						"max_tokens": hasMax, "max_completion_tokens": hasMaxCompletion,
						"temperature": hasTemperature, "top_p": hasTopP, "seed": hasSeed,
						"tools": hasTools, "tool_choice": hasToolChoice, "audio": hasAudio,
						"enable_thinking": hasEnableThinking, "thinking": hasThinking,
						"reasoning_effort": hasReasoningEffort,
					} {
						if present {
							t.Errorf("unset options put %q on the wire: %v", key, buffered)
						}
					}
					return
				}

				if tc.maxTokensKey == "max_completion_tokens" {
					if hasMax || !hasMaxCompletion || buffered["max_completion_tokens"] != float64(321) {
						t.Errorf("max tokens wire = %v, want max_completion_tokens 321", buffered)
					}
				} else if !hasMax || hasMaxCompletion || buffered["max_tokens"] != float64(321) {
					t.Errorf("max tokens wire = %v, want max_tokens 321", buffered)
				}
				if !hasTools || !hasToolChoice {
					t.Errorf("tools/tool_choice missing: %v", buffered)
				}
				if tc.wantSampling && (!hasTemperature || !hasTopP) {
					t.Errorf("sampling fields missing: %v", buffered)
				}
				if !tc.wantSampling && (hasTemperature || hasTopP) {
					t.Errorf("sampling fields must be omitted: %v", buffered)
				}
				if hasSeed != tc.wantSeed {
					t.Errorf("seed present = %v, want %v: %v", hasSeed, tc.wantSeed, buffered)
				}
				if hasAudio != tc.wantAudio {
					t.Errorf("audio present = %v, want %v: %v", hasAudio, tc.wantAudio, buffered)
				}
				if tc.wantAudio {
					if buffered["audio"].(map[string]any)["format"] != "pcm16" {
						t.Errorf("audio = %v, want format pcm16", buffered["audio"])
					}
					if !reflect.DeepEqual(buffered["modalities"], []any{"text", "audio"}) {
						t.Errorf("modalities = %v", buffered["modalities"])
					}
				}

				enabled := set.name == "full-enabled"
				switch tc.thinking {
				case "enable":
					if v, ok := buffered["enable_thinking"].(bool); !ok || v != enabled {
						t.Errorf("enable_thinking = %v, want %v", buffered["enable_thinking"], enabled)
					}
				case "type":
					want := "disabled"
					if enabled {
						want = "enabled"
					}
					if thinking["type"] != want {
						t.Errorf("thinking = %v, want type %s", buffered["thinking"], want)
					}
				case "reasoning_none":
					if enabled {
						if hasReasoningEffort {
							t.Errorf("enabling thinking must not set reasoning_effort: %v", buffered)
						}
					} else if buffered["reasoning_effort"] != "none" {
						t.Errorf("disabled thinking reasoning_effort = %v, want none", buffered["reasoning_effort"])
					}
				case "none":
					if hasEnableThinking || hasThinking || hasReasoningEffort {
						t.Errorf("thinking fields must be omitted: %v", buffered)
					}
				}
			})
		}
	}
}

func TestImageDetailFormatterFallback(t *testing.T) {
	checkImageDetailRequests(t, func(u string) (ChatModel, error) {
		return &OpenAIChatModel{apiKey: "test", model: "test", baseURL: u, httpClient: http.DefaultClient}, nil
	}, true)
}

func TestImageDetailRespectsInjectedFormatter(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		checkImageDetailRequests(t, func(u string) (ChatModel, error) {
			f := formatter.NewOpenAIFormatter()
			f.SupportsImageDetail = enabled
			return NewOpenAIChatModel(OpenAIConfig{
				APIKey: "test", Model: "test", BaseURL: u, Formatter: f,
			})
		}, enabled)
	}
}

func checkImageDetailRequests(t *testing.T, newModel func(string) (ChatModel, error), wantDetail bool) {
	t.Helper()
	const url = "https://example.com/scan.png"
	const data = "iVBORw0KGgo="
	image := message.URLSource{Type: "url", URL: url, MediaType: "image/png"}
	inline := message.Base64Source{Type: "base64", Data: data, MediaType: "image/png"}
	msg := message.UserMsg("user", []message.ContentBlock{
		message.DataBlock{Type: "data", Source: image, Detail: "high"},
		message.DataBlock{Type: "data", Source: inline, Detail: "low"},
		message.DataBlock{Type: "data", Source: image},
	})
	for _, stream := range []bool{false, true} {
		body := captureChatCompletionsRequest(t, newModel, msg, nil, stream)
		first := map[string]any{"url": url}
		second := map[string]any{"url": "data:image/png;base64," + data}
		if wantDetail {
			first["detail"] = "high"
			second["detail"] = "low"
		}
		want := []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": first},
			map[string]any{"type": "image_url", "image_url": second},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}},
		}}}
		if !reflect.DeepEqual(body["messages"], want) {
			t.Errorf("stream=%t messages = %#v, want %#v", stream, body["messages"], want)
		}
	}
}

func TestNewOpenAIChatRequestStreamOptions(t *testing.T) {
	for _, stream := range []bool{false, true} {
		req := newOpenAIChatRequest("model", nil, &CallOptions{}, stream, openAIChatRequestProfile{})
		if req.Model != "model" || req.Stream != stream {
			t.Errorf("stream=%v: model/stream = %q/%v", stream, req.Model, req.Stream)
		}
		if stream != (req.StreamOptions != nil) {
			t.Errorf("stream=%v: StreamOptions = %v", stream, req.StreamOptions)
		}
		if req.StreamOptions != nil && !req.StreamOptions.IncludeUsage {
			t.Errorf("stream options must include usage")
		}
		if req.Temperature != nil || req.TopP != nil || req.MaxTokens != nil || req.MaxCompletionTokens != nil ||
			req.Seed != nil || req.Tools != nil || req.ToolChoice != nil || req.Thinking != nil || req.Audio != nil {
			t.Errorf("empty CallOptions set request fields: %+v", req)
		}
	}
}
