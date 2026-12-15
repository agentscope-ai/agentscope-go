package model

import (
	"context"
	"fmt"
	"net/http"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

const defaultDeepSeekBaseURL = "https://api.deepseek.com"

// DeepSeekChatModel wraps the DeepSeek Chat API (OpenAI-compatible with reasoning_content).
type DeepSeekChatModel struct {
	raiseOnContentPolicy bool

	apiKey         string
	baseURL        string
	model          string
	defaultHeaders map[string]string
	httpClient     *http.Client
}

// DeepSeekConfig configures DeepSeekChatModel.
type DeepSeekConfig struct {
	// RaiseOnContentPolicy classifies explicit input-policy rejections. Default false.
	RaiseOnContentPolicy bool

	APIKey        string
	SecretAPIKey  SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL       string
	Model         string
	HTTPClient    *http.Client
	ClientOptions *ClientOptions
}

// NewDeepSeekChatModel creates a ChatModel backed by DeepSeek.
func NewDeepSeekChatModel(cfg DeepSeekConfig) (*DeepSeekChatModel, error) { //nolint:gocritic // stable API: value receiver for backward compat
	apiKey := ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("deepseek: APIKey is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("deepseek: Model is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultDeepSeekBaseURL
	}
	var defHeaders map[string]string
	if cfg.ClientOptions != nil {
		defHeaders = cfg.ClientOptions.DefaultHeaders
	}
	return &DeepSeekChatModel{
		raiseOnContentPolicy: cfg.RaiseOnContentPolicy,
		apiKey:               apiKey,
		baseURL:              base,
		model:                cfg.Model,
		defaultHeaders:       defHeaders,
		httpClient:           defaultHTTPClient(cfg.HTTPClient, cfg.ClientOptions),
	}, nil
}

// deepSeekRequestProfile is the DeepSeek OpenAI-compatible wire shape.
func deepSeekRequestProfile() openAIChatRequestProfile {
	return openAIChatRequestProfile{thinking: openAIThinkingObject}
}

// Chat implements the ChatModel interface.
func (m *DeepSeekChatModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (*ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("deepseek: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, false, deepSeekRequestProfile())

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
		return nil, normalizeContentPolicy(fmt.Errorf("deepseek: %w", err), "deepseek", m.raiseOnContentPolicy)
	}

	return parseOpenAIResponse(&parsed, msgs)
}

// ChatStream implements streaming chat via SSE.
func (m *DeepSeekChatModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (<-chan ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("deepseek: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, true, deepSeekRequestProfile())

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
		return nil, normalizeContentPolicy(fmt.Errorf("deepseek: %w", err), "deepseek", m.raiseOnContentPolicy)
	}

	outCh := make(chan ChatResponse, 16)
	go processOpenAIStream(ctx, sseCh, outCh)
	return outCh, nil
}

// DisableThinkingOptions implements ThinkingDisabler (upstream #2140).
func (m *DeepSeekChatModel) DisableThinkingOptions() []CallOption {
	return []CallOption{WithThinkingDisabled()}
}

// CountTokens estimates token count.
func (m *DeepSeekChatModel) CountTokens(msgs []*message.Msg, tools []ToolSchema) int {
	return countTokensByBytes(msgs, tools)
}
