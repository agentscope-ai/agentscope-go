package model

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/formatter"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/openturn"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

const defaultOpenAIBaseURL = "https://api.openai.com"

// OpenAIChatModel wraps the OpenAI Chat Completions API.
type OpenAIChatModel struct {
	raiseOnContentPolicy bool
	apiKey               string
	baseURL              string
	model                string
	defaultHeaders       map[string]string

	httpClient *http.Client

	// formatter serializes messages into the request payload (default: OpenAI).
	// Reasoning models need a formatter whose SupportsThinking is true so that
	// reasoning_content is sent back on messages carrying tool calls.
	formatter formatter.Formatter

	// openTurnEligible reports whether this endpoint may receive open-turn
	// assistant-prefill continuation requests. openTurnDisabled latches true
	// for the rest of the session if the server rejects prefill with 400/422.
	openTurnEligible bool
	openTurnDisabled atomic.Bool
}

// OpenAIConfig configures OpenAIChatModel.
type OpenAIConfig struct {
	// RaiseOnContentPolicy annotates explicit output policy signals in response Error.
	RaiseOnContentPolicy bool
	APIKey               string
	SecretAPIKey         SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL              string
	Model                string

	HTTPClient    *http.Client
	ClientOptions *ClientOptions

	// Formatter is an optional message serializer. The default OpenAI Chat
	// formatter enables per-image detail. A supplied formatter is used as-is.
	//
	// Reasoning models such as DeepSeek require reasoning_content to be passed
	// back on every assistant message that carries tool calls, otherwise the API
	// rejects multi-turn tool use with:
	//
	//	The `reasoning_content` in the thinking mode must be passed back to the API.
	//
	// The default OpenAIFormatter has SupportsThinking=false and therefore never
	// emits the field. Use formatter.NewDeepSeekFormatter() to enable it.
	Formatter formatter.Formatter

	// AllowOpenTurnContinuation explicitly enables open-turn assistant-prefill
	// length continuation (sending continue_final_message=true and
	// add_generation_prompt=false) even when BaseURL is not a local or private
	// host, such as a reverse-proxied self-hosted vLLM, SGLang, or llama.cpp
	// server. Verified local/private endpoints (excluding Ollama) enable it
	// automatically. Enable this only for servers known to honor those fields
	// rather than silently ignoring unknown JSON keys with HTTP 200.
	AllowOpenTurnContinuation bool
}

// NewOpenAIChatModel creates a ChatModel backed by OpenAI.
func NewOpenAIChatModel(cfg OpenAIConfig) (*OpenAIChatModel, error) { //nolint:gocritic // stable API: value receiver for backward compat
	apiKey := ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("openai: APIKey is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("openai: Model is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	var defHeaders map[string]string
	if cfg.ClientOptions != nil {
		defHeaders = cfg.ClientOptions.DefaultHeaders
	}
	f := cfg.Formatter
	if f == nil {
		f = newOpenAIChatFormatter()
	}
	return &OpenAIChatModel{
		raiseOnContentPolicy: cfg.RaiseOnContentPolicy,
		apiKey:               apiKey,
		baseURL:              base,
		model:                cfg.Model,
		defaultHeaders:       defHeaders,
		httpClient:           defaultHTTPClient(cfg.HTTPClient, cfg.ClientOptions),
		formatter:            f,
		openTurnEligible:     cfg.AllowOpenTurnContinuation || isOpenTurnEligibleBaseURL(base),
	}, nil
}

// SupportsOpenTurnContinuation reports whether this model instance currently
// uses open-turn assistant-prefill continuation (continue_final_message and
// add_generation_prompt) instead of a synthetic user continuation prompt.
func (m *OpenAIChatModel) SupportsOpenTurnContinuation() bool {
	return m != nil && m.openTurnEligible && !m.openTurnDisabled.Load()
}

func (m *OpenAIChatModel) applyOpenTurnFlags(ctx context.Context, req *openAIChatRequest) bool {
	if !openturn.IsPrefill(ctx) || !m.SupportsOpenTurnContinuation() {
		return false
	}
	if len(req.Messages) == 0 || req.Messages[len(req.Messages)-1].Role != "assistant" {
		return false
	}
	t, f := true, false
	req.ContinueFinalMessage = &t
	req.AddGenerationPrompt = &f
	return true
}

// openAIRequestProfile is the OpenAI Chat Completions wire shape.
func openAIRequestProfile() openAIChatRequestProfile {
	return openAIChatRequestProfile{
		maxTokensField: openAIMaxCompletionTokens,
		audio:          true,
	}
}

// Chat implements the ChatModel interface for OpenAI.
func (m *OpenAIChatModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (*ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("openai: msgs must not be empty")
	}
	if ctx == nil {
		return nil, fmt.Errorf("openai: context must not be nil")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := m.convertMessages(msgs)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, false, openAIRequestProfile())
	openTurn := m.applyOpenTurnFlags(ctx, &reqBody)

	// Retry loop
	maxRetries := callOpts.MaxRetries
	retryDelay := callOpts.RetryDelay
	if retryDelay == 0 {
		retryDelay = time.Second
	}

	var parsed openAIChatResponse
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := waitForRetry(ctx, retryDelay); err != nil {
				return nil, fmt.Errorf("openai: %w", err)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("openai: %w", err)
		}
		lastErr = httpx.DoJSONRequest(
			ctx,
			m.httpClient,
			http.MethodPost,
			m.baseURL+"/v1/chat/completions",
			reqBody,
			&parsed,
			mergeHeaders(map[string]string{
				"Content-Type":  "application/json",
				"Authorization": "Bearer " + m.apiKey,
			}, m.defaultHeaders),
		)
		if lastErr == nil {
			break
		}
		if !IsRetryableError(lastErr) {
			break
		}
	}
	if lastErr != nil {
		if openTurn && isOpenTurnRejection(lastErr) {
			m.openTurnDisabled.Store(true)
		}
		return nil, fmt.Errorf("openai: %w", lastErr)
	}

	resp, err := parseOpenAIResponse(&parsed, msgs)
	if err == nil && m.raiseOnContentPolicy {
		if e := classifyContentPolicy("openai", parsed.Choices[0].FinishReason, "", false, resp.Error); e != nil {
			resp.Error = e
		}
	}
	return resp, err
}

