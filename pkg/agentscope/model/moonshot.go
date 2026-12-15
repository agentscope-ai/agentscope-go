package model

import (
	"context"
	"fmt"
	"net/http"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

const defaultMoonshotBaseURL = "https://api.moonshot.cn"

// moonshotK3Models always think: their token budget rides
// max_completion_tokens, fixed sampling parameters and the thinking switch
// stay off the wire, and thinking cannot be disabled (upstream #3578).
var moonshotK3Models = map[string]bool{
	"kimi-k3":                 true,
	"kimi-k3.1-pro":           true,
	"kimi-k3.1-pro-highspeed": true,
}

// moonshotRequestProfile is the Moonshot wire shape. The K3 series always
// thinks, so it sends max_completion_tokens, no sampling fields and no switch.
func moonshotRequestProfile(model string) openAIChatRequestProfile {
	if moonshotK3Models[model] {
		return openAIChatRequestProfile{
			maxTokensField: openAIMaxCompletionTokens,
			omitSampling:   true,
		}
	}
	return openAIChatRequestProfile{thinking: openAIThinkingObject}
}

// MoonshotChatModel wraps the Moonshot/Kimi API (OpenAI-compatible).
type MoonshotChatModel struct {
	raiseOnContentPolicy bool

	apiKey         string
	baseURL        string
	model          string
	defaultHeaders map[string]string
	httpClient     *http.Client
}

// MoonshotConfig configures MoonshotChatModel.
type MoonshotConfig struct {
	// RaiseOnContentPolicy classifies explicit input-policy rejections. Default false.
	RaiseOnContentPolicy bool

	APIKey        string
	SecretAPIKey  SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL       string
	Model         string
	HTTPClient    *http.Client
	ClientOptions *ClientOptions
}

// NewMoonshotChatModel creates a ChatModel backed by Moonshot/Kimi.
func NewMoonshotChatModel(cfg MoonshotConfig) (*MoonshotChatModel, error) { //nolint:gocritic // stable API: value receiver for backward compat
	apiKey := ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("moonshot: APIKey is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("moonshot: Model is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultMoonshotBaseURL
	}
	var defHeaders map[string]string
	if cfg.ClientOptions != nil {
		defHeaders = cfg.ClientOptions.DefaultHeaders
	}
	return &MoonshotChatModel{
		raiseOnContentPolicy: cfg.RaiseOnContentPolicy,
		apiKey:               apiKey,
		baseURL:              base,
		model:                cfg.Model,
		defaultHeaders:       defHeaders,
		httpClient:           defaultHTTPClient(cfg.HTTPClient, cfg.ClientOptions),
	}, nil
}

// Chat implements the ChatModel interface.
func (m *MoonshotChatModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (*ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("moonshot: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("moonshot: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, false, moonshotRequestProfile(m.model))

	var parsed openAIChatResponse
	if err := httpx.DoJSONRequest(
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
	); err != nil {
		return nil, normalizeContentPolicy(fmt.Errorf("moonshot: %w", err), "moonshot", m.raiseOnContentPolicy)
	}

	return parseOpenAIResponse(&parsed, msgs)
}

// ChatStream implements streaming chat via SSE.
func (m *MoonshotChatModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (<-chan ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("moonshot: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("moonshot: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, true, moonshotRequestProfile(m.model))

	sseCh, err := httpx.DoSSERequest(
		ctx,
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
		return nil, normalizeContentPolicy(fmt.Errorf("moonshot: %w", err), "moonshot", m.raiseOnContentPolicy)
	}

	outCh := make(chan ChatResponse, 16)
	go processOpenAIStream(ctx, sseCh, outCh)
	return outCh, nil
}

// DisableThinkingOptions implements ThinkingDisabler (upstream #2140).
// The K3 series always thinks, so it offers no disable option (upstream #3578).
func (m *MoonshotChatModel) DisableThinkingOptions() []CallOption {
	if moonshotK3Models[m.model] {
		return nil
	}
	return []CallOption{WithThinkingDisabled()}
}

// CountTokens estimates token count.
func (m *MoonshotChatModel) CountTokens(msgs []*message.Msg, tools []ToolSchema) int {
	return countTokensByBytes(msgs, tools)
}