// ChatStream implements streaming chat via SSE (OpenAI format).
func (m *OpenAIChatModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (<-chan ChatResponse, error) {
	if ctx == nil {
		return nil, fmt.Errorf("openai: httpx: new request: net/http: nil Context")
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("openai: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := m.convertMessages(msgs)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, true, openAIRequestProfile())
	openTurn := m.applyOpenTurnFlags(ctx, &reqBody)

	streamCtx, cancel := context.WithCancel(ctx)
	sseCh, err := httpx.DoSSERequest(
		streamCtx,
		m.httpClient,
		"POST",
		m.baseURL+"/v1/chat/completions",
		reqBody,
		mergeHeaders(map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + m.apiKey,
		}, m.defaultHeaders),
	)
	if err != nil {
		cancel()
		if openTurn && isOpenTurnRejection(err) {
			m.openTurnDisabled.Store(true)
		}
		return nil, fmt.Errorf("openai: %w", err)
	}

	outCh := make(chan ChatResponse, 16)
	if m.raiseOnContentPolicy {
		reason := make(chan string, 1)
		go processOpenAIStream(streamCtx, sseCh, outCh, func(value string) { reason <- value })
		return observeContentPolicy(streamCtx, cancel, outCh, reason, "openai"), nil
	}
	go func() { defer cancel(); processOpenAIStream(streamCtx, sseCh, outCh) }()
	return outCh, nil
}

// CountTokens estimates token count.
func (m *OpenAIChatModel) CountTokens(msgs []*message.Msg, tools []ToolSchema) int {
	return countTokensByBytes(msgs, tools)
}

// Other adapters use convertMessagesToOpenAI and must not inherit this option.
func newOpenAIChatFormatter() *formatter.OpenAIFormatter {
	f := formatter.NewOpenAIFormatter()
	f.SupportsImageDetail = true
	return f
}

// convertMessages serializes msgs with the formatter configured on the model.
func (m *OpenAIChatModel) convertMessages(msgs []*message.Msg) ([]openAIChatMessage, error) {
	if m.formatter == nil {
		return convertMessagesWithFormatter(msgs, newOpenAIChatFormatter())
	}
	return convertMessagesWithFormatter(msgs, m.formatter)
}

// convertMessagesToOpenAI maps internal Msg instances to OpenAI messages.
// Uses the OpenAI formatter for full block-type support, then converts to typed structs.
func convertMessagesToOpenAI(msgs []*message.Msg) ([]openAIChatMessage, error) {
	return convertMessagesWithFormatter(msgs, formatter.NewOpenAIFormatter())
}

func convertMessagesWithFormatter(msgs []*message.Msg, f formatter.Formatter) ([]openAIChatMessage, error) {
	formatted, err := f.Format(msgs)
	if err != nil {
		return nil, fmt.Errorf("format messages: %w", err)
	}

	out := make([]openAIChatMessage, 0, len(formatted))
	for _, m := range formatted {
		msg := openAIChatMessage{}
		if role, ok := m["role"].(string); ok {
			msg.Role = role
		}
		if name, ok := m["name"].(string); ok {
			msg.Name = name
		}
		if rc, ok := m["reasoning_content"].(string); ok && rc != "" {
			msg.ReasoningContent = rc
		}
		if content, ok := m["content"].(string); ok {
			msg.Content = content
		} else if content, ok := m["content"].([]map[string]any); ok {
			// Preserve the structured multimodal array (text + image_url/input_audio
			// parts). Marshaling it to a string would send images/audio as an inert
			// text blob, silently disabling vision/audio input.
			msg.Content = content
		}
		if tcid, ok := m["tool_call_id"].(string); ok {
			msg.ToolCallID = tcid
		}
		if tcs, ok := m["tool_calls"].([]map[string]any); ok {
			for _, tc := range tcs {
				otc := openAIToolCall{}
				otc.ID, _ = tc["id"].(string)
				otc.Type, _ = tc["type"].(string)
				if fn, ok := tc["function"].(map[string]any); ok {
					otc.Function.Name, _ = fn["name"].(string)
					otc.Function.Arguments, _ = fn["arguments"].(string)
				}
				msg.ToolCalls = append(msg.ToolCalls, otc)
			}
		}
		out = append(out, msg)
	}
	return out, nil
}
